package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/TokenFlux/TokenRouter/internal/pkg/claude"
	"github.com/TokenFlux/TokenRouter/internal/pkg/geminicli"
	"github.com/TokenFlux/TokenRouter/internal/pkg/openai"
	"github.com/TokenFlux/TokenRouter/internal/pkg/openai_compat"
	"github.com/TokenFlux/TokenRouter/internal/pkg/qoder"
	"github.com/TokenFlux/TokenRouter/internal/pkg/tlsfingerprint"
	"github.com/TokenFlux/TokenRouter/internal/pkg/xai"
	"github.com/TokenFlux/TokenRouter/internal/util/urlvalidator"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

// sseDataPrefix matches SSE data lines with optional whitespace after colon.
// Some upstream APIs return non-standard "data:" without space (should be "data: ").
var sseDataPrefix = regexp.MustCompile(`^data:\s*`)

const (
	testClaudeAPIURL      = "https://api.anthropic.com/v1/messages?beta=true"
	chatgptCodexAPIURL    = "https://chatgpt.com/backend-api/codex/responses"
	defaultQoderTestModel = "auto"
)

type accountTestContextKey string

const accountTestBackgroundOptionsContextKey accountTestContextKey = "account_test_background_options"

const openAIAutomaticProbeDecisionKey = "openai_automatic_probe_decision"

type accountTestBackgroundOptions struct {
	userAgent string
}

type openAIAutomaticProbeDecision struct {
	tlsRouterMatch TLSFingerprintRouterMatchResult
}

// withAccountTestUserAgent 标记无人值守测试，并保留显式配置的探针 User-Agent。
func withAccountTestUserAgent(ctx context.Context, userAgent string) context.Context {
	return context.WithValue(ctx, accountTestBackgroundOptionsContextKey, accountTestBackgroundOptions{
		userAgent: strings.TrimSpace(userAgent),
	})
}

func accountTestBackgroundOptionsFromContext(ctx context.Context) (accountTestBackgroundOptions, bool) {
	if ctx == nil {
		return accountTestBackgroundOptions{}, false
	}
	options, ok := ctx.Value(accountTestBackgroundOptionsContextKey).(accountTestBackgroundOptions)
	return options, ok
}

func accountTestUserAgentFromContext(ctx context.Context) string {
	options, _ := accountTestBackgroundOptionsFromContext(ctx)
	return options.userAgent
}

func applyAccountTestUserAgent(req *http.Request) {
	if req == nil {
		return
	}
	if userAgent := accountTestUserAgentFromContext(req.Context()); userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
}

type qoderAccountTestSessionProvider interface {
	GetSession(ctx context.Context, account *Account) (*qoder.SessionContext, error)
}

type qoderAccountTestSessionInvalidator interface {
	Invalidate(accountID int64)
}

type qoderAccountTestOAuthClient interface {
	GetUserInfo(ctx context.Context, token string) (*qoder.UserInfo, error)
}

// TestEvent represents a SSE event for account testing
type TestEvent struct {
	Type     string `json:"type"`
	TestID   string `json:"test_id,omitempty"`
	Text     string `json:"text,omitempty"`
	Model    string `json:"model,omitempty"`
	Status   string `json:"status,omitempty"`
	Code     string `json:"code,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
	VideoURL string `json:"video_url,omitempty"`
	AudioURL string `json:"audio_url,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	Data     any    `json:"data,omitempty"`
	Success  bool   `json:"success,omitempty"`
	Error    string `json:"error,omitempty"`
}

const (
	defaultGeminiTextTestPrompt  = "hi"
	defaultGeminiImageTestPrompt = "Generate a cute orange cat astronaut sticker on a clean pastel background."
	defaultOpenAIImageTestPrompt = "Generate a cute orange cat astronaut sticker on a clean pastel background."
	defaultGrokImageTestPrompt   = "Generate a cute orange cat astronaut sticker on a clean pastel background."

	// AccountTestTypeText 和 AccountTestTypeImage 是管理端账号测试的显式类型。
	AccountTestTypeText  = "text"
	AccountTestTypeImage = "image"
)

// normalizeAccountTestType 统一管理端传入的测试类型；空值由调用方视为旧版请求。
func normalizeAccountTestType(testType string) string {
	switch strings.ToLower(strings.TrimSpace(testType)) {
	case AccountTestTypeImage:
		return AccountTestTypeImage
	case AccountTestTypeText:
		return AccountTestTypeText
	default:
		return AccountTestTypeText
	}
}

// accountTestTypeFromArgs 返回类型以及是否由调用方明确指定。
// 旧版调用不传类型时保留按模型名兼容判断，新的管理端请求始终传入 text/image。
func accountTestTypeFromArgs(testTypes ...string) (string, bool) {
	if len(testTypes) == 0 || strings.TrimSpace(testTypes[0]) == "" {
		return AccountTestTypeText, false
	}
	return normalizeAccountTestType(testTypes[0]), true
}

// resolveAccountTestModeAndType 兼容少量旧调用把 text/image 放在 mode 字段的情况。
func resolveAccountTestModeAndType(mode string, testTypes ...string) (string, string, bool) {
	// 兼容新调用方把参数顺序写成 testType、mode 的形式。
	if len(testTypes) > 0 {
		rawMode := strings.ToLower(strings.TrimSpace(mode))
		rawTypeOrMode := strings.ToLower(strings.TrimSpace(testTypes[0]))
		if (rawMode == AccountTestTypeText || rawMode == AccountTestTypeImage) &&
			(rawTypeOrMode == AccountTestModeDefault || rawTypeOrMode == AccountTestModeCompact || rawTypeOrMode == AccountTestModeLegacyCompact) {
			return normalizeAccountTestMode(testTypes[0]), normalizeAccountTestType(mode), true
		}
	}
	testType, explicit := accountTestTypeFromArgs(testTypes...)
	normalizedMode := normalizeAccountTestMode(mode)
	if !explicit {
		switch strings.ToLower(strings.TrimSpace(mode)) {
		case AccountTestTypeText, AccountTestTypeImage:
			return AccountTestModeDefault, normalizeAccountTestType(mode), true
		}
	}
	if !explicit {
		testType = ""
	}
	return normalizedMode, testType, explicit
}

// isOpenAIImageModel checks if the model is an OpenAI image generation model (e.g. gpt-image-2).
func isOpenAIImageModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(model), "gpt-image-")
}

// AccountTestService handles account testing operations
type AccountTestService struct {
	anthropicRegistry         anthropicWindowRegistry
	pluginManager             *PluginManager
	accountRepo               AccountRepository
	geminiTokenProvider       *GeminiTokenProvider
	claudeTokenProvider       *ClaudeTokenProvider
	grokTokenProvider         *GrokTokenProvider
	antigravityGatewayService *AntigravityGatewayService
	openAIGatewayService      *OpenAIGatewayService
	httpUpstream              HTTPUpstream
	cfg                       *config.Config
	settingService            *SettingService
	videoReferences           videoReferencePublisher
	// videoProfiles 让账号测试解析模板协议绑定，与正式网关使用同一份启用版本。
	videoProfiles        *VideoProtocolProfileService
	tlsFPProfileService  *TLSFingerprintProfileService
	qoderSessionProvider qoderAccountTestSessionProvider
	qoderClient          qoderStreamClient
	qoderOAuthClient     qoderAccountTestOAuthClient
	agentIdentityTaskMu  sync.Mutex
	agentIdentityWS      agentIdentityWSConnectionInvalidator
}

// SetSettingService 注入 Grok 系统级默认上游策略。
func (s *AccountTestService) SetSettingService(settingService *SettingService) {
	if s != nil {
		s.settingService = settingService
	}
}

// NewAccountTestService creates a new AccountTestService
func NewAccountTestService(
	accountRepo AccountRepository,
	geminiTokenProvider *GeminiTokenProvider,
	claudeTokenProvider *ClaudeTokenProvider,
	grokTokenProvider *GrokTokenProvider,
	antigravityGatewayService *AntigravityGatewayService,
	openAIGatewayService *OpenAIGatewayService,
	httpUpstream HTTPUpstream,
	cfg *config.Config,
	tlsFPProfileService *TLSFingerprintProfileService,
) *AccountTestService {
	qoderSessionProvider := NewQoderTokenProvider()
	qoderSessionProvider.SetHTTPUpstream(httpUpstream, tlsFPProfileService)
	return &AccountTestService{
		accountRepo:               accountRepo,
		geminiTokenProvider:       geminiTokenProvider,
		claudeTokenProvider:       claudeTokenProvider,
		grokTokenProvider:         grokTokenProvider,
		antigravityGatewayService: antigravityGatewayService,
		openAIGatewayService:      openAIGatewayService,
		httpUpstream:              httpUpstream,
		cfg:                       cfg,
		tlsFPProfileService:       tlsFPProfileService,
		qoderSessionProvider:      qoderSessionProvider,
		qoderClient:               qoder.NewClient(qoder.APIBaseURL),
		agentIdentityWS:           openAIGatewayService,
	}
}

func (s *AccountTestService) resolveTLSProfile(account *Account) *tlsfingerprint.Profile {
	if s == nil || s.tlsFPProfileService == nil {
		return nil
	}
	// ResolveTLSProfile 会校验账号能力，OpenAI API Key 即使手写 extra 也不会启用。
	return s.tlsFPProfileService.ResolveTLSProfile(account)
}

// prepareOpenAIAutomaticProbe 在读取上游令牌前完成探针身份、TLS 路由和客户端策略决策。
func (s *AccountTestService) prepareOpenAIAutomaticProbe(c *gin.Context, account *Account) error {
	options, automatic := accountTestBackgroundOptionsFromContext(c.Request.Context())
	if !automatic {
		return nil
	}
	if s.openAIGatewayService == nil {
		return errors.New("OpenAI automatic probe routing is not configured")
	}

	userAgent := options.userAgent
	if userAgent == "" && account.IsOpenAIOAuth() {
		credentialAccount := account
		if account.IsCredentialShadow() {
			resolved, err := resolveCredentialAccount(c.Request.Context(), s.accountRepo, account)
			if err != nil {
				return err
			}
			credentialAccount = resolved
		}
		userAgent = strings.TrimSpace(credentialAccount.GetOpenAIUserAgent())
		if userAgent == "" {
			userAgent = CodexCanonicalUserAgent()
		}
	}

	if c.Request.Header == nil {
		c.Request.Header = make(http.Header)
	}
	c.Request.Header.Set("User-Agent", userAgent)
	c.Request.Header.Del("originator")
	if originator, _, ok := openai.PairCodexClientIdentity(userAgent); ok {
		c.Request.Header.Set("originator", originator)
	}

	routerMatch := s.openAIGatewayService.matchTLSFingerprintRouter(c, account)
	policyResult := s.openAIGatewayService.detectCodexClientRestriction(c, account, routerMatch)
	if policyResult.Enabled && !policyResult.Matched {
		return fmt.Errorf("OpenAI automatic probe rejected: policy=%s reason=%s", policyResult.Policy, policyResult.Reason)
	}
	c.Set(openAIAutomaticProbeDecisionKey, openAIAutomaticProbeDecision{tlsRouterMatch: routerMatch})
	return nil
}

func openAIAutomaticProbeDecisionFromContext(c *gin.Context) (openAIAutomaticProbeDecision, bool) {
	value, ok := c.Get(openAIAutomaticProbeDecisionKey)
	if !ok {
		return openAIAutomaticProbeDecision{}, false
	}
	decision, ok := value.(openAIAutomaticProbeDecision)
	return decision, ok
}

// 账号探针仍使用规范 CLI 兜底；自动探针命中管理员 TLS 路由时保留其显式身份。
func enforceOpenAIAccountTestIdentity(c *gin.Context, headers http.Header) {
	if c != nil {
		if decision, automatic := openAIAutomaticProbeDecisionFromContext(c); automatic {
			enforceCodexIdentityHeadersForRouting(headers, decision.tlsRouterMatch)
			return
		}
	}
	enforceCodexIdentityHeaders(headers)
}

// applyOpenAIAccountTestRouting 让自动探针复用正常网关的上游身份优先级，手动测试保持原样。
func (s *AccountTestService) applyOpenAIAccountTestRouting(c *gin.Context, account *Account, req *http.Request, isOAuth bool) {
	decision, automatic := openAIAutomaticProbeDecisionFromContext(c)
	if !automatic {
		applyAccountTestUserAgent(req)
		return
	}

	if userAgent := strings.TrimSpace(c.GetHeader("User-Agent")); userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	if isOAuth {
		isOfficialClient := openai.IsCodexOfficialClientByHeaders(c.GetHeader("User-Agent"), c.GetHeader("originator"))
		req.Header.Set("originator", resolveOpenAIUpstreamOriginator(c, isOfficialClient, decision.tlsRouterMatch))
	}
	s.openAIGatewayService.applyOpenAIUpstreamUserAgent(req.Context(), c, account, req, false, decision.tlsRouterMatch)
}

func (s *AccountTestService) resolveOpenAIAccountTestTLSProfile(c *gin.Context, account *Account) *tlsfingerprint.Profile {
	if decision, automatic := openAIAutomaticProbeDecisionFromContext(c); automatic {
		return s.openAIGatewayService.resolveOpenAITLSProfile(account, decision.tlsRouterMatch)
	}
	return s.resolveTLSProfile(account)
}

func (s *AccountTestService) validateUpstreamBaseURL(raw string) (string, error) {
	if s.cfg == nil {
		return "", errors.New("config is not available")
	}
	if !s.cfg.Security.URLAllowlist.Enabled {
		return urlvalidator.ValidateURLFormat(raw, s.cfg.Security.URLAllowlist.AllowInsecureHTTP)
	}
	normalized, err := urlvalidator.ValidateHTTPSURL(raw, urlvalidator.ValidationOptions{
		AllowedHosts:     s.cfg.Security.URLAllowlist.UpstreamHosts,
		RequireAllowlist: true,
		AllowPrivate:     s.cfg.Security.URLAllowlist.AllowPrivateHosts,
	})
	if err != nil {
		return "", err
	}
	return normalized, nil
}

// generateSessionString generates a Claude Code style session string.
// The output format is determined by the UA version in claude.DefaultHeaders(),
// ensuring consistency between the user_id format and the UA sent to upstream.
func generateSessionString() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	hex64 := hex.EncodeToString(b)
	sessionUUID := uuid.New().String()
	uaVersion := ExtractCLIVersion(claude.DefaultHeaders()["User-Agent"])
	return FormatMetadataUserID(hex64, "", sessionUUID, uaVersion), nil
}

// createTestPayloadWithPrompt 创建 Claude Code 风格测试请求，并允许主动探测传入轻量提示词。
func createTestPayloadWithPrompt(modelID string, prompt string) (map[string]any, error) {
	sessionID, err := generateSessionString()
	if err != nil {
		return nil, err
	}
	testPrompt := strings.TrimSpace(prompt)
	if testPrompt == "" {
		testPrompt = "hi"
	}

	payload := map[string]any{
		"model": modelID,
		"messages": []map[string]any{
			{
				"role": "user",
				"content": []map[string]any{
					{
						"type": "text",
						"text": testPrompt,
						"cache_control": map[string]string{
							"type": "ephemeral",
						},
					},
				},
			},
		},
		"system": []map[string]any{
			{
				"type": "text",
				"text": claudeCodeSystemPrompt,
				"cache_control": map[string]string{
					"type": "ephemeral",
				},
			},
		},
		"metadata": map[string]string{
			"user_id": sessionID,
		},
		"max_tokens": 1024,
		"stream":     true,
	}
	// 部分 Claude 型号会拒绝显式采样参数。
	if !claude.RejectsTemperature(modelID) {
		payload["temperature"] = 1
	}
	return payload, nil
}

// 官方 Anthropic API Key 采用标准轻量探测，其余路径保留 Claude Code 兼容头。
func isOfficialAnthropicAPIBaseURL(baseURL string) bool {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return true
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	return host == "api.anthropic.com"
}

func shouldUseStandardAnthropicAPIKeyProbe(account *Account) bool {
	if account == nil || account.Type != AccountTypeAPIKey {
		return false
	}
	return isOfficialAnthropicAPIBaseURL(account.GetBaseURL())
}

func createClaudeAccountTestPayload(account *Account, modelID, prompt string) (map[string]any, error) {
	if shouldUseStandardAnthropicAPIKeyProbe(account) {
		if prompt = strings.TrimSpace(prompt); prompt == "" {
			prompt = "hi"
		}
		return map[string]any{
			"model":      modelID,
			"messages":   []map[string]any{{"role": "user", "content": prompt}},
			"max_tokens": 128,
			"stream":     true,
		}, nil
	}
	return createTestPayloadWithPrompt(modelID, prompt)
}

func (s *AccountTestService) applyClaudeAccountTestHeaders(req *http.Request, account *Account, authToken, requestModel string) error {
	if req == nil || account == nil {
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")

	if account.IsOAuth() {
		for key, value := range claude.DefaultHeaders() {
			req.Header.Set(key, value)
		}
		req.Header.Set("anthropic-beta", claude.DefaultBetaHeader)
		req.Header.Set("Authorization", "Bearer "+authToken)
	} else {
		if !shouldUseStandardAnthropicAPIKeyProbe(account) {
			// 第三方中继仍可要求 Claude Code 客户端特征。
			for key, value := range claude.DefaultHeaders() {
				req.Header.Set(key, value)
			}
			req.Header.Set("anthropic-beta", claude.APIKeyBetaHeader)
		}
		// Ollama Cloud Anthropic 兼容端点按实际 base_url 强制 Bearer，
		// 其余保持 extra/default 行为。
		setAnthropicAPIKeyAuthHeader(req.Header, account, authToken)
	}
	// 按映射前型号检查探测实际请求的 beta，最后应用管理员头部覆写。
	header := req.Header.Get("anthropic-beta")
	if header != "" && account.Platform == PlatformAnthropic && !account.IsAnthropicAPIKeyPassthroughEnabled() {
		policy := evaluateAnthropicBetaPolicy(req.Context(), s.settingService, header, account, requestModel)
		if policy.blockErr != nil {
			return policy.blockErr
		}
		if filtered := stripBetaTokensWithSet(header, mergeDropSets(policy.filterSet)); filtered != "" {
			req.Header.Set("anthropic-beta", filtered)
		} else {
			req.Header.Del("anthropic-beta")
		}
	}

	// 账号级请求头覆写：测试请求与真实转发保持一致的最终头
	applyAccountTestUserAgent(req)
	applyOpenCodeUpstreamUserAgent(account, req.URL.String(), req.Header)
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)
	return nil
}

// TestAccountConnection 通过实际请求验证账号连接。
// modelID is optional - if empty, defaults to claude.DefaultTestModel
// mode 是可选的："compact" 探测原生 V2，"legacy_compact" 仅探测旧端点兼容性。
// testTypes 为可选的显式测试类型；不传时保留旧版按模型名判断的兼容行为。
func (s *AccountTestService) TestAccountConnection(c *gin.Context, accountID int64, modelID string, prompt string, mode string, testTypes ...string) error {
	bindAccountTestLogContext(c, accountID, modelID, mode, nil)
	ctx := c.Request.Context()
	mode, testType, explicitTestType := resolveAccountTestModeAndType(mode, testTypes...)
	// 图片测试与 Compact 探测不是同一条协议；显式图片选择优先使用普通图片路径。
	if explicitTestType && testType == AccountTestTypeImage {
		mode = AccountTestModeDefault
	}

	// Get account
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		return s.sendErrorAndEnd(c, "Account not found")
	}
	bindAccountTestLogContext(c, accountID, modelID, mode, account)
	// 视频生成必须由管理员明确选择模型和端点，旧入口与计划探针不能意外触发付费生成。
	if account.Platform == PlatformVideo {
		return s.sendErrorAndEnd(c, "Video accounts require an explicit video test with configured endpoint")
	}
	// 图片测试仅允许支持图像接口的平台；Antigravity 原生账号复用已选择的图片模型。
	if explicitTestType && testType == AccountTestTypeImage &&
		!account.IsOpenAI() && !account.IsGemini() &&
		account.Platform != PlatformGrok &&
		account.Platform != PlatformAntigravity {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Image tests are not supported for platform %s", account.Platform))
	}
	if account.IsOpenCodeGo() || isAdditionalAPIKeyPlatform(account.Platform) {
		return s.testCNProviderAccountConnection(c, account, modelID, prompt)
	}
	if account.IsCNProvider() {
		// MiniMax 的原生 Responses 探针也应使用供应商模型，避免空值回退到 GPT。
		if account.Platform == PlatformMiniMax && strings.TrimSpace(modelID) == "" {
			modelID = defaultCNProviderTestModel(account.Platform)
		}
		switch account.GetAPIProtocol() {
		case APIProtocolAdaptive:
			return s.testCNProviderAdaptiveConnection(c, account, modelID, prompt)
		case APIProtocolResponses:
			// Responses 协议复用 OpenAI 探针，保持模型归一化和探针状态处理一致。
			return s.testOpenAIAccountConnection(c, account, modelID, prompt, normalizeAccountTestMode(mode), testType)
		case APIProtocolChatCompletions:
			return s.testCNProviderChatCompletionsConnection(c, account, modelID, prompt)
		default:
			return s.testCNProviderAccountConnection(c, account, modelID, prompt)
		}
	}

	// Route to platform-specific test method
	if account.IsOpenAI() {
		if err := s.prepareOpenAIAutomaticProbe(c, account); err != nil {
			return s.sendErrorAndEnd(c, err.Error())
		}
		return s.testOpenAIAccountConnection(c, account, modelID, prompt, normalizeAccountTestMode(mode), testType)
	}

	if account.IsGemini() {
		return s.testGeminiAccountConnection(c, account, modelID, prompt, testType)
	}

	if account.Platform == PlatformGrok {
		return s.testGrokAccountConnection(c, account, modelID, prompt, testType)
	}

	if account.Platform == PlatformAntigravity {
		return s.routeAntigravityTest(c, account, modelID, prompt, testType)
	}

	if account.Platform == PlatformQoder {
		return s.testQoderAccountConnection(c, account, modelID, prompt)
	}

	return s.testClaudeAccountConnection(c, account, modelID, prompt)
}

func defaultCNProviderTestModel(platform string) string {
	switch platform {
	case PlatformTypeSafe:
		return DefaultTypeSafeModel
	case PlatformCline:
		return DefaultClineTestModel
	case PlatformCommandCode:
		return DefaultCommandCodeTestModel
	case PlatformOpenCodeGo:
		return DefaultOpenCodeGoTestModel
	case PlatformKimi:
		return "kimi-k2.5"
	case PlatformZhipu:
		return "glm-4.7"
	case PlatformDeepseek:
		return "deepseek-chat"
	case PlatformMiniMax:
		// MiniMax 沿用兼容接口的通用文本模型进行连通性探测。
		return "MiniMax-M2.7"
	default:
		return ""
	}
}

// testCNProviderAccountConnection 按账号真实上游协议选择测试端点，避免把 Chat 或
// Responses 账号错误地当作 Anthropic API Key 测试。
func (s *AccountTestService) testCNProviderAccountConnection(
	c *gin.Context,
	account *Account,
	modelID string,
	prompt string,
) error {
	if account == nil || account.Type != AccountTypeAPIKey {
		return s.sendErrorAndEnd(c, "CN provider tests require an API Key account")
	}
	apiKey := strings.TrimSpace(account.GetCNAPIKey())
	if apiKey == "" {
		return s.sendErrorAndEnd(c, "No API key available")
	}
	testModelID := strings.TrimSpace(modelID)
	if testModelID == "" {
		testModelID = defaultCNProviderTestModel(account.Platform)
		if account.IsCline() && !account.isRateLimitActiveForKey(clinePassRateLimitKey) {
			if snapshot := validCNUsageMonitorSnapshot(account); snapshot != nil && snapshot.Subscription != nil {
				testModelID = DefaultClinePassTestModel
			}
		}
	}
	testModelID = account.GetMappedModel(testModelID)
	if testModelID == "" {
		return s.sendErrorAndEnd(c, "No test model available")
	}

	ctx := c.Request.Context()
	protocol := account.GetAPIProtocol()
	if account.IsOpenCodeGo() {
		protocol = openCodeGoNativeProtocol(account, testModelID)
	}
	if account.IsCommandCode() {
		protocol = s.openAIGatewayService.modelRoutedUpstreamProtocol(ctx, account, APIProtocolChatCompletions, testModelID)
	}
	if protocol == APIProtocolSystemOne {
		return s.testOpenCodeSystemOneConnection(c, account, testModelID, prompt, apiKey)
	}
	var (
		apiURL  string
		payload any
	)
	switch protocol {
	case APIProtocolAnthropic:
		baseURL, err := s.validateUpstreamBaseURL(account.GetAnthropicProtocolBaseURL())
		if err != nil {
			return s.sendErrorAndEnd(c, fmt.Sprintf("Invalid base URL: %s", err.Error()))
		}
		if hint := cnAnthropicBaseURLMisconfigHint(baseURL); hint != "" && !account.IsOpenCodeGo() && !account.IsCommandCode() {
			return s.sendErrorAndEnd(c, hint)
		}
		apiURL = anthropicMessagesBaseURL(baseURL) + "/v1/messages"
		if account.IsOpenCodeGo() || account.IsCommandCode() {
			apiURL = buildOpenAIEndpointURL(baseURL, "/v1/messages")
		}
		payload, err = createTestPayloadWithPrompt(testModelID, prompt)
		if err != nil {
			return s.sendErrorAndEnd(c, "Failed to create test payload")
		}
	case APIProtocolResponses:
		base := account.GetOpenAIBaseURL()
		if account.IsOpenCodeGo() || account.IsCommandCode() {
			base = account.GetCNProtocolBaseURL(APIProtocolResponses)
		}
		baseURL, err := s.validateUpstreamBaseURL(base)
		if err != nil {
			return s.sendErrorAndEnd(c, fmt.Sprintf("Invalid base URL: %s", err.Error()))
		}
		apiURL = buildOpenAIResponsesURLForPlatform(account.Platform, baseURL)
		responsesPayload := createOpenAITestPayload(testModelID, prompt, false)
		responsesPayload["store"] = false
		if account.IsCNProvider() && c.GetBool(accountTestExplicitProbeProtocolContextKey) {
			// 渠道探测沿用自适应原生 Responses 的轻量载荷，不附加 Codex 合成指令。
			delete(responsesPayload, "instructions")
		}
		payload = responsesPayload
	default:
		baseURL, err := s.validateUpstreamBaseURL(account.GetOpenAIBaseURL())
		if err != nil {
			return s.sendErrorAndEnd(c, fmt.Sprintf("Invalid base URL: %s", err.Error()))
		}
		apiURL = buildOpenAIChatCompletionsURL(baseURL)
		payload = createOpenAIChatCompletionsTestPayload(testModelID, prompt)
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create test payload")
	}

	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()
	s.sendEvent(c, TestEvent{Type: "test_start", Model: testModelID})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create request")
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if protocol == APIProtocolAnthropic {
		req.Header.Set("anthropic-version", "2023-06-01")
		setAnthropicAPIKeyAuthHeader(req.Header, account, apiKey)
	} else {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	applyAccountTestUserAgent(req)
	applyOpenCodeUpstreamUserAgent(account, req.URL.String(), req.Header)
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)
	applyOpenCodeSessionHeader(c, account, apiURL, req.Header, payloadBytes)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	resp, err := s.httpUpstream.DoWithTLS(
		req,
		proxyURL,
		account.ID,
		account.Concurrency,
		s.resolveTLSProfile(account),
	)
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Request failed: %s", err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		errMsg := qoder.RedactSensitiveText(fmt.Sprintf("API returned %d: %s", resp.StatusCode, string(body)))
		// 显式渠道探测的协议权限不足不能把仍能服务其它协议的整个账号设为错误。
		markForbidden := resp.StatusCode == http.StatusForbidden && !c.GetBool(accountTestExplicitProbeProtocolContextKey) && !account.IsCommandCode()
		if (protocol == APIProtocolAnthropic && (resp.StatusCode == http.StatusUnauthorized || markForbidden)) && s.accountRepo != nil {
			_ = s.accountRepo.SetError(ctx, account.ID, errMsg)
		}
		return s.sendErrorAndEnd(c, errMsg)
	}
	switch protocol {
	case APIProtocolAnthropic:
		return s.processClaudeStream(c, resp.Body)
	case APIProtocolResponses:
		return s.processOpenAIStream(c, resp.Body)
	default:
		return s.processOpenAIChatCompletionsStream(c, resp.Body)
	}
}

// testOpenCodeSystemOneConnection 使用同步 JSON 请求验证 Jev 端点，不能复用文本
// 协议的 SSE 测试器，否则会把合法的 answers JSON 误判为空流。
func (s *AccountTestService) testOpenCodeSystemOneConnection(c *gin.Context, account *Account, modelID, prompt, apiKey string) error {
	ctx := c.Request.Context()
	base := account.openCodeProtocolBaseURL(APIProtocolSystemOne)
	if account.IsTypeSafe() {
		base = account.additionalProviderBaseURL(APIProtocolSystemOne)
	}
	baseURL, err := s.openAIGatewayService.validateUpstreamBaseURL(base)
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Invalid base URL: %s", err.Error()))
	}
	payload := map[string]any{
		"model": modelID,
		"state": prompt,
		"questions": map[string]any{
			"test": map[string]any{"type": "noul", "instructions": "Is this a valid connection test?"},
		},
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create System One test payload")
	}
	apiURL := buildOpenAIEndpointURL(baseURL, "/v1/systemone")
	s.sendEvent(c, TestEvent{Type: "test_start", Model: modelID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create System One request")
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	applyOpenCodeUpstreamUserAgent(account, req.URL.String(), req.Header)
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)
	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	resp, err := s.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, s.resolveTLSProfile(account))
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Request failed: %s", err.Error()))
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxOpenCodeSystemOneResponseBytes))
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to read System One response: %s", err.Error()))
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return s.sendErrorAndEnd(c, fmt.Sprintf("API returned %d: %s", resp.StatusCode, string(respBody)))
	}
	if !gjson.ValidBytes(respBody) || !gjson.GetBytes(respBody, "answers").IsObject() {
		return s.sendErrorAndEnd(c, "System One returned an invalid JSON response")
	}
	s.sendEvent(c, TestEvent{Type: "content", Text: "OpenCode Jev System One connection succeeded"})
	s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
	return nil
}

// testCNProviderChatCompletionsConnection 保留上游自适应测试使用的 Chat 探测入口，
// 具体请求仍复用 fork 已有的国产供应商测试实现（含请求头覆写、代理和 TLS 指纹）。
func (s *AccountTestService) testCNProviderChatCompletionsConnection(
	c *gin.Context,
	account *Account,
	modelID string,
	prompt string,
) error {
	return s.testCNProviderAccountConnection(c, account, modelID, prompt)
}

// TestAccountConnectionWithType 提供参数顺序明确的新调用入口，旧入口继续兼容历史调用方。
func (s *AccountTestService) TestAccountConnectionWithType(c *gin.Context, accountID int64, modelID string, prompt string, testType string, mode string) error {
	return s.TestAccountConnection(c, accountID, modelID, prompt, mode, testType)
}

// testClaudeAccountConnection tests an Anthropic Claude account's connection
func (s *AccountTestService) testClaudeAccountConnection(c *gin.Context, account *Account, modelID string, prompt string) error {
	ctx := c.Request.Context()

	// Determine the model to use
	testModelID := modelID
	if testModelID == "" {
		testModelID = claude.DefaultTestModel
	}

	requestModel := testModelID
	// API Key 账号测试连接时也需要应用通配符模型映射。
	if account.Type == "apikey" {
		testModelID = account.GetMappedModel(testModelID)
	}

	// Bedrock accounts use a separate test path
	if account.IsBedrock() {
		return s.testBedrockAccountConnection(c, ctx, account, testModelID, prompt)
	}
	if account.Type == AccountTypeServiceAccount {
		return s.testClaudeVertexServiceAccountConnection(c, ctx, account, testModelID, prompt)
	}

	// Determine authentication method and API URL
	var authToken string
	var apiURL string

	if account.IsOAuth() {
		apiURL = testClaudeAPIURL
		authToken = account.GetCredential("access_token")
		if authToken == "" {
			return s.sendErrorAndEnd(c, "No access token available")
		}
	} else if account.Type == "apikey" {
		authToken = account.GetCredential("api_key")
		if authToken == "" {
			return s.sendErrorAndEnd(c, "No API key available")
		}

		baseURL := account.GetBaseURL()
		if baseURL == "" {
			baseURL = "https://api.anthropic.com"
		}
		normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
		if err != nil {
			return s.sendErrorAndEnd(c, fmt.Sprintf("Invalid base URL: %s", err.Error()))
		}
		apiURL = buildAnthropicMessagesURL(normalizedBaseURL)
	} else {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Unsupported account type: %s", account.Type))
	}

	// Set SSE headers
	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()

	// 联通性探针沿用管理员选择的提示词。
	payload, err := createClaudeAccountTestPayload(account, testModelID, prompt)
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create test payload")
	}
	payloadBytes, _ := json.Marshal(payload)

	// Send test_start event
	s.sendEvent(c, TestEvent{Type: "test_start", Model: testModelID})

	req, err := http.NewRequestWithContext(ctx, "POST", apiURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create request")
	}

	if err := s.applyClaudeAccountTestHeaders(req, account, authToken, requestModel); err != nil {
		return s.sendErrorAndEnd(c, err.Error())
	}

	// Get proxy URL
	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	resp, err := s.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, s.resolveTLSProfile(account))
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Request failed: %s", err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		errMsg := fmt.Sprintf("API returned %d: %s", resp.StatusCode, string(body))

		// 403 表示账号被上游封禁，标记为 error 状态
		if resp.StatusCode == http.StatusForbidden {
			_ = s.accountRepo.SetError(ctx, account.ID, errMsg)
		}

		return s.sendErrorAndEnd(c, errMsg)
	}

	// Process SSE stream
	return s.processClaudeStream(c, resp.Body)
}

func (s *AccountTestService) testClaudeVertexServiceAccountConnection(c *gin.Context, ctx context.Context, account *Account, testModelID string, prompt string) error {
	if mappedModel, matched := account.ResolveMappedModel(testModelID); matched {
		testModelID = mappedModel
	} else {
		testModelID = normalizeVertexAnthropicModelID(claude.NormalizeModelID(testModelID))
	}

	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()

	payload, err := createTestPayloadWithPrompt(testModelID, prompt)
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create test payload")
	}
	payloadBytes, _ := json.Marshal(payload)
	vertexBody, err := buildVertexAnthropicRequestBody(payloadBytes)
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to create Vertex request body: %s", err.Error()))
	}

	if s.claudeTokenProvider == nil {
		return s.sendErrorAndEnd(c, "Claude token provider not configured")
	}
	accessToken, err := s.claudeTokenProvider.GetAccessToken(ctx, account)
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to get service account access token: %s", err.Error()))
	}

	fullURL, err := buildVertexAnthropicURL(account.VertexProjectID(), account.VertexLocation(testModelID), testModelID, true)
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to build Vertex URL: %s", err.Error()))
	}

	s.sendEvent(c, TestEvent{Type: "test_start", Model: testModelID})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(vertexBody))
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	applyAccountTestUserAgent(req)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	resp, err := s.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, s.resolveTLSProfile(account))
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Request failed: %s", err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		errMsg := fmt.Sprintf("API returned %d: %s", resp.StatusCode, string(body))
		if resp.StatusCode == http.StatusForbidden {
			_ = s.accountRepo.SetError(ctx, account.ID, errMsg)
		}
		return s.sendErrorAndEnd(c, errMsg)
	}

	return s.processClaudeStream(c, resp.Body)
}

// testBedrockAccountConnection tests a Bedrock (SigV4 or API Key) account using non-streaming invoke
func (s *AccountTestService) testBedrockAccountConnection(c *gin.Context, ctx context.Context, account *Account, testModelID string, prompt string) error {
	route, err := resolveBedrockModelRoute(account, testModelID)
	if err != nil {
		return s.sendErrorAndEnd(c, bedrockRoutingDiagnostic(err))
	}
	region := route.SourceRegion
	testModelID = route.ModelID

	// Set SSE headers (test UI expects SSE)
	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()

	// Create a minimal Bedrock-compatible payload (no stream, no cache_control)
	testPrompt := strings.TrimSpace(prompt)
	if testPrompt == "" {
		testPrompt = "hi"
	}
	bedrockPayload := map[string]any{
		"anthropic_version": "bedrock-2023-05-31",
		"messages": []map[string]any{
			{
				"role": "user",
				"content": []map[string]any{
					{
						"type": "text",
						"text": testPrompt,
					},
				},
			},
		},
		"max_tokens": 256,
	}
	if !claude.RejectsTemperature(testModelID) {
		bedrockPayload["temperature"] = 1
	}
	bedrockBody, _ := json.Marshal(bedrockPayload)

	// Use non-streaming endpoint (response is standard Claude JSON)
	apiURL := BuildBedrockURL(region, testModelID, false)

	s.sendEvent(c, TestEvent{Type: "test_start", Model: testModelID})

	req, err := http.NewRequestWithContext(ctx, "POST", apiURL, bytes.NewReader(bedrockBody))
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create request")
	}
	req.Header.Set("Content-Type", "application/json")

	// Sign or set auth based on account type
	if account.IsBedrockAPIKey() {
		apiKey := account.GetCredential("api_key")
		if apiKey == "" {
			return s.sendErrorAndEnd(c, "No API key available")
		}
		req.Header.Set("Authorization", "Bearer "+apiKey)
	} else {
		signer, err := NewBedrockSignerFromAccount(account)
		if err != nil {
			return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to create Bedrock signer: %s", err.Error()))
		}
		if err := signer.SignRequest(ctx, req, bedrockBody); err != nil {
			return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to sign request: %s", err.Error()))
		}
	}
	applyAccountTestUserAgent(req)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	resp, err := s.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, nil)
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Request failed: %s", err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		return s.sendErrorAndEnd(c, fmt.Sprintf("API returned %d: %s", resp.StatusCode, string(body)))
	}

	// Bedrock non-streaming response is standard Claude JSON, extract the text
	var result struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to parse response: %s", err.Error()))
	}

	text := ""
	if len(result.Content) > 0 {
		text = result.Content[0].Text
	}
	if text == "" {
		text = "(empty response)"
	}

	s.sendEvent(c, TestEvent{Type: "content", Text: text})
	s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
	return nil
}

// testOpenAIAccountConnection tests an OpenAI account's connection
func (s *AccountTestService) testOpenAIAccountConnection(c *gin.Context, account *Account, modelID string, prompt string, mode string, testTypes ...string) error {
	ctx := c.Request.Context()
	mode, testType, explicitTestType := resolveAccountTestModeAndType(mode, testTypes...)

	// Default to openai.DefaultTestModel for OpenAI testing
	testModelID := modelID
	if testModelID == "" {
		testModelID = openai.DefaultTestModel
	}

	// 原生 V2 与普通 Responses 一样只使用常规模型映射；旧端点兼容性测试才
	// 在其基础上追加 compact_model_mapping。
	testModelID = account.GetMappedModel(testModelID)
	if mode == AccountTestModeCompact {
		return s.testOpenAINativeCompactionV2Connection(c, account, testModelID)
	}
	if mode == AccountTestModeLegacyCompact {
		testModelID = resolveOpenAICompactForwardModel(account, testModelID)
		return s.testOpenAILegacyCompactConnection(c, account, testModelID)
	}

	// 显式类型优先于模型名；未指定类型时才保留旧版图片模型兼容判断。
	if (explicitTestType && testType == AccountTestTypeImage) ||
		(!explicitTestType && isOpenAIImageModel(testModelID)) {
		imagePrompt := strings.TrimSpace(prompt)
		if imagePrompt == "" {
			imagePrompt = defaultOpenAIImageTestPrompt
		}
		if account.Type == "apikey" {
			return s.testOpenAIImageAPIKey(c, ctx, account, testModelID, imagePrompt)
		}
		return s.testOpenAIImageOAuth(c, ctx, account, testModelID, imagePrompt)
	}

	credentialAccount := account
	if account.IsCredentialShadow() {
		resolved, err := resolveCredentialAccount(ctx, s.accountRepo, account)
		if err != nil {
			return s.sendErrorAndEnd(c, err.Error())
		}
		credentialAccount = resolved
	}

	// Determine authentication method and API URL
	var authToken string
	var apiURL string
	var isOAuth bool

	if credentialAccount.IsOAuth() {
		isOAuth = true
		// Agent Identity 对每次请求单独签名，不保存 OAuth token。
		if !credentialAccount.IsOpenAIAgentIdentity() {
			authToken = credentialAccount.GetOpenAIAccessToken()
		}
		if authToken == "" && !credentialAccount.IsOpenAIAgentIdentity() {
			return s.sendErrorAndEnd(c, "No access token available")
		}

		// OAuth uses ChatGPT internal API
		apiURL = chatgptCodexAPIURL
	} else if credentialAccount.Type == "apikey" {
		// API Key - use Platform API
		// 国产 OpenAI 兼容供应商通过协议族密钥读取器复用此探针。
		authToken = credentialAccount.GetOpenAIProtocolAPIKey()
		if authToken == "" {
			return s.sendErrorAndEnd(c, "No API key available")
		}

		baseURL := credentialAccount.GetOpenAIBaseURL()
		if baseURL == "" {
			baseURL = "https://api.openai.com"
		}
		normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
		if err != nil {
			return s.sendErrorAndEnd(c, fmt.Sprintf("Invalid base URL: %s", err.Error()))
		}
		if openai_compat.ResolveUpstreamTextProtocol(
			account.Extra,
			openai_compat.TextProtocolResponses,
		) == openai_compat.TextProtocolChatCompletions {
			return s.testOpenAIChatCompletionsConnection(c, account, testModelID, prompt, normalizedBaseURL, authToken)
		}
		apiURL = buildOpenAIResponsesURL(normalizedBaseURL)
	} else {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Unsupported account type: %s", account.Type))
	}

	// Set SSE headers
	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()

	// OAuth 账号使用 ChatGPT Codex 上游，测试请求必须与真实转发使用同一模型归一化规则。
	upstreamTestModelID := testModelID
	if isOAuth {
		upstreamTestModelID = normalizeOpenAIModelForUpstream(credentialAccount, testModelID)
	}
	payload := createOpenAITestPayload(upstreamTestModelID, prompt, isOAuth)
	// 官方平台的普通 API 探针无需声明 Codex 指令，兼容中转和 OAuth 保持原载荷。
	if credentialAccount.IsOpenAIApiKey() && isOfficialOpenAIModelsBaseURL(apiURL) {
		delete(payload, "instructions")
	}
	payloadBytes, _ := json.Marshal(payload)

	// task 失效时会注册新 task 并重试探针，因此开始事件只发送一次。
	if !agentIdentityTaskRecoveryWasTried(ctx) {
		s.sendEvent(c, TestEvent{Type: "test_start", Model: testModelID})
	}

	req, err := http.NewRequestWithContext(ctx, "POST", apiURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create request")
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))

	// Set common headers
	req.Header.Set("Content-Type", "application/json")
	if credentialAccount.IsOpenAIAgentIdentity() {
		authHeaders, authErr := buildAgentIdentityAuthenticationHeaders(ctx, s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, credentialAccount)
		if authErr != nil {
			return s.sendErrorAndEnd(c, "Failed to build Agent Identity authentication")
		}
		for key, values := range authHeaders {
			for _, value := range values {
				req.Header.Add(key, value)
			}
		}
	} else {
		req.Header.Set("Authorization", "Bearer "+authToken)
	}

	// Set OAuth-specific headers for ChatGPT internal API
	if isOAuth {
		req.Host = "chatgpt.com"
		req.Header.Set("accept", "text/event-stream")
		req.Header.Set("OpenAI-Beta", "responses=experimental")
		req.Header.Set("Originator", resolveCodexOutboundIdentity("").originator)
		if customUA := strings.TrimSpace(credentialAccount.GetOpenAIUserAgent()); customUA != "" {
			req.Header.Set("User-Agent", customUA)
		} else {
			req.Header.Set("User-Agent", CodexCanonicalUserAgent())
		}
		setOpenAIChatGPTAccountHeaders(req.Header, credentialAccount)
	}
	s.applyOpenAIAccountTestRouting(c, account, req, isOAuth)
	if account.Type == AccountTypeOAuth {
		// 必须在测试专用 UA 覆写之后配对身份，否则测试请求仍可能因头部错配返回 404。
		enforceOpenAIAccountTestIdentity(c, req.Header)
	}

	// 账号级请求头覆写：测试请求与真实转发保持一致的最终头
	applyOpenCodeUpstreamUserAgent(credentialAccount, req.URL.String(), req.Header)
	credentialAccount.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)

	// Get proxy URL
	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	resp, err := s.doOpenAIAccountTestUpstream(req, proxyURL, account, s.resolveOpenAIAccountTestTLSProfile(c, account))
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Request failed: %s", err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	if isOAuth && s.accountRepo != nil {
		if updates, err := extractOpenAICodexProbeUpdates(resp); err == nil && len(updates) > 0 {
			_ = s.accountRepo.UpdateExtra(ctx, account.ID, updates)
			mergeAccountExtra(account, updates)
		}
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		body = redactAgentIdentitySensitiveBodyForAccount(ctx, s.accountRepo, credentialAccount, body)
		if !agentIdentityTaskRecoveryWasTried(ctx) && credentialAccount.IsOpenAIAgentIdentity() && isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, body) {
			expectedTaskID := credentialAccount.GetCredential("task_id")
			if err := ensureAgentIdentityTaskForAccount(ctx, s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, credentialAccount, expectedTaskID); err != nil {
				return s.sendErrorAndEnd(c, fmt.Sprintf("Agent Identity task recovery failed: %s", err.Error()))
			}
			c.Request = c.Request.WithContext(markAgentIdentityTaskRecoveryTried(ctx))
			return s.testOpenAIAccountConnection(c, account, modelID, prompt, mode, testType)
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			s.reconcileOpenAI429State(ctx, account, resp.Header, body)
		}
		// 401 Unauthorized: 标记账号为永久错误
		if resp.StatusCode == http.StatusUnauthorized && s.accountRepo != nil {
			errMsg := fmt.Sprintf("Authentication failed (401): %s", string(body))
			_ = s.accountRepo.SetError(ctx, account.ID, errMsg)
		}
		return s.sendErrorAndEnd(c, fmt.Sprintf("API returned %d: %s", resp.StatusCode, string(body)))
	}

	// Process SSE stream
	return s.processOpenAIStream(c, resp.Body)
}

// testGrokAccountConnection 通过 xAI Responses API 测试 Grok OAuth 或 API-key 账号。
func (s *AccountTestService) testGrokAccountConnection(c *gin.Context, account *Account, modelID string, testArgs ...string) error {
	ctx := c.Request.Context()
	prompt := ""
	testType, explicitTestType := AccountTestTypeText, false
	if len(testArgs) > 0 {
		prompt = testArgs[0]
	}
	if len(testArgs) > 1 {
		testType, explicitTestType = accountTestTypeFromArgs(testArgs[1])
	}

	if s.httpUpstream == nil {
		return s.sendErrorAndEnd(c, "HTTP upstream not configured")
	}

	billingModel := strings.TrimSpace(modelID)
	if mapped := strings.TrimSpace(account.GetMappedModel(billingModel)); mapped != "" {
		billingModel = mapped
	}
	testModelID := normalizeOpenAIModelForUpstream(account, billingModel)

	var authToken string
	switch account.Type {
	case AccountTypeOAuth:
		if s.grokTokenProvider == nil {
			return s.sendErrorAndEnd(c, "Grok token provider not configured")
		}
		var err error
		// 手动测试不走生产调度资格门：关闭调度、限流/过载/临时冷却中的账号
		// 也应能被管理员探测（#4598），与 Codex/OpenAI 测试行为一致。
		authToken, err = s.grokTokenProvider.GetAccessTokenForManualTest(ctx, account)
		if err != nil {
			return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to get Grok access token: %s", err.Error()))
		}
	case AccountTypeAPIKey:
		authToken = strings.TrimSpace(account.GetCredential("api_key"))
		if authToken == "" {
			return s.sendErrorAndEnd(c, "Grok API key is missing")
		}
	default:
		return s.sendErrorAndEnd(c, fmt.Sprintf("Unsupported Grok account type: %s", account.Type))
	}
	if explicitTestType && testType == AccountTestTypeImage {
		imageModel := strings.TrimSpace(modelID)
		if imageModel == "" {
			imageModel = "grok-imagine-image"
		}
		if mapped := strings.TrimSpace(account.GetMappedModel(imageModel)); mapped != "" {
			imageModel = mapped
		}
		imageModel = NormalizeGrokMediaModelForEndpoint(GrokMediaEndpointImagesGenerations, imageModel, false)
		imagePrompt := strings.TrimSpace(prompt)
		if imagePrompt == "" {
			imagePrompt = defaultGrokImageTestPrompt
		}
		return s.testGrokImageGeneration(c, ctx, account, authToken, imageModel, imagePrompt)
	}

	apiURL, err := buildGrokResponsesURL(account, s.cfg, s.settingService)
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Invalid Grok base URL: %s", err.Error()))
	}

	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()

	payloadBytes, err := buildGrokAccountTestBody(testModelID, prompt)
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create Grok test payload")
	}

	if !agentIdentityTaskRecoveryWasTried(ctx) {
		s.sendEvent(c, TestEvent{Type: "test_start", Model: testModelID})
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create Grok request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+authToken)
	if account.IsGrokOAuth() && isGrokCLIProxyTarget(apiURL) {
		applyGrokCLIHeaders(req.Header)
	}
	applyAccountTestUserAgent(req)
	// 连通性测试与真实转发保持同一套账号级请求头覆写。
	applyOpenCodeUpstreamUserAgent(account, req.URL.String(), req.Header)
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	resp, err := s.httpUpstream.Do(req, proxyURL, account.ID, account.Concurrency)
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Grok Responses API request failed: %s", err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	now := time.Now()
	snapshot := parseGrokQuotaSnapshot(resp.Header, resp.StatusCode, now)
	stampGrokQuotaSnapshotForPlan(account, snapshot, testModelID)
	if snapshot != nil && s.accountRepo != nil {
		resetAt, limited := grokRateLimitResetAtForAccount(account, snapshot, now)
		if limited {
			normalizeGrokExhaustedWindowResets(snapshot, resetAt, now)
		}
		_ = s.accountRepo.UpdateExtra(ctx, account.ID, map[string]any{
			grokQuotaSnapshotExtraKey: snapshot,
		})
		if limited {
			persistGrokRateLimit(ctx, s.accountRepo, account, resetAt)
		} else if isSuccessfulGrokRateLimitRecovery(account, snapshot) {
			clearGrokRateLimitAfterRecovery(ctx, s.accountRepo, account)
		}
	} else if s.accountRepo != nil && isSuccessfulGrokRateLimitRecovery(account, &xai.QuotaSnapshot{StatusCode: resp.StatusCode}) {
		clearGrokRateLimitAfterRecovery(ctx, s.accountRepo, account)
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		if s.accountRepo != nil && !isGrokContentPolicyRejection(resp.StatusCode, body) {
			decision := classifyGrokUpstreamFailure(resp.StatusCode, body, testModelID)
			switch {
			case decision.Class == GrokFailureFreeUsage:
				if resetAt, limited := grokRateLimitResetAtForAccount(account, snapshot, now); limited && resetAt.After(now) {
					persistGrokRateLimit(ctx, s.accountRepo, account, resetAt)
				} else {
					stateCtx, cancel := openAIAccountStateContext(ctx)
					_ = s.accountRepo.SetTempUnschedulable(stateCtx, account.ID, now.Add(grokFreeUsageProbeCooldown), "grok free usage exhausted")
					cancel()
				}
			case decision.Class == GrokFailureBilling && (isGrokSpendingLimitError(body) || strings.Contains(strings.ToLower(decision.Reason), "credit")):
				persistGrokRateLimit(ctx, s.accountRepo, account, grokSpendingLimitResetAt(account, now))
			case resp.StatusCode == http.StatusPaymentRequired:
				// 未能从正文识别可恢复消费限额时，保留既有 30 分钟计费冷却。
				stateCtx, cancel := openAIAccountStateContext(ctx)
				_ = s.accountRepo.SetTempUnschedulable(stateCtx, account.ID, now.Add(30*time.Minute), "grok payment required")
				cancel()
			}
		}
		return s.sendErrorAndEnd(c, fmt.Sprintf("Grok Responses API returned %d: %s", resp.StatusCode, string(body)))
	}

	return s.processOpenAIStream(c, resp.Body)
}

// testGrokImageGeneration 使用账号凭据直接调用 xAI 图片端点并回传预览事件。
func (s *AccountTestService) testGrokImageGeneration(c *gin.Context, ctx context.Context, account *Account, authToken, modelID, prompt string) error {
	apiURL, err := buildGrokMediaURL(account, s.cfg, GrokMediaEndpointImagesGenerations, "")
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Invalid Grok image base URL: %s", err.Error()))
	}

	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()
	s.sendEvent(c, TestEvent{Type: "test_start", Model: modelID})

	payloadBytes, err := json.Marshal(map[string]any{
		"model":           modelID,
		"prompt":          prompt,
		"n":               1,
		"response_format": "b64_json",
	})
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create Grok image test payload")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create Grok image request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+authToken)
	if account.IsGrokOAuth() && isGrokCLIProxyTarget(apiURL) {
		applyGrokCLIHeaders(req.Header)
	}
	applyOpenCodeUpstreamUserAgent(account, req.URL.String(), req.Header)
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	resp, err := s.httpUpstream.Do(req, proxyURL, account.ID, account.Concurrency)
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Grok image request failed: %s", err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to read Grok image response: %s", err.Error()))
	}
	if resp.StatusCode != http.StatusOK {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Grok image API returned %d: %s", resp.StatusCode, string(body)))
	}

	var result struct {
		Data []struct {
			B64JSON       string `json:"b64_json"`
			URL           string `json:"url"`
			RevisedPrompt string `json:"revised_prompt"`
			MimeType      string `json:"mime_type"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to parse Grok image response: %s", err.Error()))
	}
	if len(result.Data) == 0 {
		return s.sendErrorAndEnd(c, "No images returned from Grok API")
	}
	for _, item := range result.Data {
		if item.RevisedPrompt != "" {
			s.sendEvent(c, TestEvent{Type: "content", Text: item.RevisedPrompt})
		}
		mimeType := strings.TrimSpace(item.MimeType)
		if mimeType == "" {
			mimeType = "image/png"
		}
		switch {
		case strings.TrimSpace(item.B64JSON) != "":
			s.sendEvent(c, TestEvent{Type: "image", ImageURL: "data:" + mimeType + ";base64," + item.B64JSON, MimeType: mimeType})
		case strings.TrimSpace(item.URL) != "":
			s.sendEvent(c, TestEvent{Type: "image", ImageURL: item.URL, MimeType: mimeType})
		}
	}
	s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
	return nil
}

// buildGrokAccountTestBody 保留 Responses 探测所需字段，同时使用管理端自定义提示词。
func buildGrokAccountTestBody(model, prompt string) ([]byte, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		model = grokDefaultResponsesModel
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		prompt = grokQuotaProbeInput
	}
	return json.Marshal(map[string]any{
		"model":  model,
		"input":  prompt,
		"stream": true,
	})
}

// testOpenAIChatCompletionsConnection 通过原始 /v1/chat/completions 端点测试 OpenAI 兼容 API Key 账号。
func (s *AccountTestService) testOpenAIChatCompletionsConnection(
	c *gin.Context,
	account *Account,
	testModelID string,
	prompt string,
	normalizedBaseURL string,
	authToken string,
) error {
	ctx := c.Request.Context()
	apiURL := buildOpenAIChatCompletionsURL(normalizedBaseURL)

	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()

	payload := createOpenAIChatCompletionsTestPayload(testModelID, prompt)
	payloadBytes, _ := json.Marshal(payload)

	s.sendEvent(c, TestEvent{Type: "test_start", Model: testModelID})
	s.sendEvent(c, TestEvent{Type: "status", Text: "正在通过 /v1/chat/completions 测试连接"})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create Chat Completions request")
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+authToken)
	s.applyOpenAIAccountTestRouting(c, account, req, false)

	// 账号级请求头覆写：测试请求与真实转发保持一致的最终头
	applyOpenCodeUpstreamUserAgent(account, req.URL.String(), req.Header)
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	resp, err := s.doOpenAIAccountTestUpstream(req, proxyURL, account, s.resolveOpenAIAccountTestTLSProfile(c, account))
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Chat Completions API (/v1/chat/completions) request failed: %s", err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode == http.StatusTooManyRequests {
			s.reconcileOpenAI429State(ctx, account, resp.Header, body)
		}
		if resp.StatusCode == http.StatusUnauthorized && s.accountRepo != nil {
			errMsg := fmt.Sprintf("Chat Completions authentication failed (401): %s", string(body))
			_ = s.accountRepo.SetError(ctx, account.ID, errMsg)
		}
		return s.sendErrorAndEnd(c, fmt.Sprintf("Chat Completions API (/v1/chat/completions) returned %d: %s", resp.StatusCode, string(body)))
	}

	return s.processOpenAIChatCompletionsStream(c, resp.Body)
}

// testOpenAINativeCompactionV2Connection 探测原生 V2（流式 /responses +
// compaction_trigger）。它使用普通模型映射，并只写入 V2 独立能力状态。
func (s *AccountTestService) testOpenAINativeCompactionV2Connection(c *gin.Context, account *Account, testModelID string) error {
	ctx := c.Request.Context()
	credentialAccount := account
	if account.IsShadow() {
		resolved, err := resolveCredentialAccount(ctx, s.accountRepo, account)
		if err != nil {
			return s.sendErrorAndEnd(c, "Failed to resolve account credentials")
		}
		credentialAccount = resolved
	}

	authToken := ""
	apiURL := ""
	isOAuth := false
	switch {
	case credentialAccount.IsOAuth():
		isOAuth = true
		if !credentialAccount.IsOpenAIAgentIdentity() {
			authToken = credentialAccount.GetOpenAIAccessToken()
		}
		if authToken == "" && !credentialAccount.IsOpenAIAgentIdentity() {
			return s.sendErrorAndEnd(c, "No access token available")
		}
		apiURL = chatgptCodexAPIURL
	case account.Type == AccountTypeAPIKey:
		authToken = account.GetOpenAIApiKey()
		if authToken == "" {
			return s.sendErrorAndEnd(c, "No API key available")
		}
		baseURL := account.GetOpenAIBaseURL()
		if baseURL == "" {
			baseURL = "https://api.openai.com"
		}
		normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
		if err != nil {
			return s.sendErrorAndEnd(c, fmt.Sprintf("Invalid base URL: %s", err.Error()))
		}
		apiURL = buildOpenAIResponsesURL(normalizedBaseURL)
	default:
		return s.sendErrorAndEnd(c, fmt.Sprintf("Unsupported account type: %s", account.Type))
	}

	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()

	if isOAuth {
		testModelID = normalizeOpenAIModelForUpstream(credentialAccount, testModelID)
	}
	payloadBytes, _ := json.Marshal(createOpenAICompactProbePayload(testModelID, isOAuth))
	if !agentIdentityTaskRecoveryWasTried(ctx) {
		s.sendEvent(c, TestEvent{Type: "test_start", Model: testModelID})
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create request")
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	// 与真实 V2 请求相同，即使账号覆盖尝试移除该头，后面也会重新补齐。
	ensureOpenAIRemoteCompactionV2BetaFeature(req.Header)
	if credentialAccount.IsOpenAIAgentIdentity() {
		authHeaders, authErr := buildAgentIdentityAuthenticationHeaders(ctx, s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, credentialAccount)
		if authErr != nil {
			return s.sendErrorAndEnd(c, "Failed to build Agent Identity authentication")
		}
		for key, values := range authHeaders {
			for _, value := range values {
				req.Header.Add(key, value)
			}
		}
	} else {
		req.Header.Set("Authorization", "Bearer "+authToken)
	}
	req.Header.Set("OpenAI-Beta", "responses=experimental")
	canonical := resolveCodexOutboundIdentity("")
	req.Header.Set("Originator", canonical.originator)
	req.Header.Set("User-Agent", canonical.userAgent)
	req.Header.Set("Version", canonical.version)
	probeSessionID := compactProbeSessionID(account.ID)
	req.Header.Set("Session_ID", probeSessionID)
	req.Header.Set("Conversation_ID", probeSessionID)
	s.applyOpenAIAccountTestRouting(c, account, req, isOAuth)

	if isOAuth {
		req.Host = "chatgpt.com"
		setOpenAIChatGPTAccountHeaders(req.Header, credentialAccount)
		if fingerprintIDs := resolveCodexFingerprintIDsFromRequest(account, req.Header); fingerprintIDs != nil {
			applyCodexFingerprintHeaders(req.Header, fingerprintIDs)
		}
		enforceOpenAIAccountTestIdentity(c, req.Header)
	}

	// 账号覆盖先执行，再补 V2 协商头，保证探测和真实转发有相同的协议契约。
	applyOpenCodeUpstreamUserAgent(account, req.URL.String(), req.Header)
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)
	ensureOpenAIRemoteCompactionV2BetaFeature(req.Header)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	resp, err := s.doOpenAIAccountTestUpstream(req, proxyURL, account, s.resolveOpenAIAccountTestTLSProfile(c, account))
	if err != nil {
		if s.accountRepo != nil {
			updates := buildOpenAINativeCompactionV2ProbeExtraUpdates(nil, nil, err, false, time.Now())
			_ = s.accountRepo.UpdateExtra(ctx, account.ID, updates)
			mergeAccountExtra(account, updates)
		}
		return s.sendErrorAndEnd(c, fmt.Sprintf("Request failed: %s", err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	body = redactAgentIdentitySensitiveBodyForAccount(ctx, s.accountRepo, credentialAccount, body)
	if !agentIdentityTaskRecoveryWasTried(ctx) && credentialAccount.IsOpenAIAgentIdentity() && isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, body) {
		expectedTaskID := credentialAccount.GetCredential("task_id")
		if err := ensureAgentIdentityTaskForAccount(ctx, s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, credentialAccount, expectedTaskID); err != nil {
			return s.sendErrorAndEnd(c, fmt.Sprintf("Agent Identity task recovery failed: %s", err.Error()))
		}
		c.Request = c.Request.WithContext(markAgentIdentityTaskRecoveryTried(ctx))
		return s.testOpenAINativeCompactionV2Connection(c, account, testModelID)
	}

	compactionFound := openAICompactProbeFoundCompactionItem(body)
	if s.accountRepo != nil {
		updates := buildOpenAINativeCompactionV2ProbeExtraUpdates(resp, body, nil, compactionFound, time.Now())
		if codexUpdates, err := extractOpenAICodexProbeUpdates(resp); err == nil && len(codexUpdates) > 0 {
			updates = mergeExtraUpdates(updates, codexUpdates)
		}
		if len(updates) > 0 {
			_ = s.accountRepo.UpdateExtra(ctx, account.ID, updates)
			mergeAccountExtra(account, updates)
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			s.reconcileOpenAI429State(ctx, account, resp.Header, body)
		}
	}

	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized && s.accountRepo != nil {
			errMsg := fmt.Sprintf("Authentication failed (401): %s", string(body))
			_ = s.accountRepo.SetError(ctx, account.ID, errMsg)
		}
		return s.sendErrorAndEnd(c, fmt.Sprintf("API returned %d: %s", resp.StatusCode, string(body)))
	}
	if !compactionFound {
		return s.sendErrorAndEnd(c, "Upstream returned 2xx without a compaction output item (native remote compaction v2 unsupported on this chain)")
	}

	s.sendEvent(c, TestEvent{Type: "content", Text: "Native remote compaction v2 probe succeeded"})
	s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
	return nil
}

// testOpenAILegacyCompactConnection 仅探测旧版 /responses/compact 兼容路径，并且
// 只更新 legacy 状态，绝不影响原生 V2 能力。
func (s *AccountTestService) testOpenAILegacyCompactConnection(c *gin.Context, account *Account, testModelID string) error {
	ctx := c.Request.Context()
	credentialAccount := account
	if account.IsShadow() {
		resolved, err := resolveCredentialAccount(ctx, s.accountRepo, account)
		if err != nil {
			return s.sendErrorAndEnd(c, "Failed to resolve account credentials")
		}
		credentialAccount = resolved
	}

	authToken := ""
	apiURL := ""
	isOAuth := false

	switch {
	case credentialAccount.IsOAuth():
		isOAuth = true
		if !credentialAccount.IsOpenAIAgentIdentity() {
			authToken = credentialAccount.GetOpenAIAccessToken()
		}
		if authToken == "" && !credentialAccount.IsOpenAIAgentIdentity() {
			return s.sendErrorAndEnd(c, "No access token available")
		}
		apiURL = chatgptCodexAPIURL + "/compact"
	case account.Type == AccountTypeAPIKey:
		authToken = account.GetOpenAIApiKey()
		if authToken == "" {
			return s.sendErrorAndEnd(c, "No API key available")
		}
		baseURL := account.GetOpenAIBaseURL()
		if baseURL == "" {
			baseURL = "https://api.openai.com"
		}
		normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
		if err != nil {
			return s.sendErrorAndEnd(c, fmt.Sprintf("Invalid base URL: %s", err.Error()))
		}
		apiURL = appendOpenAIResponsesRequestPathSuffix(buildOpenAIResponsesURL(normalizedBaseURL), "/compact")
	default:
		return s.sendErrorAndEnd(c, fmt.Sprintf("Unsupported account type: %s", account.Type))
	}

	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()

	payloadBytes, _ := json.Marshal(createOpenAILegacyCompactProbePayload(testModelID))
	if !agentIdentityTaskRecoveryWasTried(ctx) {
		s.sendEvent(c, TestEvent{Type: "test_start", Model: testModelID})
	}

	req, err := http.NewRequestWithContext(ctx, "POST", apiURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create request")
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if credentialAccount.IsOpenAIAgentIdentity() {
		authHeaders, authErr := buildAgentIdentityAuthenticationHeaders(ctx, s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, credentialAccount)
		if authErr != nil {
			return s.sendErrorAndEnd(c, "Failed to build Agent Identity authentication")
		}
		for key, values := range authHeaders {
			for _, value := range values {
				req.Header.Add(key, value)
			}
		}
	} else {
		req.Header.Set("Authorization", "Bearer "+authToken)
	}
	req.Header.Set("OpenAI-Beta", "responses=experimental")
	canonical := resolveCodexOutboundIdentity("")
	req.Header.Set("Originator", canonical.originator)
	req.Header.Set("User-Agent", canonical.userAgent)
	req.Header.Set("Version", canonical.version)
	probeSessionID := legacyCompactProbeSessionID(account.ID)
	req.Header.Set("Session_ID", probeSessionID)
	req.Header.Set("Conversation_ID", probeSessionID)
	s.applyOpenAIAccountTestRouting(c, account, req, isOAuth)

	if isOAuth {
		req.Host = "chatgpt.com"
		setOpenAIChatGPTAccountHeaders(req.Header, credentialAccount)
		// compact 探针同样访问 Codex 上游，测试 UA 覆写完成后必须重新配对身份头。
		enforceOpenAIAccountTestIdentity(c, req.Header)
	}

	// 账号级请求头覆写：测试请求与真实转发保持一致的最终头
	applyOpenCodeUpstreamUserAgent(account, req.URL.String(), req.Header)
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	resp, err := s.doOpenAIAccountTestUpstream(req, proxyURL, account, s.resolveOpenAIAccountTestTLSProfile(c, account))
	if err != nil {
		if s.accountRepo != nil {
			updates := buildOpenAICompactProbeExtraUpdates(nil, nil, err, time.Now())
			_ = s.accountRepo.UpdateExtra(ctx, account.ID, updates)
			mergeAccountExtra(account, updates)
		}
		return s.sendErrorAndEnd(c, fmt.Sprintf("Request failed: %s", err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	body = redactAgentIdentitySensitiveBodyForAccount(ctx, s.accountRepo, credentialAccount, body)
	if !agentIdentityTaskRecoveryWasTried(ctx) && credentialAccount.IsOpenAIAgentIdentity() && isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, body) {
		expectedTaskID := credentialAccount.GetCredential("task_id")
		if err := ensureAgentIdentityTaskForAccount(ctx, s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, credentialAccount, expectedTaskID); err != nil {
			return s.sendErrorAndEnd(c, fmt.Sprintf("Agent Identity task recovery failed: %s", err.Error()))
		}
		c.Request = c.Request.WithContext(markAgentIdentityTaskRecoveryTried(ctx))
		return s.testOpenAILegacyCompactConnection(c, account, testModelID)
	}

	if s.accountRepo != nil {
		updates := buildOpenAICompactProbeExtraUpdates(resp, body, nil, time.Now())
		if codexUpdates, err := extractOpenAICodexProbeUpdates(resp); err == nil && len(codexUpdates) > 0 {
			updates = mergeExtraUpdates(updates, codexUpdates)
		}
		if len(updates) > 0 {
			_ = s.accountRepo.UpdateExtra(ctx, account.ID, updates)
			mergeAccountExtra(account, updates)
		}
		// 探测如返回 429,主动同步限流状态,避免后续短时间内继续选中。
		if resp.StatusCode == http.StatusTooManyRequests {
			s.reconcileOpenAI429State(ctx, account, resp.Header, body)
		}
	}

	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized && s.accountRepo != nil {
			errMsg := fmt.Sprintf("Authentication failed (401): %s", string(body))
			_ = s.accountRepo.SetError(ctx, account.ID, errMsg)
		}
		return s.sendErrorAndEnd(c, fmt.Sprintf("API returned %d: %s", resp.StatusCode, string(body)))
	}

	s.sendEvent(c, TestEvent{Type: "content", Text: "Compact probe succeeded"})
	s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
	return nil
}

func (s *AccountTestService) reconcileOpenAI429State(ctx context.Context, account *Account, headers http.Header, body []byte) {
	if s == nil || s.accountRepo == nil || account == nil {
		return
	}

	persistOpenAI429PlanType(ctx, s.accountRepo, account, body)

	var resetAt *time.Time
	if calculated := calculateOpenAI429ResetTime(headers); calculated != nil {
		resetAt = calculated
	} else if unixTs := parseOpenAIRateLimitResetTime(body); unixTs != nil {
		t := time.Unix(*unixTs, 0)
		resetAt = &t
	}
	if resetAt == nil {
		return
	}

	if err := s.accountRepo.SetRateLimited(ctx, account.ID, *resetAt); err != nil {
		return
	}

	now := time.Now()
	account.RateLimitedAt = &now
	account.RateLimitResetAt = resetAt

	if account.Status == StatusError {
		if err := s.accountRepo.ClearError(ctx, account.ID); err != nil {
			return
		}
		account.Status = StatusActive
		account.ErrorMessage = ""
	}
}

// geminiDefaultTestModel 返回 Gemini 连接测试未指定模型时使用的模型；Google One 账号只能使用其保守模型集。
func geminiDefaultTestModel(account *Account) string {
	if account.IsGeminiGoogleOne() && len(geminicli.GoogleOneModels) > 0 {
		return geminicli.GoogleOneModels[0].ID
	}
	return geminicli.DefaultTestModel
}

// testGeminiAccountConnection tests a Gemini account's connection
func (s *AccountTestService) testGeminiAccountConnection(c *gin.Context, account *Account, modelID string, prompt string, testTypes ...string) error {
	ctx := c.Request.Context()

	// Determine the model to use
	testModelID := modelID
	if testModelID == "" {
		testModelID = geminiDefaultTestModel(account)
	}

	// For static upstream credentials with model mapping, map the model
	if account.Type == AccountTypeAPIKey || account.Type == AccountTypeServiceAccount {
		mapping := account.GetModelMapping()
		if len(mapping) > 0 {
			if mappedModel, exists := mapping[testModelID]; exists {
				testModelID = mappedModel
			}
		}
	}

	// Set SSE headers
	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()

	// Create test payload (Gemini format)
	payload := createGeminiTestPayload(testModelID, prompt, testTypes...)

	// Build request based on account type
	var req *http.Request
	var err error

	switch account.Type {
	case AccountTypeAPIKey:
		req, err = s.buildGeminiAPIKeyRequest(ctx, account, testModelID, payload)
	case AccountTypeOAuth:
		req, err = s.buildGeminiOAuthRequest(ctx, account, testModelID, payload)
	case AccountTypeServiceAccount:
		req, err = s.buildGeminiServiceAccountRequest(ctx, account, testModelID, payload)
	default:
		return s.sendErrorAndEnd(c, fmt.Sprintf("Unsupported account type: %s", account.Type))
	}

	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to build request: %s", err.Error()))
	}

	// Send test_start event
	s.sendEvent(c, TestEvent{Type: "test_start", Model: testModelID})

	// Get proxy and execute request
	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	resp, err := s.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, s.resolveTLSProfile(account))
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Request failed: %s", err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return s.sendErrorAndEnd(c, fmt.Sprintf("API returned %d: %s", resp.StatusCode, string(body)))
	}

	// Process SSE stream
	return s.processGeminiStream(c, resp.Body)
}

// routeAntigravityTest 路由 Antigravity 账号的测试请求。
// APIKey 类型走原生协议（与 gateway_handler 路由一致），OAuth/Upstream 走 CRS 中转。
func (s *AccountTestService) routeAntigravityTest(c *gin.Context, account *Account, modelID string, prompt string, testTypes ...string) error {
	testType, explicitTestType := accountTestTypeFromArgs(testTypes...)
	if account.Type == AccountTypeAPIKey {
		if (explicitTestType && testType == AccountTestTypeImage) || strings.HasPrefix(strings.ToLower(modelID), "gemini-") {
			return s.testGeminiAccountConnection(c, account, modelID, prompt, testTypes...)
		}
		return s.testClaudeAccountConnection(c, account, modelID, prompt)
	}
	if explicitTestType && testType == AccountTestTypeImage && !isImageGenerationModel(resolveFinalAntigravityModelKey(c.Request.Context(), account, modelID)) {
		return s.sendErrorAndEnd(c, "Please select an image generation model for the image test")
	}
	return s.testAntigravityAccountConnection(c, account, modelID, prompt)
}

func (s *AccountTestService) testQoderAccountConnection(c *gin.Context, account *Account, modelID string, prompt string) error {
	if account.Type != AccountTypeCosy {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Unsupported account type: %s", account.Type))
	}

	ctx := c.Request.Context()
	testModelID := strings.TrimSpace(modelID)
	if testModelID == "" {
		testModelID = defaultQoderTestModel
	}
	testPrompt := strings.TrimSpace(prompt)
	if testPrompt == "" {
		testPrompt = "hi"
	}

	sessionProvider := s.qoderSessionProvider
	if sessionProvider == nil {
		sessionProvider = NewQoderTokenProvider()
	}
	if strings.TrimSpace(account.GetCredential("pat")) != "" {
		if invalidator, ok := sessionProvider.(qoderAccountTestSessionInvalidator); ok {
			invalidator.Invalidate(account.ID)
		}
	}
	session, err := sessionProvider.GetSession(ctx, account)
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Qoder session failed: %s", err.Error()))
	}
	site, err := qoderSiteForAccount(account)
	if err != nil {
		return s.sendErrorAndEnd(c, err.Error())
	}

	requestBody, err := json.Marshal(map[string]any{
		"model":      testModelID,
		"messages":   []map[string]string{{"role": "user", "content": testPrompt}},
		"max_tokens": 16,
		"stream":     true,
	})
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to encode Qoder test payload")
	}
	requestBody = applyQoderAccountModelMapping(account, requestBody)
	payload, modelKey, err := BuildQoderPayloadFromChatCompletionsForSite(requestBody, qoderUserType(account), site)
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to build Qoder test payload: %s", err.Error()))
	}
	payloadBody, err := json.Marshal(payload)
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to encode Qoder test payload")
	}

	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()

	s.sendEvent(c, TestEvent{Type: "test_start", Model: testModelID})
	if site == qoder.SiteGlobal {
		if err := s.probeQoderUserInfo(ctx, account, session); err != nil {
			return s.sendErrorAndEnd(c, err.Error())
		}
	}
	s.sendEvent(c, TestEvent{Type: "status", Text: "正在通过 Qoder COSY 测试连接"})

	client, err := qoderStreamClientForAccount(s.qoderClient, account)
	if err != nil {
		return s.sendErrorAndEnd(c, err.Error())
	}
	headers := map[string]string{
		"x-model-key":    modelKey,
		"x-model-source": "system",
	}
	if doer := newQoderRequestDoer(account, s.httpUpstream, s.tlsFPProfileService); doer != nil {
		if doerClient, ok := client.(qoderStreamClientWithDoer); ok {
			resp, err := doerClient.StreamRequestContextWithDoer(ctx, session, "", payloadBody, headers, doer)
			if err != nil {
				return s.sendErrorAndEnd(c, err.Error())
			}
			return s.processQoderStream(c, resp.Body)
		}
	}
	resp, err := client.StreamRequestContext(ctx, session, "", payloadBody, headers)
	if err != nil {
		return s.sendErrorAndEnd(c, err.Error())
	}

	return s.processQoderStream(c, resp.Body)
}

func (s *AccountTestService) probeQoderUserInfo(ctx context.Context, account *Account, session *qoder.SessionContext) error {
	if session == nil || session.Identity == nil {
		return errors.New("qoder session identity is empty")
	}
	token := strings.TrimSpace(session.Identity.SecurityOauthToken)
	if token == "" {
		token = strings.TrimSpace(account.GetCredential("security_oauth_token"))
	}
	if token == "" {
		return errors.New("qoder security_oauth_token is empty")
	}
	client := s.qoderOAuthClient
	var userInfo *qoder.UserInfo
	var err error
	if client != nil {
		userInfo, err = client.GetUserInfo(ctx, token)
	} else {
		userInfo, err = s.getQoderUserInfoForAccount(ctx, account, token)
	}
	if err != nil {
		return fmt.Errorf("qoder userinfo probe failed: %w", err)
	}
	if userInfo != nil {
		if session.Identity.UID == "" && strings.TrimSpace(userInfo.ID) != "" {
			session.Identity.UID = strings.TrimSpace(userInfo.ID)
		}
		if session.Identity.Name == "" && strings.TrimSpace(userInfo.Name) != "" {
			session.Identity.Name = strings.TrimSpace(userInfo.Name)
		}
	}
	return nil
}

func (s *AccountTestService) getQoderUserInfoForAccount(ctx context.Context, account *Account, token string) (*qoder.UserInfo, error) {
	profile, err := qoderProfileForAccount(account)
	if err != nil {
		return nil, err
	}
	if doer := newQoderRequestDoer(account, s.httpUpstream, s.tlsFPProfileService); doer != nil {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, profile.OpenAPIBaseURL+qoder.UserInfoPath, nil)
		if err != nil {
			return nil, fmt.Errorf("qoder: create userinfo request: %w", err)
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
		req.Header.Set("User-Agent", profile.OpenAPIUserAgent())

		resp, err := doer(req)
		if err != nil {
			return nil, fmt.Errorf("qoder: userinfo request: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			return nil, fmt.Errorf("qoder: userinfo failed with status %d: %s", resp.StatusCode, qoder.RedactSensitiveText(string(body)))
		}

		var info qoder.UserInfo
		if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
			return nil, fmt.Errorf("qoder: parse userinfo response: %w", err)
		}
		return &info, nil
	}
	return qoder.NewOAuthClientForProfile(profile, nil).GetUserInfo(ctx, token)
}

// testAntigravityAccountConnection tests an Antigravity account's connection
// 支持 Claude 和 Gemini 两种协议，使用非流式请求
func (s *AccountTestService) testAntigravityAccountConnection(c *gin.Context, account *Account, modelID string, prompt ...string) error {
	ctx := c.Request.Context()

	// 默认模型：Claude 使用 claude-sonnet-4-5，Gemini 使用 gemini-3-pro-preview
	testModelID := modelID
	if testModelID == "" {
		testModelID = "claude-sonnet-4-5"
	}

	if s.antigravityGatewayService == nil {
		return s.sendErrorAndEnd(c, "Antigravity gateway service not configured")
	}

	// Set SSE headers
	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()

	// Send test_start event
	s.sendEvent(c, TestEvent{Type: "test_start", Model: testModelID})

	// 调用 AntigravityGatewayService.TestConnection（复用协议转换逻辑）
	result, err := s.antigravityGatewayService.TestConnection(ctx, account, testModelID, prompt...)
	if err != nil {
		return s.sendErrorAndEnd(c, err.Error())
	}

	// 发送响应内容
	if result.Text != "" {
		s.sendEvent(c, TestEvent{Type: "content", Text: result.Text})
	}

	// 图片测试复用现有安全图片展示事件。
	for _, image := range result.Images {
		s.sendEvent(c, TestEvent{Type: "image", ImageURL: image.ImageURL, MimeType: image.MimeType})
	}
	s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
	return nil
}

// buildGeminiAPIKeyRequest builds request for Gemini API Key accounts
func (s *AccountTestService) buildGeminiAPIKeyRequest(ctx context.Context, account *Account, modelID string, payload []byte) (*http.Request, error) {
	apiKey := account.GetCredential("api_key")
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("no API key available")
	}

	baseURL := account.GetCredential("base_url")
	if baseURL == "" {
		baseURL = geminicli.AIStudioBaseURL
	}
	normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return nil, err
	}

	// Use streamGenerateContent for real-time feedback
	fullURL, err := buildGeminiAIStudioModelActionURL(normalizedBaseURL, modelID, "streamGenerateContent", true)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, "POST", fullURL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", apiKey)
	applyAccountTestUserAgent(req)

	return req, nil
}

// buildGeminiOAuthRequest builds request for Gemini OAuth accounts
func (s *AccountTestService) buildGeminiOAuthRequest(ctx context.Context, account *Account, modelID string, payload []byte) (*http.Request, error) {
	if s.geminiTokenProvider == nil {
		return nil, fmt.Errorf("gemini token provider not configured")
	}

	// Get access token (auto-refreshes if needed)
	accessToken, err := s.geminiTokenProvider.GetAccessToken(ctx, account)
	if err != nil {
		return nil, fmt.Errorf("failed to get access token: %w", err)
	}

	projectID := strings.TrimSpace(account.GetCredential("project_id"))
	if projectID == "" {
		// AI Studio OAuth mode (no project_id): call generativelanguage API directly with Bearer token.
		baseURL := account.GetCredential("base_url")
		if strings.TrimSpace(baseURL) == "" {
			baseURL = geminicli.AIStudioBaseURL
		}
		normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
		if err != nil {
			return nil, err
		}
		fullURL, err := buildGeminiAIStudioModelActionURL(normalizedBaseURL, modelID, "streamGenerateContent", true)
		if err != nil {
			return nil, err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+accessToken)
		applyAccountTestUserAgent(req)
		return req, nil
	}

	// Code Assist mode (with project_id)
	return s.buildCodeAssistRequest(ctx, accessToken, projectID, modelID, payload)
}

func (s *AccountTestService) buildGeminiServiceAccountRequest(ctx context.Context, account *Account, modelID string, payload []byte) (*http.Request, error) {
	fullURL, err := buildVertexGeminiAccountURL(account, modelID, "streamGenerateContent", true, "")
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := setVertexGeminiAuth(ctx, req, account, s.geminiTokenProvider); err != nil {
		return nil, err
	}
	applyAccountTestUserAgent(req)
	return req, nil
}

// buildCodeAssistRequest builds request for Google Code Assist API (used by Gemini CLI and Antigravity)
func (s *AccountTestService) buildCodeAssistRequest(ctx context.Context, accessToken, projectID, modelID string, payload []byte) (*http.Request, error) {
	var inner map[string]any
	if err := json.Unmarshal(payload, &inner); err != nil {
		return nil, err
	}

	wrapped := map[string]any{
		"model":   modelID,
		"project": projectID,
		"request": inner,
	}
	wrappedBytes, _ := json.Marshal(wrapped)

	normalizedBaseURL, err := s.validateUpstreamBaseURL(geminicli.GeminiCliBaseURL)
	if err != nil {
		return nil, err
	}
	fullURL := fmt.Sprintf("%s/v1internal:streamGenerateContent?alt=sse", normalizedBaseURL)

	req, err := http.NewRequestWithContext(ctx, "POST", fullURL, bytes.NewReader(wrappedBytes))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("User-Agent", geminicli.GeminiCLIUserAgent)
	applyAccountTestUserAgent(req)

	return req, nil
}

// createGeminiTestPayload creates a minimal test payload for Gemini API.
// 显式图片类型使用图片生成配置；未指定类型时保留旧模型名兼容判断。
func createGeminiTestPayload(modelID string, prompt string, testTypes ...string) []byte {
	testType, explicitTestType := accountTestTypeFromArgs(testTypes...)
	useImageTest := (explicitTestType && testType == AccountTestTypeImage) ||
		(!explicitTestType && isImageGenerationModel(modelID))
	if useImageTest {
		imagePrompt := strings.TrimSpace(prompt)
		if imagePrompt == "" {
			imagePrompt = defaultGeminiImageTestPrompt
		}

		payload := map[string]any{
			"contents": []map[string]any{
				{
					"role": "user",
					"parts": []map[string]any{
						{"text": imagePrompt},
					},
				},
			},
			"generationConfig": map[string]any{
				"responseModalities": []string{"TEXT", "IMAGE"},
				"imageConfig": map[string]any{
					"aspectRatio": "1:1",
				},
			},
		}
		bytes, _ := json.Marshal(payload)
		return bytes
	}

	textPrompt := strings.TrimSpace(prompt)
	if textPrompt == "" {
		textPrompt = defaultGeminiTextTestPrompt
	}

	payload := map[string]any{
		"contents": []map[string]any{
			{
				"role": "user",
				"parts": []map[string]any{
					{"text": textPrompt},
				},
			},
		},
		"systemInstruction": map[string]any{
			"parts": []map[string]any{
				{"text": "You are a helpful AI assistant."},
			},
		},
	}
	bytes, _ := json.Marshal(payload)
	return bytes
}

// processGeminiStream processes SSE stream from Gemini API
func (s *AccountTestService) processGeminiStream(c *gin.Context, body io.Reader) error {
	reader := bufio.NewReader(body)

	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
				return nil
			}
			return s.sendErrorAndEnd(c, fmt.Sprintf("Stream read error: %s", err.Error()))
		}

		line = strings.TrimSpace(line)
		if line == "" || !strings.HasPrefix(line, "data: ") {
			continue
		}

		jsonStr := strings.TrimPrefix(line, "data: ")
		if jsonStr == "[DONE]" {
			s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
			return nil
		}

		var data map[string]any
		if err := json.Unmarshal([]byte(jsonStr), &data); err != nil {
			continue
		}

		// Support two Gemini response formats:
		// - AI Studio: {"candidates": [...]}
		// - Gemini CLI: {"response": {"candidates": [...]}}
		if resp, ok := data["response"].(map[string]any); ok && resp != nil {
			data = resp
		}
		if candidates, ok := data["candidates"].([]any); ok && len(candidates) > 0 {
			if candidate, ok := candidates[0].(map[string]any); ok {
				// Extract content first (before checking completion)
				if content, ok := candidate["content"].(map[string]any); ok {
					if parts, ok := content["parts"].([]any); ok {
						for _, part := range parts {
							if partMap, ok := part.(map[string]any); ok {
								if text, ok := partMap["text"].(string); ok && text != "" {
									s.sendEvent(c, TestEvent{Type: "content", Text: text})
								}
								if inlineData, ok := partMap["inlineData"].(map[string]any); ok {
									mimeType, _ := inlineData["mimeType"].(string)
									data, _ := inlineData["data"].(string)
									if strings.HasPrefix(strings.ToLower(mimeType), "image/") && data != "" {
										s.sendEvent(c, TestEvent{
											Type:     "image",
											ImageURL: fmt.Sprintf("data:%s;base64,%s", mimeType, data),
											MimeType: mimeType,
										})
									}
								}
							}
						}
					}
				}

				// Check for completion after extracting content
				if finishReason, ok := candidate["finishReason"].(string); ok && finishReason != "" {
					s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
					return nil
				}
			}
		}

		// Handle errors
		if errData, ok := data["error"].(map[string]any); ok {
			errorMsg := "Unknown error"
			if msg, ok := errData["message"].(string); ok {
				errorMsg = msg
			}
			return s.sendErrorAndEnd(c, errorMsg)
		}
	}
}

// createOpenAITestPayload creates a test payload for OpenAI Responses API
func createOpenAITestPayload(modelID string, prompt string, isOAuth bool) map[string]any {
	testPrompt := strings.TrimSpace(prompt)
	if testPrompt == "" {
		testPrompt = "hi"
	}
	payload := map[string]any{
		"model": modelID,
		"input": []map[string]any{
			{
				"role": "user",
				"content": []map[string]any{
					{
						"type": "input_text",
						"text": testPrompt,
					},
				},
			},
		},
		"stream": true,
	}

	// OAuth accounts using ChatGPT internal API require store: false
	if isOAuth {
		payload["store"] = false
	}

	// 官方 API Key 探测会在确定最终地址后删除默认指令。
	payload["instructions"] = openai.DefaultInstructions

	return payload
}

func createOpenAIChatCompletionsTestPayload(modelID string, prompt string) map[string]any {
	testPrompt := strings.TrimSpace(prompt)
	if testPrompt == "" {
		testPrompt = "hi"
	}

	return map[string]any{
		"model": modelID,
		"messages": []map[string]any{
			{
				"role":    "user",
				"content": testPrompt,
			},
		},
		"stream": true,
	}
}

// processClaudeStream processes the SSE stream from Claude API
func (s *AccountTestService) processClaudeStream(c *gin.Context, body io.Reader) error {
	reader := bufio.NewReader(body)

	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
				return nil
			}
			return s.sendErrorAndEnd(c, fmt.Sprintf("Stream read error: %s", err.Error()))
		}

		line = strings.TrimSpace(line)
		if line == "" || !sseDataPrefix.MatchString(line) {
			continue
		}

		jsonStr := sseDataPrefix.ReplaceAllString(line, "")
		if jsonStr == "[DONE]" {
			s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
			return nil
		}

		var data map[string]any
		if err := json.Unmarshal([]byte(jsonStr), &data); err != nil {
			continue
		}

		eventType, _ := data["type"].(string)

		switch eventType {
		case "content_block_delta":
			if delta, ok := data["delta"].(map[string]any); ok {
				if text, ok := delta["text"].(string); ok {
					s.sendEvent(c, TestEvent{Type: "content", Text: text})
				}
			}
		case "message_stop":
			s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
			return nil
		case "error":
			errorMsg := "Unknown error"
			if errData, ok := data["error"].(map[string]any); ok {
				if msg, ok := errData["message"].(string); ok {
					errorMsg = msg
				}
			}
			return s.sendErrorAndEnd(c, errorMsg)
		}
	}
}

func (s *AccountTestService) processQoderStream(c *gin.Context, body io.ReadCloser) error {
	if body == nil {
		return s.sendErrorAndEnd(c, "Qoder response body is nil")
	}
	defer func() { _ = body.Close() }()

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), defaultMaxLineSize)
	seenEvent := false
	for scanner.Scan() {
		events, err := qoder.ParseSSELine(scanner.Text())
		if err != nil {
			return s.sendErrorAndEnd(c, err.Error())
		}
		for _, event := range events {
			seenEvent = true
			if event.Type == "text_delta" && event.Text != "" {
				s.sendEvent(c, TestEvent{Type: "content", Text: event.Text})
			}
			if event.IsDone {
				s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
				return nil
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Qoder stream read error: %s", err.Error()))
	}
	if seenEvent {
		s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
		return nil
	}
	return s.sendErrorAndEnd(c, "Qoder stream ended before any response")
}

// processOpenAIChatCompletionsStream 处理 OpenAI 兼容 Chat Completions API 返回的 SSE 分片。
func (s *AccountTestService) processOpenAIChatCompletionsStream(c *gin.Context, body io.Reader) error {
	reader := bufio.NewReader(body)
	seenJSON := false
	seenFinish := false
	seenText := false
	complete := func() error {
		if !seenText {
			return s.sendErrorAndEnd(c, "Chat Completions test finished without text output")
		}
		s.sendEvent(c, TestEvent{Type: "status", Text: "已通过 /v1/chat/completions 验证"})
		s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
		return nil
	}

	for {
		line, err := reader.ReadString('\n')
		if err != nil && (err != io.EOF || len(line) == 0) {
			if err == io.EOF {
				if seenFinish {
					return complete()
				}
				if seenJSON {
					return s.sendErrorAndEnd(c, "Chat Completions stream from /v1/chat/completions ended before [DONE]")
				}
				return s.sendErrorAndEnd(c, "Invalid Chat Completions response from /v1/chat/completions: expected SSE JSON data")
			}
			return s.sendErrorAndEnd(c, fmt.Sprintf("Chat Completions stream read error from /v1/chat/completions: %s", err.Error()))
		}

		line = strings.TrimSpace(line)
		if line == "" || !sseDataPrefix.MatchString(line) {
			continue
		}

		jsonStr := sseDataPrefix.ReplaceAllString(line, "")
		if jsonStr == "[DONE]" {
			return complete()
		}

		var data map[string]any
		if err := json.Unmarshal([]byte(jsonStr), &data); err != nil {
			return s.sendErrorAndEnd(c, "Invalid Chat Completions response from /v1/chat/completions: expected JSON data")
		}
		seenJSON = true

		if errData, ok := data["error"].(map[string]any); ok {
			errorMsg := "Chat Completions API (/v1/chat/completions) returned an error"
			if msg, ok := errData["message"].(string); ok && msg != "" {
				errorMsg = msg
			}
			return s.sendErrorAndEnd(c, fmt.Sprintf("Chat Completions API (/v1/chat/completions) error: %s", errorMsg))
		}

		choices, ok := data["choices"].([]any)
		if !ok {
			continue
		}
		for _, choiceValue := range choices {
			choice, ok := choiceValue.(map[string]any)
			if !ok {
				continue
			}
			if delta, ok := choice["delta"].(map[string]any); ok {
				if text, ok := delta["content"].(string); ok && text != "" {
					seenText = seenText || strings.TrimSpace(text) != ""
					s.sendEvent(c, TestEvent{Type: "content", Text: text})
				}
			}
			if message, ok := choice["message"].(map[string]any); ok && !seenText {
				if text, ok := message["content"].(string); ok && text != "" {
					seenText = strings.TrimSpace(text) != ""
					s.sendEvent(c, TestEvent{Type: "content", Text: text})
				}
			}
			if finishReason, ok := choice["finish_reason"].(string); ok && finishReason != "" {
				seenFinish = true
			}
		}
	}
}
func (s *AccountTestService) processOpenAIStream(c *gin.Context, body io.Reader) error {
	reader := bufio.NewReader(body)
	seenText := false
	// 兼容只在末帧提供完整文本的中继，避免重复展示流式内容。
	var doneText, itemText strings.Builder

	for {
		line, err := reader.ReadString('\n')
		if err != nil && (err != io.EOF || len(line) == 0) {
			if err == io.EOF {
				return s.sendErrorAndEnd(c, "Stream ended before response.completed")
			}
			return s.sendErrorAndEnd(c, fmt.Sprintf("Stream read error: %s", err.Error()))
		}

		line = strings.TrimSpace(line)
		if line == "" || !sseDataPrefix.MatchString(line) {
			continue
		}

		jsonStr := sseDataPrefix.ReplaceAllString(line, "")
		if jsonStr == "[DONE]" {
			return s.sendErrorAndEnd(c, "Stream ended before response.completed")
		}

		var data map[string]any
		if err := json.Unmarshal([]byte(jsonStr), &data); err != nil {
			continue
		}

		eventType, _ := data["type"].(string)

		switch eventType {
		case "response.output_text.delta":
			if delta, ok := data["delta"].(string); ok && delta != "" {
				seenText = seenText || strings.TrimSpace(delta) != ""
				s.sendEvent(c, TestEvent{Type: "content", Text: delta})
			}
		case "response.output_text.done":
			if text, ok := data["text"].(string); ok && !seenText {
				_, _ = doneText.WriteString(text)
			}
		case "response.output_item.done":
			if !seenText && doneText.Len() == 0 {
				_, _ = itemText.WriteString(extractOpenAIResponsesCompletedText(map[string]any{"output": []any{data["item"]}}))
			}
		case "response.completed", "response.done":
			response, _ := data["response"].(map[string]any)
			switch response["status"] {
			case "failed", "canceled", "cancelled", "incomplete":
				return s.sendErrorAndEnd(c, "Responses test ended without a successful completion")
			}

			if !seenText {
				text, _ := response["output_text"].(string)
				if strings.TrimSpace(text) == "" {
					text = extractOpenAIResponsesCompletedText(response)
				}
				if strings.TrimSpace(text) == "" {
					text = doneText.String()
				}
				if strings.TrimSpace(text) == "" {
					text = itemText.String()
				}
				if strings.TrimSpace(text) == "" {
					return s.sendErrorAndEnd(c, "Responses test finished without text output")
				}
				s.sendEvent(c, TestEvent{Type: "content", Text: text})
			}
			s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
			return nil
		case "response.failed":
			errorMsg := "OpenAI response failed"
			if responseData, ok := data["response"].(map[string]any); ok {
				if errData, ok := responseData["error"].(map[string]any); ok {
					if msg, ok := errData["message"].(string); ok && msg != "" {
						errorMsg = msg
					}
				}
			}
			return s.sendErrorAndEnd(c, errorMsg)
		case "error":
			errorMsg := "Unknown error"
			if errData, ok := data["error"].(map[string]any); ok {
				if msg, ok := errData["message"].(string); ok {
					errorMsg = msg
				}
			}
			return s.sendErrorAndEnd(c, errorMsg)
		}
	}
}

// testOpenAIImageAPIKey tests OpenAI image generation using an API Key account.
func (s *AccountTestService) testOpenAIImageAPIKey(c *gin.Context, ctx context.Context, account *Account, modelID, prompt string) error {
	authToken := account.GetOpenAIApiKey()
	if authToken == "" {
		return s.sendErrorAndEnd(c, "No API key available")
	}

	baseURL := account.GetOpenAIBaseURL()
	if baseURL == "" {
		baseURL = "https://api.openai.com"
	}
	normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Invalid base URL: %s", err.Error()))
	}
	apiURL := buildOpenAIImagesURL(normalizedBaseURL, openAIImagesGenerationsEndpoint)

	// Set SSE headers
	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()

	s.sendEvent(c, TestEvent{Type: "test_start", Model: modelID})

	payload := map[string]any{
		"model":  modelID,
		"prompt": prompt,
		"n":      1,
	}
	// GPT Image 模型默认返回 base64 且会拒绝 response_format；dall-e 等旧模型仍显式请求 b64_json。
	if !IsGPTImageGenerationModel(modelID) {
		payload["response_format"] = "b64_json"
	}
	payloadBytes, _ := json.Marshal(payload)

	req, err := http.NewRequestWithContext(ctx, "POST", apiURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create request")
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+authToken)
	s.applyOpenAIAccountTestRouting(c, account, req, false)

	// 账号级请求头覆写：测试请求与真实转发保持一致的最终头
	applyOpenCodeUpstreamUserAgent(account, req.URL.String(), req.Header)
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	resp, err := s.doOpenAIAccountTestUpstream(req, proxyURL, account, s.resolveOpenAIAccountTestTLSProfile(c, account))
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Request failed: %s", err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to read response: %s", err.Error()))
	}

	if resp.StatusCode != http.StatusOK {
		return s.sendErrorAndEnd(c, fmt.Sprintf("API returned %d: %s", resp.StatusCode, string(body)))
	}

	// 解析 {"data": [{"b64_json": "...", "url": "...", "revised_prompt": "..."}]}；
	// 不发 response_format 时部分兼容上游可能返回 url，因此同时兼容两种形态。
	var result struct {
		Data []struct {
			B64JSON       string `json:"b64_json"`
			URL           string `json:"url"`
			RevisedPrompt string `json:"revised_prompt"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to parse response: %s", err.Error()))
	}

	if len(result.Data) == 0 {
		return s.sendErrorAndEnd(c, "No images returned from API")
	}

	imageCount := 0
	for _, item := range result.Data {
		if item.RevisedPrompt != "" {
			s.sendEvent(c, TestEvent{Type: "content", Text: item.RevisedPrompt})
		}
		if b64 := strings.TrimSpace(item.B64JSON); b64 != "" {
			imageCount++
			s.sendEvent(c, TestEvent{
				Type:     "image",
				ImageURL: "data:image/png;base64," + b64,
				MimeType: "image/png",
			})
		} else if imageURL := strings.TrimSpace(item.URL); imageURL != "" {
			imageCount++
			s.sendEvent(c, TestEvent{Type: "image", ImageURL: imageURL})
		}
	}
	// 至少拿到一张可用图片（非空 base64 或非空 URL）才算成功：空对象、空白 URL 或只有 revised_prompt
	// 都说明账号没有实际产出，不能把异常账号标记为可用。
	if imageCount == 0 {
		return s.sendErrorAndEnd(c, "No images returned from API")
	}

	s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
	return nil
}

// testOpenAIImageOAuth 与正式转发共用原生 Codex Images 白名单和请求字段，保留测试专用 SSE 展示。
func (s *AccountTestService) testOpenAIImageOAuth(c *gin.Context, ctx context.Context, account *Account, modelID, prompt string) error {
	credentialAccount := account
	if account.IsShadow() {
		resolved, err := resolveCredentialAccount(ctx, s.accountRepo, account)
		if err != nil {
			return s.sendErrorAndEnd(c, "Failed to resolve account credentials")
		}
		credentialAccount = resolved
	}
	authToken := ""
	if !credentialAccount.IsOpenAIAgentIdentity() {
		authToken = credentialAccount.GetOpenAIAccessToken()
	}
	if authToken == "" && !credentialAccount.IsOpenAIAgentIdentity() {
		return s.sendErrorAndEnd(c, "No access token available")
	}

	// Set SSE headers
	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()

	if !isOpenAIImagesForceResponses(ctx) {
		s.sendEvent(c, TestEvent{Type: "test_start", Model: modelID})
	}

	parsed := &OpenAIImagesRequest{
		Endpoint: openAIImagesGenerationsEndpoint,
		Model:    strings.TrimSpace(modelID),
		Prompt:   prompt,
	}
	applyOpenAIImagesDefaults(parsed)

	upstreamModel := resolveOpenAIAccountUpstreamModelForRequest(account, parsed.Model, false, false)
	direct := usesCodexDirectImages(upstreamModel) && !isOpenAIImagesForceResponses(ctx)
	var responsesBody []byte
	var targetURL string
	var err error
	if direct {
		responsesBody, targetURL, err = buildOpenAIImagesOAuthPayload(parsed, upstreamModel)
	} else {
		responsesBody, err = buildOpenAIImagesResponsesRequest(parsed, upstreamModel)
		targetURL = chatgptCodexURL
	}
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to build image request: %s", err.Error()))
	}

	if direct {
		s.sendEvent(c, TestEvent{Type: "content", Text: "Calling Codex /images/generations...\n"})
	} else {
		s.sendEvent(c, TestEvent{Type: "content", Text: "Calling Codex /responses image tool...\n"})
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(responsesBody))
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create request")
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
	req.Host = "chatgpt.com"
	if credentialAccount.IsOpenAIAgentIdentity() {
		authHeaders, authErr := buildAgentIdentityAuthenticationHeaders(ctx, s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, credentialAccount)
		if authErr != nil {
			return s.sendErrorAndEnd(c, "Failed to build Agent Identity authentication")
		}
		for key, values := range authHeaders {
			for _, value := range values {
				req.Header.Add(key, value)
			}
		}
	} else {
		req.Header.Set("Authorization", "Bearer "+authToken)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("OpenAI-Beta", "responses=experimental")
	if direct {
		req.Header.Del("OpenAI-Beta")
		req.Header.Set("Accept", "application/json")
	}
	req.Header.Set("originator", resolveCodexOutboundIdentity("").originator)
	if customUA := strings.TrimSpace(credentialAccount.GetOpenAIUserAgent()); customUA != "" {
		req.Header.Set("User-Agent", customUA)
	} else {
		req.Header.Set("User-Agent", CodexCanonicalUserAgent())
	}
	s.applyOpenAIAccountTestRouting(c, account, req, true)
	setOpenAIChatGPTAccountHeaders(req.Header, credentialAccount)
	// 与真实转发一致：originator 与最终 User-Agent 首段配套（原 opencode 与 Codex UA 错配会 404，issue #3901）。
	enforceOpenAIAccountTestIdentity(c, req.Header)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	resp, err := s.doOpenAIAccountTestUpstream(req, proxyURL, account, s.resolveOpenAIAccountTestTLSProfile(c, account))
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Image upstream request failed: %s", err.Error()))
	}
	defer func() {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
	}()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		body = redactAgentIdentitySensitiveBodyForAccount(ctx, s.accountRepo, credentialAccount, body)
		if direct && (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed) {
			_ = resp.Body.Close()
			return s.testOpenAIImageOAuth(c, withOpenAIImagesForceResponses(ctx), account, modelID, prompt)
		}
		message := strings.TrimSpace(extractUpstreamErrorMessage(body))
		if message == "" {
			message = fmt.Sprintf("Image upstream returned %d", resp.StatusCode)
		}
		return s.sendErrorAndEnd(c, message)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to read image response: %s", err.Error()))
	}
	body = redactAgentIdentitySensitiveBodyForAccount(ctx, s.accountRepo, credentialAccount, body)

	var results []openAIResponsesImageResult
	if direct {
		results, err = parseCodexDirectImagesResponse(body)
	} else {
		if upstreamErr := extractOpenAIImagesUpstreamError(body); upstreamErr != nil {
			return s.sendErrorAndEnd(c, upstreamErr.clientMessage())
		}
		results, _, _, _, _, err = collectOpenAIImagesFromResponsesBody(body)
	}
	if err != nil {
		return s.sendErrorAndEnd(c, fmt.Sprintf("Failed to parse image response: %s", err.Error()))
	}
	if len(results) == 0 {
		return s.sendErrorAndEnd(c, "No images returned from responses API")
	}

	for _, item := range results {
		if item.RevisedPrompt != "" {
			s.sendEvent(c, TestEvent{Type: "content", Text: item.RevisedPrompt})
		}
		mimeType := openAIImageOutputMIMEType(item.OutputFormat)
		s.sendEvent(c, TestEvent{
			Type:     "image",
			ImageURL: "data:" + mimeType + ";base64," + item.Result,
			MimeType: mimeType,
		})
	}

	s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
	return nil
}

func (s *AccountTestService) sendEvent(c *gin.Context, event TestEvent) {
	event.TestID = accountTestLogID(c)
	if event.Type == "test_complete" {
		if suppress, ok := c.Get(accountTestSuppressCompletionContextKey); ok {
			if suppressCompletion, _ := suppress.(bool); suppressCompletion {
				return
			}
		}
	}
	eventJSON, _ := json.Marshal(event)
	if _, err := fmt.Fprintf(c.Writer, "data: %s\n\n", eventJSON); err != nil {
		slog.Warn("account_test_sse_write_failed", accountTestLogAttrs(c)...)
		return
	}
	c.Writer.Flush()
}

// sendErrorAndEnd sends an error event and ends the stream
func (s *AccountTestService) sendErrorAndEnd(c *gin.Context, errorMsg string) error {
	// 上游错误可能回显凭据或任意响应体，服务日志仅保存关联 ID，详情留在管理员响应。
	slog.Warn("account_test_failed", accountTestLogAttrs(c)...)
	if value, exists := c.Get("account_test_account"); exists {
		if account, ok := value.(*Account); ok && account != nil {
			for _, name := range []string{"api_key", "access_token", "refresh_token", "token", "new_api_user_access_token"} {
				if secret := account.GetCredential(name); len(secret) >= 4 {
					errorMsg = strings.ReplaceAll(errorMsg, secret, "[REDACTED]")
				}
			}
		}
	}
	errorMsg = qoder.RedactSensitiveText(errorMsg)
	if len(errorMsg) > 4096 {
		errorMsg = errorMsg[:4096] + "…"
	}
	s.sendEvent(c, TestEvent{Type: "error", Error: errorMsg})
	return fmt.Errorf("%s", errorMsg)
}

func accountTestLogID(c *gin.Context) string {
	if id := c.GetString("account_test_log_id"); id != "" {
		return id
	}
	id := uuid.NewString()
	c.Set("account_test_log_id", id)
	return id
}

// 所有测试入口共用一次关联 ID；日志只保留定位元数据，不保存提示词或原始错误正文。
func bindAccountTestLogContext(c *gin.Context, accountID int64, model, mode string, account *Account) {
	accountTestLogID(c)
	c.Set("account_test_account_id", accountID)
	c.Set("account_test_model", strings.TrimSpace(model))
	c.Set("account_test_mode", mode)
	if c.GetString("account_test_source") == "" {
		c.Set("account_test_source", "admin")
	}
	if account != nil {
		c.Set("account_test_platform", account.Platform)
		c.Set("account_test_type", account.Type)
		c.Set("account_test_account", account)
	}
}

func accountTestLogAttrs(c *gin.Context) []any {
	return []any{"test_id", accountTestLogID(c), "account_id", c.GetInt64("account_test_account_id"), "platform", c.GetString("account_test_platform"), "type", c.GetString("account_test_type"), "model", c.GetString("account_test_model"), "mode", c.GetString("account_test_mode"), "source", c.GetString("account_test_source")}
}

// RunTestBackground executes an account test in-memory (no real HTTP client),
// capturing SSE output via httptest.NewRecorder, then parses the result.
func (s *AccountTestService) RunTestBackground(ctx context.Context, accountID int64, modelID string) (*ScheduledTestResult, error) {
	return s.RunTestBackgroundWithPrompt(ctx, accountID, modelID, "")
}

// RunTestBackgroundWithPrompt 在后台执行账号测试，并允许主动探测传入自定义提示词。
func (s *AccountTestService) RunTestBackgroundWithPrompt(ctx context.Context, accountID int64, modelID string, prompt string) (*ScheduledTestResult, error) {
	return s.RunTestBackgroundWithPromptAndUserAgent(ctx, accountID, modelID, prompt, "")
}

// RunTestBackgroundWithPromptAndUserAgent 在后台执行账号测试，并允许主动探测覆盖 User-Agent。
func (s *AccountTestService) RunTestBackgroundWithPromptAndUserAgent(ctx context.Context, accountID int64, modelID string, prompt string, userAgent string) (*ScheduledTestResult, error) {
	return s.RunTestBackgroundWithPromptAndUserAgentAndProtocol(ctx, accountID, modelID, prompt, userAgent, GroupAvailabilityProbeProtocolAuto)
}

// RunTestBackgroundWithPromptAndUserAgentAndProtocol 为渠道探测提供独立的协议选择入口。
// 自动模式完全保留历史测试行为，显式协议只测试对应原生端点。
func (s *AccountTestService) RunTestBackgroundWithPromptAndUserAgentAndProtocol(ctx context.Context, accountID int64, modelID string, prompt string, userAgent string, protocol string) (*ScheduledTestResult, error) {
	startedAt := time.Now()
	ctx = withAccountTestUserAgent(ctx, userAgent)

	w := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(w)
	ginCtx.Set("account_test_source", "background")
	ginCtx.Request = (&http.Request{}).WithContext(ctx)

	normalizedProtocol, testErr := normalizeGroupAvailabilityProbeProtocol(protocol)
	if testErr == nil {
		if normalizedProtocol == GroupAvailabilityProbeProtocolAuto {
			testErr = s.TestAccountConnection(ginCtx, accountID, modelID, prompt, AccountTestModeDefault)
		} else {
			testErr = s.testAccountConnectionForProbeProtocol(ginCtx, accountID, modelID, prompt, normalizedProtocol)
		}
	}

	finishedAt := time.Now()
	body := w.Body.String()
	responseText, errMsg := parseTestSSEOutput(body)

	status := "success"
	if testErr != nil || errMsg != "" {
		status = "failed"
		if errMsg == "" && testErr != nil {
			errMsg = testErr.Error()
		}
	}

	return &ScheduledTestResult{
		Status:       status,
		ResponseText: responseText,
		ErrorMessage: errMsg,
		LatencyMs:    finishedAt.Sub(startedAt).Milliseconds(),
		StartedAt:    startedAt,
		FinishedAt:   finishedAt,
	}, nil
}

// parseTestSSEOutput extracts response text and error message from captured SSE output.
func parseTestSSEOutput(body string) (responseText, errMsg string) {
	var texts []string
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		jsonStr := strings.TrimPrefix(line, "data: ")
		var event TestEvent
		if err := json.Unmarshal([]byte(jsonStr), &event); err != nil {
			continue
		}
		switch event.Type {
		case "content":
			if event.Text != "" {
				texts = append(texts, event.Text)
			}
		case "error":
			errMsg = event.Error
		}
	}
	responseText = strings.Join(texts, "")
	return
}
