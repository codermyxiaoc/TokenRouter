package service

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// ImageInputModelsExtraKey 只声明实际上游型号的图片输入能力，不授予型号权限。
const ImageInputModelsExtraKey = "image_input_models"

func supportsInputCatalog(platform string) bool {
	switch platform {
	case PlatformOpenAI, PlatformDeepseek, PlatformOpenCodeGo, PlatformCommandCode:
		return true
	default:
		return false
	}
}

// 账号换站、换凭据或切换组织后，已有的同步快照不可继续标记新上游的能力。
func inputCatalogBinding(a *Account) string {
	identity := a.GetOpenAIProtocolAPIKey()
	if a.IsOpenAIOAuthLike() {
		identity = a.GetChatGPTAccountID()
		if identity == "" {
			identity = a.GetCredential("refresh_token")
		}
		if identity == "" {
			identity = a.GetCredential("access_token")
		}
	}
	if identity == "" {
		return ""
	}
	data, err := json.Marshal([]any{a.Platform, a.Type, identity, a.GetOpenAIFormatBaseURL(),
		a.GetCNProtocolBaseURL(APIProtocolResponses), a.GetCNProtocolBaseURL(APIProtocolAnthropic), a.GetHeaderOverrides()})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

type accountInputCatalog struct {
	declared map[string]bool
	synced   map[string]UpstreamModelMetadata
}

// 按账号只解码一次。声明只匹配实际型号，忽略空白、大小写及非法元素。
func loadAccountInputs(a *Account) accountInputCatalog {
	var result accountInputCatalog
	add := func(name string) {
		if name = strings.TrimSpace(name); name != "" {
			if result.declared == nil {
				result.declared = make(map[string]bool)
			}
			result.declared[strings.ToLower(name)] = true
		}
	}
	switch list := a.Extra[ImageInputModelsExtraKey].(type) {
	case []string:
		for _, name := range list {
			add(name)
		}
	case []any:
		for _, raw := range list {
			if name, ok := raw.(string); ok {
				add(name)
			}
		}
	}
	if snapshot := a.GetUpstreamModelMetadataSnapshot(); snapshot != nil && snapshot.Binding != "" {
		binding := inputCatalogBinding(a)
		if a.IsAnthropic() {
			binding = anthropicCatalogBinding(a)
		}
		if snapshot.Binding == binding {
			result.synced = snapshot.Models
		}
	}
	return result
}

type marketplaceInputCatalog struct {
	accounts map[*Account]accountInputCatalog
	models   map[string]marketplaceInputSupport
}

func newMarketplaceInputCatalog() marketplaceInputCatalog {
	return marketplaceInputCatalog{accounts: make(map[*Account]accountInputCatalog), models: make(map[string]marketplaceInputSupport)}
}

type marketplaceInputSupport struct {
	imageKnown, image bool
	audioKnown, audio bool
}

// 以所有合法映射路径取交集；缺少证据的账号不能继承同组其它账号的能力。
// @project-doc docs/interfaces/model_catalog_and_marketplace.md#model_catalog_metadata_lookup
func (c marketplaceInputCatalog) observe(public string, account *Account, target string) {
	catalog, found := c.accounts[account]
	if !found {
		catalog = loadAccountInputs(account)
		c.accounts[account] = catalog
	}
	modalities := catalog.synced[target].InputModalities
	known := len(modalities) != 0
	image, audio := slices.Contains(modalities, "image"), slices.Contains(modalities, "audio")
	astra := account.IsOpenAI() && isOpenAIGPT63Model(target)
	commandFlash := account.IsCommandCode() && strings.TrimPrefix(target, "deepseek/") == "deepseek-v4.1-flash"
	if !known {
		if account.IsAnthropic() {
			image = isClaudeCodexImageInputFallbackModel(target)
		} else if officialMiniMaxCodexImageInput(account, target) {
			image = true
		}
		if commandFlash {
			image = strings.TrimRight(account.GetOpenAIBaseURL(), "/") == DefaultCommandCodeBaseURL &&
				strings.TrimRight(account.GetCNProtocolBaseURL(APIProtocolResponses), "/") == DefaultCommandCodeBaseURL &&
				strings.TrimRight(account.GetCNProtocolBaseURL(APIProtocolAnthropic), "/") == DefaultCommandCodeAnthropicBaseURL
		}
		if astra {
			image = true
			audio = account.IsOpenAIOAuthLike() || (account.IsOpenAIApiKey() && isOfficialOpenAIModelsBaseURL(account.GetOpenAIBaseURL()))
		}
	}
	image = image || catalog.declared[strings.ToLower(target)]
	// 原生音频需要 Responses；显式强制 Chat 或探测不支持时不能沿用官方目录的声明。
	if astra && !account.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityResponses) {
		audio = false
	}
	current, seen := c.models[public]
	current.imageKnown = current.imageKnown || known || image || commandFlash || astra || account.IsMiniMax() || account.IsAnthropic()
	current.audioKnown = current.audioKnown || known || astra
	current.image = (!seen || current.image) && image
	current.audio = (!seen || current.audio) && audio
	c.models[public] = current
}

// 没有账号证据时保持原有目录和前端兜底。声明输入不改变已有输出模态或定价。
func (m marketplaceInputSupport) apply(input, output []string) ([]string, []string) {
	if !m.imageKnown && !m.audioKnown {
		return input, output
	}
	values := make([]string, 0, 4)
	for _, modality := range input {
		if (m.imageKnown && modality == "image") || (m.audioKnown && modality == "audio") {
			continue
		}
		values = append(values, modality)
	}
	if len(input) == 0 || (len(values) == 0 && !m.image && !m.audio) {
		values = append(values, "text")
	}
	if m.image {
		values = append(values, "image")
	}
	if m.audio {
		values = append(values, "audio")
	}
	if len(output) == 0 {
		output = []string{"text"}
	}
	return sanitizeModalities(values), output
}

// 平台名不能证明模型能力，只在声明缺失时识别真正的 Claude 型号。
func isClaudeCodexImageInputFallbackModel(modelID string) bool {
	normalized := strings.ToLower(strings.TrimSpace(modelID))
	for {
		previous := normalized
		for _, prefix := range []string{"models/", "anthropic/", "claude/", "anthropic."} {
			if strings.HasPrefix(normalized, prefix) {
				normalized = normalized[len(prefix):]
				break
			}
		}
		for _, prefix := range bedrockCrossRegionPrefixes {
			if strings.HasPrefix(normalized, prefix) {
				normalized = normalized[len(prefix):]
				break
			}
		}
		if normalized == previous {
			break
		}
	}
	return strings.HasPrefix(normalized, "claude-")
}

// 仅信任官方 MiniMax 路径上的指定型号，第三方兼容站仍需显式证据。
func officialMiniMaxCodexImageInput(account *Account, upstreamModel string) bool {
	if account.Type != AccountTypeAPIKey || (account.Platform != PlatformMiniMax && account.Platform != PlatformOpenAI) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(upstreamModel)) {
	case "minimax-m3", "minimax-m3.1-flash", "minimax-m4", "minimax-m4-highspeed":
	default:
		return false
	}
	baseURL := account.GetOpenAIBaseURL()
	if account.IsMiniMax() && account.IsAdaptiveAPIProtocol() {
		baseURL = account.GetCNProtocolBaseURL(APIProtocolResponses)
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil {
		return false
	}
	switch strings.ToLower(parsed.Hostname()) {
	case "api.minimaxi.com", "api.minimax.cn", "api.minimax.io", "api-us.minimax.io":
		return true
	}
	return false
}

// 广场可按型号推断输入能力，不因此新增供应商目录或扩大上游同步范围。
func supportsMarketplaceInputCatalog(platform string) bool {
	return supportsInputCatalog(platform) || platform == PlatformAnthropic || platform == PlatformMiniMax
}
