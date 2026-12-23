package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/TokenFlux/TokenRouter/internal/pkg/apicompat"
	"github.com/TokenFlux/TokenRouter/internal/pkg/ctxkey"
	"github.com/TokenFlux/TokenRouter/internal/util/urlvalidator"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func (s *OpenAIGatewayService) validateUpstreamBaseURL(raw string) (string, error) {
	normalized, err := s.validateOutboundURL(raw)
	if err != nil {
		return "", fmt.Errorf("invalid base_url: %w", err)
	}
	return normalized, nil
}

// validateOutboundURL 按安全配置校验网关主动连接的 URL。
func (s *OpenAIGatewayService) validateOutboundURL(raw string) (string, error) {
	if s == nil || s.cfg == nil {
		return urlvalidator.ValidateURLFormat(raw, false)
	}
	if !s.cfg.Security.URLAllowlist.Enabled {
		return urlvalidator.ValidateURLFormat(raw, s.cfg.Security.URLAllowlist.AllowInsecureHTTP)
	}
	return urlvalidator.ValidateHTTPSURL(raw, urlvalidator.ValidationOptions{
		AllowedHosts:     s.cfg.Security.URLAllowlist.UpstreamHosts,
		RequireAllowlist: true,
		AllowPrivate:     s.cfg.Security.URLAllowlist.AllowPrivateHosts,
	})
}

// buildOpenAIResponsesURL 组装 OpenAI Responses 端点。
// - base 以 /v1 结尾：追加 /responses
// - base 以其他版本段结尾（如 /v4）：追加 /responses
// - base 已是 /responses：原样返回
// - 其他情况：追加 /v1/responses
func buildOpenAIResponsesURL(base string) string {
	return buildOpenAIEndpointURL(base, "/v1/responses")
}

// buildOpenAIResponsesURLForPlatform 组装平台对应的 Responses 端点。
// 官方 Ollama 使用 /v1/responses，即便托管的是 DeepSeek。其它 DeepSeek 地址沿用 /responses。
func buildOpenAIResponsesURLForPlatform(platform, base string) string {
	if platform == PlatformDeepseek && !isOllamaCloudOutboundBaseURL(base) {
		return buildOpenAIEndpointURL(base, "/responses")
	}
	return buildOpenAIResponsesURL(base)
}

// isOfficialOpenAIModelsBaseURL 只识别官方 OpenAI 主机，避免兼容中继误用官方字段语义。
func isOfficialOpenAIModelsBaseURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && strings.EqualFold(u.Hostname(), "api.openai.com")
}

// shouldPreserveOpenAIResponsesNoneReasoningEffort 判断请求是否仍需保留官方目录的 none 占位值。
func shouldPreserveOpenAIResponsesNoneReasoningEffort(account *Account) bool {
	if account == nil {
		return false
	}
	if account.IsOpenAIPassthroughEnabled() {
		return true
	}
	if account.IsOpenAIOAuthLike() {
		return true
	}
	if !account.IsOpenAIApiKey() {
		return false
	}
	baseURL := strings.TrimSpace(account.GetCredential("base_url"))
	return baseURL == "" || isOfficialOpenAIModelsBaseURL(baseURL)
}

// shouldPreserveOpenAIResponsesNoneReasoningEffortForModel 保留新型号明确支持的关闭推理语义。
// Sol/Luna 的 none 不是目录占位；删除后会变成默认 medium，并影响工具和采样能力。
func shouldPreserveOpenAIResponsesNoneReasoningEffortForModel(account *Account, model string) bool {
	if shouldPreserveOpenAIResponsesNoneReasoningEffort(account) {
		return true
	}
	// 6.1 Sol 的 none 是非法参数，保留到模型校验才能明确拒绝，不能先删成默认档位。
	// 6.2 与 6.1 Sol 同样不支持 none，保留到模型校验阶段明确拒绝。
	if isOpenAIGPT61SolModel(model) || openAIAstraOrSolModelID(model) != "" ||
		(account != nil && (isOpenAIGPT61SolModel(resolveOpenAIForwardModel(account, model, "")) || openAIAstraOrSolModelID(resolveOpenAIForwardModel(account, model, "")) != "")) {
		return true
	}
	return account != nil && account.IsOpenAIApiKey() &&
		(isOpenAIGPT6SolModel(model) || isOpenAIGPT6LunaModel(model) || isOpenAIGPT61TerraModel(model))
}

// filterOpenAIResponsesNoneReasoningEffortForAccount 删除兼容上游不应接收的目录占位值。
// 官方请求及新型号明确支持的 none 保持原生语义。
func filterOpenAIResponsesNoneReasoningEffortForAccount(account *Account, body []byte) ([]byte, error) {
	if len(body) == 0 || shouldPreserveOpenAIResponsesNoneReasoningEffortForModel(account, gjson.GetBytes(body, "model").String()) {
		return body, nil
	}
	mayEscape := JSONMayEscapePlainASCII(body)
	seenReasoning := !bytes.Contains(body, []byte(`"reasoning"`)) && !mayEscape
	seenNestedEffort := seenReasoning
	seenReasoningEffort := !bytes.Contains(body, []byte(`"reasoning_effort"`)) && !mayEscape
	if seenReasoning && seenReasoningEffort {
		return body, nil
	}

	root := parseRawJSONView(body)
	if !root.IsObject() {
		return body, nil
	}
	var reasoning, effortVal, reasoningEffort gjson.Result
	root.ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "reasoning":
			if !seenReasoning {
				reasoning = value
				seenReasoning = true
			}
			if !seenNestedEffort {
				if v := value.Get("effort"); v.Exists() {
					effortVal = v
					seenNestedEffort = true
				}
			}
		case "reasoning_effort":
			if !seenReasoningEffort {
				reasoningEffort = value
				seenReasoningEffort = true
			}
		}
		return !seenReasoning || !seenNestedEffort || !seenReasoningEffort
	})

	dropNestedNone := effortVal.Type == gjson.String && strings.EqualFold(strings.TrimSpace(effortVal.String()), "none")
	dropTopNone := reasoningEffort.Type == gjson.String && strings.EqualFold(strings.TrimSpace(reasoningEffort.String()), "none")
	dropEmptyReasoning := reasoning.IsObject() && !gjsonObjectHasMembers(reasoning)
	if !dropNestedNone && !dropTopNone && !dropEmptyReasoning {
		return body, nil
	}

	out := body
	if dropNestedNone {
		next, err := sjson.DeleteBytes(out, "reasoning.effort")
		if err != nil {
			return body, fmt.Errorf("strip reasoning.effort none placeholder: %w", err)
		}
		out = next
	}
	if dropTopNone {
		next, err := sjson.DeleteBytes(out, "reasoning_effort")
		if err != nil {
			return body, fmt.Errorf("strip reasoning_effort none placeholder: %w", err)
		}
		out = next
	}
	if r := parseRawJSONView(out).Get("reasoning"); r.IsObject() && !gjsonObjectHasMembers(r) {
		next, err := sjson.DeleteBytes(out, "reasoning")
		if err != nil {
			return body, fmt.Errorf("strip empty reasoning object: %w", err)
		}
		out = next
	}
	return out, nil
}

// 只观察第一个成员，避免为判断是否为空构造完整映射。
func gjsonObjectHasMembers(value gjson.Result) bool {
	if !value.IsObject() {
		return false
	}
	has := false
	value.ForEach(func(_, _ gjson.Result) bool {
		has = true
		return false
	})
	return has
}

// deleteOpenAIResponsesNoneReasoningEffortFromObject 删除 WS bridge 中的 none 占位字段。
func deleteOpenAIResponsesNoneReasoningEffortFromObject(account *Account, body map[string]any) {
	if body == nil || shouldPreserveOpenAIResponsesNoneReasoningEffortForModel(account, firstNonEmptyString(body["model"])) {
		return
	}
	if effort, ok := body["reasoning_effort"].(string); ok && strings.EqualFold(strings.TrimSpace(effort), "none") {
		delete(body, "reasoning_effort")
	}
	reasoning, ok := body["reasoning"].(map[string]any)
	if !ok {
		return
	}
	if effort, ok := reasoning["effort"].(string); ok && strings.EqualFold(strings.TrimSpace(effort), "none") {
		delete(reasoning, "effort")
	}
	if len(reasoning) == 0 {
		delete(body, "reasoning")
	}
}

// normalizeDeepSeekResponsesRequestBody 适配无状态 CN Responses 端点：
// 强制 store=false 并清除 previous_response_id（DeepSeek / Kimi 官方
// Responses 均不支持服务端状态存储，携带这些字段会被拒绝）。
// 非原生 Responses 协议账号原样返回。
func normalizeDeepSeekResponsesRequestBody(account *Account, body []byte) []byte {
	if account == nil {
		return body
	}
	applyStateless := account.UsesNativeCNResponses()
	applyImages := shouldAliasDeepSeekResponsesInputImages(account)
	if !applyStateless && !applyImages {
		return body
	}

	normalized := body
	if applyStateless {
		patched, err := sjson.SetBytes(normalized, "store", false)
		if err != nil {
			return body
		}
		normalized = patched
		if stripped, err := sjson.DeleteBytes(normalized, "previous_response_id"); err == nil {
			normalized = stripped
		}
	}

	var requestBody map[string]any
	if err := decodeOpenAIJSONUseNumber(normalized, &requestBody); err != nil {
		return normalized
	}
	input, exists := requestBody["input"]
	if !exists {
		return normalized
	}

	changed := false
	if liftedInput, lifted := apicompat.LiftResponsesToolOutputMedia(input); lifted {
		requestBody["input"] = liftedInput
		input = liftedInput
		changed = true
	}
	if applyImages {
		if aliased, aliasedChanged := aliasDeepSeekResponsesInputImages(input); aliasedChanged {
			requestBody["input"] = aliased
			changed = true
		}
	}
	if !changed {
		return normalized
	}
	rebuilt, err := marshalOpenAIUpstreamJSON(requestBody)
	if err != nil {
		return normalized
	}
	return rebuilt
}

func shouldAliasDeepSeekResponsesInputImages(account *Account) bool {
	return targetsDeepSeekAPIHost(account)
}

// aliasDeepSeekResponsesInputImages 把图片 part 改写成 DeepSeek 官方形状：
// type=input_image，同时只保留字符串字段 image_url。仅有 file_id、没有可用
// URL 的 part 原样保留。
func aliasDeepSeekResponsesInputImages(input any) (any, bool) {
	items, ok := asDeepSeekResponsesSlice(input)
	if !ok {
		return input, false
	}
	changed := false
	for i, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if aliasDeepSeekResponsesInputItem(item) {
			items[i] = item
			changed = true
		}
	}
	if !changed {
		return input, false
	}
	return items, true
}

func aliasDeepSeekResponsesInputItem(item map[string]any) bool {
	changed := aliasDeepSeekResponsesImagePart(item)
	if content, exists := item["content"]; exists {
		if rewritten, did := aliasDeepSeekResponsesContent(content); did {
			item["content"] = rewritten
			changed = true
		}
	}
	if output, exists := item["output"]; exists {
		if rewritten, did := aliasDeepSeekResponsesContent(output); did {
			item["output"] = rewritten
			changed = true
		}
	}
	return changed
}

func aliasDeepSeekResponsesContent(content any) (any, bool) {
	parts, ok := asDeepSeekResponsesSlice(content)
	if !ok {
		return content, false
	}
	changed := false
	for i, raw := range parts {
		part, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if aliasDeepSeekResponsesImagePart(part) {
			parts[i] = part
			changed = true
		}
	}
	if !changed {
		return content, false
	}
	return parts, true
}

func aliasDeepSeekResponsesImagePart(part map[string]any) bool {
	partType := strings.TrimSpace(deepSeekResponsesStringValue(part["type"]))
	switch partType {
	case "input_image", "image_url", "image":
	default:
		return false
	}
	imageURL := extractDeepSeekResponsesImageURL(part)
	if imageURL == "" {
		return false
	}
	changed := false
	if partType != "input_image" {
		part["type"] = "input_image"
		changed = true
	}
	if current, ok := part["image_url"].(string); !ok || strings.TrimSpace(current) != imageURL {
		part["image_url"] = imageURL
		changed = true
	}
	if _, exists := part["url"]; exists {
		delete(part, "url")
		changed = true
	}
	return changed
}

func extractDeepSeekResponsesImageURL(part map[string]any) string {
	if imageURL := deepSeekResponsesURLValue(part["image_url"]); imageURL != "" {
		return imageURL
	}
	if imageURL := deepSeekResponsesURLValue(part["url"]); imageURL != "" {
		return imageURL
	}
	if imageURL := deepSeekResponsesURLValue(part["image"]); imageURL != "" {
		return imageURL
	}
	source, ok := part["source"].(map[string]any)
	if !ok {
		return ""
	}
	if imageURL := deepSeekResponsesURLValue(source["url"]); imageURL != "" {
		return imageURL
	}
	data := strings.TrimSpace(deepSeekResponsesStringValue(source["data"]))
	if data == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(data), "data:") {
		return data
	}
	mediaType := strings.TrimSpace(deepSeekResponsesStringValue(source["media_type"]))
	if mediaType == "" {
		mediaType = "image/png"
	}
	return "data:" + mediaType + ";base64," + data
}

func deepSeekResponsesURLValue(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case map[string]any:
		if imageURL := strings.TrimSpace(deepSeekResponsesStringValue(typed["url"])); imageURL != "" {
			return imageURL
		}
		return strings.TrimSpace(deepSeekResponsesStringValue(typed["image_url"]))
	default:
		return ""
	}
}

// deepSeekResponsesStringValue 仅接受字符串，避免将其他 JSON 类型误转为图片地址。
func deepSeekResponsesStringValue(value any) string { text, _ := value.(string); return text }

func asDeepSeekResponsesSlice(value any) ([]any, bool) {
	switch items := value.(type) {
	case []any:
		return items, true
	case []map[string]any:
		out := make([]any, len(items))
		for i := range items {
			out[i] = items[i]
		}
		return out, true
	default:
		return nil, false
	}
}

func trimOpenAIEncryptedReasoningItems(reqBody map[string]any) bool {
	if len(reqBody) == 0 {
		return false
	}

	inputValue, has := reqBody["input"]
	if !has {
		return false
	}

	switch input := inputValue.(type) {
	case []any:
		filtered := input[:0]
		changed := false
		for _, item := range input {
			nextItem, itemChanged, keep := sanitizeEncryptedReasoningInputItem(item)
			if itemChanged {
				changed = true
			}
			if !keep {
				continue
			}
			filtered = append(filtered, nextItem)
		}
		if !changed {
			return false
		}
		if len(filtered) == 0 {
			delete(reqBody, "input")
			return true
		}
		reqBody["input"] = filtered
		return true
	case []map[string]any:
		filtered := input[:0]
		changed := false
		for _, item := range input {
			nextItem, itemChanged, keep := sanitizeEncryptedReasoningInputItem(item)
			if itemChanged {
				changed = true
			}
			if !keep {
				continue
			}
			nextMap, ok := nextItem.(map[string]any)
			if !ok {
				filtered = append(filtered, item)
				continue
			}
			filtered = append(filtered, nextMap)
		}
		if !changed {
			return false
		}
		if len(filtered) == 0 {
			delete(reqBody, "input")
			return true
		}
		reqBody["input"] = filtered
		return true
	case map[string]any:
		nextItem, changed, keep := sanitizeEncryptedReasoningInputItem(input)
		if !changed {
			return false
		}
		if !keep {
			delete(reqBody, "input")
			return true
		}
		nextMap, ok := nextItem.(map[string]any)
		if !ok {
			return false
		}
		reqBody["input"] = nextMap
		return true
	default:
		return false
	}
}

func sanitizeEncryptedReasoningInputItem(item any) (next any, changed bool, keep bool) {
	inputItem, ok := item.(map[string]any)
	if !ok {
		return item, false, true
	}

	itemType, _ := inputItem["type"].(string)
	switch strings.TrimSpace(itemType) {
	case "compaction", "compaction_summary":
		if _, encrypted := inputItem["encrypted_content"]; encrypted {
			return nil, true, false
		}
		return item, false, true
	case "reasoning":
	default:
		return item, false, true
	}

	if _, has := inputItem["encrypted_content"]; has {
		delete(inputItem, "encrypted_content")
		changed = true
	}

	// xAI 422: "content": null 导致 untagged enum 反序列化失败
	if v, has := inputItem["content"]; has && v == nil {
		delete(inputItem, "content")
		changed = true
	}

	if !changed {
		return item, false, true
	}
	if len(inputItem) == 1 {
		return nil, true, false
	}
	return inputItem, true, true
}

// SanitizeOpenAICrossModeFailoverReasoning 从 canonical 请求体派生跨模式重试请求，
// 完整删除带 provider 私有 encrypted_content 的 reasoning 项及其关联的 id/summary。
// 使用 UseNumber 保留请求中大整数的精确 JSON 表示，且不会修改传入的字节切片。
func SanitizeOpenAICrossModeFailoverReasoning(body []byte) (sanitized []byte, changed bool, err error) {
	if len(body) == 0 {
		return body, false, nil
	}
	if !parseRawJSONView(body).Get("input").Exists() {
		return body, false, nil
	}

	var decoded map[string]any
	if err := decodeOpenAIJSONUseNumber(body, &decoded); err != nil {
		return body, false, fmt.Errorf("decode cross-mode failover body: %w", err)
	}
	if !dropOpenAIEncryptedReasoningInputItems(decoded) {
		return body, false, nil
	}
	out, marshalErr := marshalOpenAIUpstreamJSON(decoded)
	if marshalErr != nil {
		return body, false, fmt.Errorf("serialize cross-mode failover body: %w", marshalErr)
	}
	return out, true, nil
}

// dropOpenAIEncryptedReasoningInputItems 删除带 encrypted_content 的 reasoning 项，
// 并返回请求体是否发生变化。没有加密字段的普通 reasoning 必须原样保留。
func dropOpenAIEncryptedReasoningInputItems(reqBody map[string]any) bool {
	if len(reqBody) == 0 {
		return false
	}
	inputValue, has := reqBody["input"]
	if !has {
		return false
	}

	switch input := inputValue.(type) {
	case []any:
		filtered := input[:0]
		changed := false
		for _, item := range input {
			if isOpenAIEncryptedReasoningInputItem(item) {
				changed = true
				continue
			}
			filtered = append(filtered, item)
		}
		if !changed {
			return false
		}
		if len(filtered) == 0 {
			delete(reqBody, "input")
			return true
		}
		reqBody["input"] = filtered
		return true
	case []map[string]any:
		filtered := input[:0]
		changed := false
		for _, item := range input {
			if isOpenAIEncryptedReasoningInputItem(item) {
				changed = true
				continue
			}
			filtered = append(filtered, item)
		}
		if !changed {
			return false
		}
		if len(filtered) == 0 {
			delete(reqBody, "input")
			return true
		}
		reqBody["input"] = filtered
		return true
	case map[string]any:
		if isOpenAIEncryptedReasoningInputItem(input) {
			delete(reqBody, "input")
			return true
		}
		return false
	default:
		return false
	}
}

func isOpenAIEncryptedReasoningInputItem(item any) bool {
	inputItem, ok := item.(map[string]any)
	if !ok {
		return false
	}
	itemType, _ := inputItem["type"].(string)
	if strings.TrimSpace(itemType) != "reasoning" {
		return false
	}
	_, has := inputItem["encrypted_content"]
	return has
}

// IsOpenAIResponsesCompactPath 判断请求是否指向旧版 /responses/compact 端点或其可转发子路径。
func IsOpenAIResponsesCompactPath(c *gin.Context) bool {
	return isOpenAIResponsesCompactPath(c)
}

func IsOpenAIResponsesCompactPathForTest(c *gin.Context) bool {
	return IsOpenAIResponsesCompactPath(c)
}

func OpenAICompactSessionSeedKeyForTest() string {
	return openAICompactSessionSeedKey
}

func NormalizeOpenAICompactRequestBodyForTest(body []byte) ([]byte, bool, error) {
	return normalizeOpenAICompactRequestBody(body)
}

func isOpenAIResponsesCompactPath(c *gin.Context) bool {
	suffix := strings.TrimSpace(openAIResponsesRequestPathSuffix(c))
	return suffix == "/compact" || strings.HasPrefix(suffix, "/compact/")
}

func normalizeOpenAICompactRequestBody(body []byte) ([]byte, bool, error) {
	if len(body) == 0 {
		return body, false, nil
	}
	normalized := []byte(`{}`)
	// Keep the current Codex /compact schema while still dropping request-scoped
	// fields such as prompt_cache_key, store, and stream.
	for _, field := range []string{
		"model",
		"input",
		"instructions",
		"tools",
		"parallel_tool_calls",
		"reasoning",
		"service_tier",
		"text",
		"previous_response_id",
	} {
		value := gjson.GetBytes(body, field)
		if !value.Exists() {
			continue
		}
		next, err := sjson.SetRawBytes(normalized, field, []byte(value.Raw))
		if err != nil {
			return body, false, fmt.Errorf("normalize compact body %s: %w", field, err)
		}
		normalized = next
	}
	if next, removed, err := normalizeOpenAIParallelToolCallsWithoutTools(normalized, false); err != nil {
		return body, false, err
	} else if removed {
		normalized = next
	}

	if bytes.Equal(bytes.TrimSpace(body), bytes.TrimSpace(normalized)) {
		return body, false, nil
	}
	return normalized, true, nil
}

func isOpenAIPlaceholderToolType(name string) bool {
	name = strings.TrimSpace(name)
	return name == "" || strings.EqualFold(name, "none") || strings.EqualFold(name, "null")
}

// 仅清理顶层工具声明里的显式空占位，保留 tool_choice 的 none 及省略类型的旧版声明。
func dropOpenAIPlaceholderTools(body []byte) ([]byte, bool, error) {
	if !bytes.Contains(body, []byte(`"tools"`)) && !JSONMayEscapePlainASCII(body) {
		return body, false, nil
	}
	tools := parseRawJSONView(body).Get("tools")
	if !tools.IsArray() {
		return body, false, nil
	}
	isPlaceholder := func(tool gjson.Result) bool {
		if tool.Type == gjson.Null {
			return true
		}
		kind := tool.Get("type")
		return (kind.Type == gjson.Null && kind.Exists()) ||
			(kind.Type == gjson.String && isOpenAIPlaceholderToolType(kind.Str))
	}
	// 正常载荷无需分配新数组或再次编码。
	found := false
	tools.ForEach(func(_, tool gjson.Result) bool {
		found = isPlaceholder(tool)
		return !found
	})
	if !found {
		return body, false, nil
	}
	kept := make([]byte, 0, len(tools.Raw))
	kept = append(kept, '[')
	tools.ForEach(func(_, tool gjson.Result) bool {
		if !isPlaceholder(tool) {
			if len(kept) > 1 {
				kept = append(kept, ',')
			}
			kept = append(kept, tool.Raw...)
		}
		return true
	})
	out, err := sjson.SetRawBytes(body, "tools", append(kept, ']'))
	if err != nil {
		return body, false, fmt.Errorf("remove placeholder Responses tools: %w", err)
	}
	return out, true, nil
}

func normalizeOpenAIParallelToolCallsWithoutTools(body []byte, responsesLite bool) ([]byte, bool, error) {
	if responsesLite {
		return body, false, nil
	}
	parallel := gjson.GetBytes(body, "parallel_tool_calls")
	if !parallel.Exists() {
		return body, false, nil
	}
	if openAIRequestBodyHasTools(body) {
		return body, false, nil
	}
	normalized, err := sjson.DeleteBytes(body, "parallel_tool_calls")
	if err != nil {
		return body, false, fmt.Errorf("normalize parallel_tool_calls without tools: %w", err)
	}
	return normalized, true, nil
}

// openAIRequestBodyHasTools 同时识别顶层 tools 和 input[].additional_tools。
// additional_tools 类型字符串只有在字面出现、或被能拼出可见 ASCII 的 \u 转义
// 拼出时才可能匹配，其余请求体跳过对 input 的结构扫描。
func openAIRequestBodyHasTools(body []byte) bool {
	root := parseRawJSONView(body)
	if gjsonArrayHasElements(root.Get("tools")) {
		return true
	}
	if !bytes.Contains(body, []byte("additional_tools")) && !JSONMayEscapePlainASCII(body) {
		return false
	}
	found := false
	isAdditionalToolsWithTools := func(item gjson.Result) bool {
		return strings.TrimSpace(item.Get("type").String()) == "additional_tools" && gjsonArrayHasElements(item.Get("tools"))
	}
	input := root.Get("input")
	if !input.IsArray() {
		// gjson 把非数组的值当作只含它自身的数组。
		return input.Type != gjson.Null && isAdditionalToolsWithTools(input)
	}
	input.ForEach(func(_, item gjson.Result) bool {
		found = isAdditionalToolsWithTools(item)
		return !found
	})
	return found
}

// gjsonArrayHasElements 不分配结果切片地判断数组是否非空。
func gjsonArrayHasElements(value gjson.Result) bool {
	if !value.IsArray() {
		return false
	}
	nonEmpty := false
	value.ForEach(func(_, _ gjson.Result) bool {
		nonEmpty = true
		return false
	})
	return nonEmpty
}

// normalizeOpenAIResponsesReasoningContentReplay 在历史记录发送到真实 OpenAI Responses
// 端点前移除不可移植的 reasoning.content 数组。兼容供应商可能返回可见推理块，
// 而 OpenAI 在回放该项时只接受空数组。
//
// 保留 reasoning 项及其可移植字段（summary、encrypted_content、id 和不透明扩展字段）。
// 调用方仅对 OpenAI 目标启用此归一化，兼容供应商仍可消费自身的 content。
func normalizeOpenAIResponsesReasoningContentReplay(body []byte) ([]byte, bool, error) {
	return normalizeOpenAIResponsesReasoningContentReplayWithInput(body, parseRawJSONView(body).Get("input"))
}

// 直接复用本轮请求视图中的 input。正文含可见 ASCII 转义时仍按结构检查，避免漏掉转义的类型名。
func normalizeOpenAIResponsesReasoningContentReplayWithInput(body []byte, input gjson.Result) ([]byte, bool, error) {
	if !input.IsArray() || (!strings.Contains(input.Raw, "reasoning") && !JSONMayEscapePlainASCII(body)) {
		return body, false, nil
	}

	needsNormalization := false
	input.ForEach(func(_, item gjson.Result) bool {
		if strings.TrimSpace(item.Get("type").String()) != "reasoning" {
			return true
		}
		content := item.Get("content")
		if content.IsArray() && gjsonArrayHasElements(content) {
			needsNormalization = true
			return false
		}
		return true
	})
	if !needsNormalization {
		return body, false, nil
	}

	var reqBody map[string]any
	if err := decodeOpenAIJSONUseNumber(body, &reqBody); err != nil {
		return body, false, fmt.Errorf("normalize OpenAI reasoning content replay: %w", err)
	}
	items, ok := reqBody["input"].([]any)
	if !ok {
		return body, false, nil
	}
	changed := false
	for _, rawItem := range items {
		item, ok := rawItem.(map[string]any)
		if !ok || strings.TrimSpace(firstNonEmptyString(item["type"])) != "reasoning" {
			continue
		}
		content, ok := item["content"].([]any)
		if !ok || len(content) == 0 {
			continue
		}
		delete(item, "content")
		changed = true
	}
	if !changed {
		return body, false, nil
	}
	normalized, err := marshalOpenAIUpstreamJSON(reqBody)
	if err != nil {
		return body, false, fmt.Errorf("serialize normalized OpenAI reasoning content replay: %w", err)
	}
	return normalized, true, nil
}

func normalizeOpenAIAPIKeyStoreFalseReasoningReplay(body []byte, knownStoreFalse bool) ([]byte, bool, error) {
	if !knownStoreFalse && gjson.GetBytes(body, "store").Type != gjson.False {
		return body, false, nil
	}
	root := parseRawJSONView(body)
	input := root.Get("input")
	if !input.IsArray() {
		return body, false, nil
	}
	if !root.IsObject() || !gjson.ValidBytes(body) || !utf8.Valid(body) || hasDuplicateJSONObjectKeys(root) {
		return normalizeOpenAIAPIKeyStoreFalseReasoningReplayDecoded(body, knownStoreFalse)
	}

	// 只解码需要修改的推理元数据；图片、工具结果和未知扩展保留原始 JSON 片段。
	items := make([]string, 0)
	changed := false
	fallback := false
	var itemErr error
	input.ForEach(func(_, item gjson.Result) bool {
		if !item.IsObject() {
			items = append(items, item.Raw)
			return true
		}
		if hasDuplicateJSONObjectKeys(item) {
			fallback = true
			return false
		}
		typ := strings.TrimSpace(item.Get("type").String())
		id := strings.TrimSpace(item.Get("id").String())
		encrypted := item.Get("encrypted_content")
		if (typ == "reasoning" && (encrypted.Type != gjson.String || strings.TrimSpace(encrypted.Str) == "")) ||
			(typ == "item_reference" && strings.HasPrefix(id, "rs_")) {
			changed = true
			return true
		}
		stripID := typ == "reasoning" && strings.HasPrefix(id, "rs_")
		addSummary := typ == "reasoning" && item.Get("summary").Type == gjson.Null
		stripCallID := shouldStripOpenAIResponsesNonPairCallID(typ) && item.Get("call_id").Exists()
		if !stripID && !addSummary && !stripCallID {
			items = append(items, item.Raw)
			return true
		}
		var decoded map[string]any
		if err := decodeOpenAIJSONUseNumber([]byte(item.Raw), &decoded); err != nil {
			itemErr = err
			return false
		}
		if stripID {
			delete(decoded, "id")
		}
		if addSummary {
			decoded["summary"] = []any{}
		}
		if stripCallID {
			delete(decoded, "call_id")
		}
		encoded, err := marshalOpenAIUpstreamJSON(decoded)
		if err != nil {
			itemErr = err
			return false
		}
		items = append(items, string(encoded))
		changed = true
		return true
	})
	if fallback {
		return normalizeOpenAIAPIKeyStoreFalseReasoningReplayDecoded(body, knownStoreFalse)
	}
	if itemErr != nil {
		return body, false, fmt.Errorf("normalize API-key store=false reasoning replay: %w", itemErr)
	}
	if !changed {
		return body, false, nil
	}
	return replaceOpenAIRawInput(body, input, items), true, nil
}

// normalizeOpenAIAPIKeyStoreFalseReasoningReplayDecoded 保留重复键和异常输入的既有解码语义。
func normalizeOpenAIAPIKeyStoreFalseReasoningReplayDecoded(body []byte, knownStoreFalse bool) ([]byte, bool, error) {
	if !knownStoreFalse && gjson.GetBytes(body, "store").Type != gjson.False {
		return body, false, nil
	}
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return body, false, nil
	}

	var reqBody map[string]any
	if err := decodeOpenAIJSONUseNumber(body, &reqBody); err != nil {
		return body, false, fmt.Errorf("normalize API-key store=false reasoning replay: %w", err)
	}
	items, ok := reqBody["input"].([]any)
	if !ok {
		return body, false, nil
	}
	filtered := make([]any, 0, len(items))
	changed := false
	for _, rawItem := range items {
		item, ok := rawItem.(map[string]any)
		if !ok {
			filtered = append(filtered, rawItem)
			continue
		}
		typ := strings.TrimSpace(firstNonEmptyString(item["type"]))
		id := strings.TrimSpace(firstNonEmptyString(item["id"]))
		switch typ {
		case "reasoning":
			encryptedContent, hasEncryptedContent := item["encrypted_content"].(string)
			if !hasEncryptedContent || strings.TrimSpace(encryptedContent) == "" {
				changed = true
				continue
			}
			if strings.HasPrefix(id, "rs_") {
				delete(item, "id")
				changed = true
			}
			if summary, ok := item["summary"]; !ok || summary == nil {
				item["summary"] = []any{}
				changed = true
			}
		case "item_reference":
			if strings.HasPrefix(id, "rs_") {
				changed = true
				continue
			}
		}
		if shouldStripOpenAIResponsesNonPairCallID(typ) {
			if _, hasCallID := item["call_id"]; hasCallID {
				delete(item, "call_id")
				changed = true
			}
		}
		filtered = append(filtered, item)
	}
	if !changed {
		return body, false, nil
	}
	reqBody["input"] = filtered
	normalized, err := marshalOpenAIUpstreamJSON(reqBody)
	if err != nil {
		return body, false, fmt.Errorf("serialize API-key store=false reasoning replay: %w", err)
	}
	return normalized, true, nil
}

func normalizeOpenAICodexCompactReasoningEffortForAccount(c *gin.Context, account *Account, body []byte) ([]byte, bool, error) {
	if account == nil || !account.IsOpenAIOAuthLike() || !isOpenAIResponsesCompactPath(c) {
		return body, false, nil
	}

	requestedModel := strings.TrimSpace(gjson.GetBytes(body, "model").String())
	effectiveModel := account.GetMappedModel(requestedModel)
	return normalizeOpenAICodexCompactReasoningEffort(body, effectiveModel)
}

// normalizeOpenAICodexCompactReasoningEffort 将 GPT-5.6 compact 暂不接受的
// max 档位降级为 xhigh，并保留 reasoning 下的其他字段。
func normalizeOpenAICodexCompactReasoningEffort(body []byte, effectiveModel string) ([]byte, bool, error) {
	if !isOpenAIGPT56Model(effectiveModel) ||
		!strings.EqualFold(strings.TrimSpace(gjson.GetBytes(body, "reasoning.effort").String()), "max") {
		return body, false, nil
	}

	// Codex Ultra 在客户端编排层会下发 max；ChatGPT compact 端点目前只接受到
	// xhigh。这里只降级 OpenAI OAuth 的 GPT-5.6 compact 子请求，普通 Responses、
	// API Key 请求和其他平台的 OAuth 请求保留 max。
	normalized, err := sjson.SetBytes(body, "reasoning.effort", "xhigh")
	if err != nil {
		return body, false, fmt.Errorf("normalize codex compact reasoning effort: %w", err)
	}
	return normalized, true, nil
}

func resolveOpenAICompactSessionID(c *gin.Context) string {
	if c != nil {
		if sessionID := strings.TrimSpace(c.GetHeader("session_id")); sessionID != "" {
			return sessionID
		}
		if conversationID := strings.TrimSpace(c.GetHeader("conversation_id")); conversationID != "" {
			return conversationID
		}
		if seed, ok := c.Get(openAICompactSessionSeedKey); ok {
			if seedStr, ok := seed.(string); ok && strings.TrimSpace(seedStr) != "" {
				return strings.TrimSpace(seedStr)
			}
		}
	}
	return uuid.NewString()
}

// openAIResponsesRequestPathSuffix 返回可拼接到上游 /responses URL 后面的子路径。
// 不可转发的子路径返回空串（退化为裸 /responses）；真正的拒绝由入口守卫
// IsForwardableOpenAIResponsesRequestPath 负责。这样即便将来新增路由漏挂守卫，
// 拼进上游 URL 的也只会是合规片段。
func openAIResponsesRequestPathSuffix(c *gin.Context) string {
	suffix, ok := sanitizedUpstreamPathSuffix(rawOpenAIResponsesRequestPathSuffix(c))
	if !ok {
		return ""
	}
	return suffix
}

// IsForwardableOpenAIResponsesRequestPath 判断入站请求携带的 /responses 子路径
// 是否可以安全转发。路由层用它在鉴权后、调度前直接拒绝畸形子路径。
func IsForwardableOpenAIResponsesRequestPath(c *gin.Context) bool {
	_, ok := sanitizedUpstreamPathSuffix(rawOpenAIResponsesRequestPathSuffix(c))
	return ok
}

// IsOpenAIResponsesInputTokensRequestPath 判断请求是否指向原生 Responses 输入 token 预检端点。
func IsOpenAIResponsesInputTokensRequestPath(c *gin.Context) bool {
	return openAIResponsesRequestPathSuffix(c) == "/input_tokens"
}

// rawOpenAIResponsesRequestPathSuffix 仅做提取，不做任何安全判断。
func rawOpenAIResponsesRequestPathSuffix(c *gin.Context) string {
	if c == nil || c.Request == nil || c.Request.URL == nil {
		return ""
	}
	normalizedPath := strings.TrimRight(strings.TrimSpace(c.Request.URL.Path), "/")
	if normalizedPath == "" {
		return ""
	}
	idx := strings.LastIndex(normalizedPath, "/responses")
	if idx < 0 {
		return ""
	}
	suffix := normalizedPath[idx+len("/responses"):]
	if suffix == "" || suffix == "/" {
		return ""
	}
	if !strings.HasPrefix(suffix, "/") {
		return ""
	}
	return suffix
}

func appendOpenAIResponsesRequestPathSuffix(baseURL, suffix string) string {
	trimmedBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	// 兜底：调用方漏了校验时，这里也不会把不合规的片段拼进上游 URL。
	trimmedSuffix, ok := sanitizedUpstreamPathSuffix(suffix)
	if !ok || trimmedBase == "" || trimmedSuffix == "" {
		return trimmedBase
	}
	return trimmedBase + trimmedSuffix
}

func (s *OpenAIGatewayService) replaceModelInResponseBody(body []byte, fromModel, toModel string) []byte {
	// 即使上游返回规范化别名，映射请求也必须恢复公开模型名。
	if fromModel == "" || toModel == "" || fromModel == toModel || !gjson.ValidBytes(body) {
		return body
	}
	if m := gjson.GetBytes(body, "model"); m.Type == gjson.String {
		newBody, err := sjson.SetBytes(body, "model", toModel)
		if err != nil {
			return body
		}
		return newBody
	}
	return body
}

// getOpenAIReasoningEffortFromReqBody 只提取请求中显式给出的档位。
// 显式值代表客户端真实请求，记录时不应再按模型名称推测上游能力；模型后缀
// 推导由 deriveOpenAIReasoningEffortFromModel 单独处理并继续保留能力门槛。
func getOpenAIReasoningEffortFromReqBody(reqBody map[string]any) (value string, present bool) {
	if reqBody == nil {
		return "", false
	}

	if latest := latestResponsesInputEffortFromMap(reqBody); latest != "" {
		return normalizeOpenAIReasoningEffort(latest), true
	}

	// Primary: reasoning.effort
	if reasoning, ok := reqBody["reasoning"].(map[string]any); ok {
		if effort, ok := reasoning["effort"].(string); ok {
			return normalizeOpenAIReasoningEffort(effort), true
		}
	}

	// Fallback: some clients may use a flat field.
	if effort, ok := reqBody["reasoning_effort"].(string); ok {
		return normalizeOpenAIReasoningEffort(effort), true
	}

	return "", false
}

func deriveOpenAIReasoningEffortFromModel(model string) string {
	if strings.TrimSpace(model) == "" {
		return ""
	}

	modelID := strings.TrimSpace(model)
	if strings.Contains(modelID, "/") {
		parts := strings.Split(modelID, "/")
		modelID = parts[len(parts)-1]
	}

	parts := strings.FieldsFunc(strings.ToLower(modelID), func(r rune) bool {
		switch r {
		case '-', '_', ' ':
			return true
		default:
			return false
		}
	})
	if len(parts) == 0 {
		return ""
	}

	// 国产模型的 max 是显式请求档位，不把同名模型后缀推导成 usage 档位。
	if parts[len(parts)-1] == "max" && !isOpenAIModelAtLeastVersion(modelID, 5, 6) {
		return ""
	}
	return normalizeOpenAIReasoningEffortForModel(parts[len(parts)-1], modelID)
}

// deriveOpenAIReasoningEffortFromModelCandidates 依次对每个候选模型做后缀推导，
// 返回第一个非空结果。
func deriveOpenAIReasoningEffortFromModelCandidates(models []string) string {
	for _, model := range models {
		if value := deriveOpenAIReasoningEffortFromModel(model); value != "" {
			return value
		}
	}
	return ""
}

// 每次正文改写后重建视图。只有当前同步转发可读取引用原包的 input 和输出上限字段。
type openAIRequestView struct {
	body                    []byte
	Model                   string
	Stream                  bool
	PromptCacheKey          string
	PreviousResponseID      string
	HasPreviousResponseID   bool
	ServiceTier             string
	HasServiceTier          bool
	ReasoningEffort         string
	ReasoningEffortTop      string
	MetadataUserID          string
	ResponseCreate          bool
	InstructionsEmpty       bool
	HasTextVerbosity        bool
	TextFormatType          string
	ResponseFormatType      string
	MaxOutputTokens         gjson.Result
	MaxTokens               gjson.Result
	HasMaxCompletionTokens  bool
	HasPromptCacheRetention bool
	HasSafetyIdentifier     bool
	HasPromptCacheOptions   bool
	Input                   gjson.Result
	patches                 []openAIRequestPatch
	patchesDisabled         bool
}

type openAIRequestPatch struct {
	path   string
	delete bool
	value  any
}

func newOpenAIRequestView(body []byte) openAIRequestView {
	if len(body) == 0 {
		return openAIRequestView{InstructionsEmpty: true}
	}

	const (
		modelField uint32 = 1 << iota
		streamField
		promptCacheKeyField
		previousResponseIDField
		serviceTierField
		reasoningField
		reasoningEffortTopField
		metadataField
		instructionsField
		typeField
		textVerbosityField
		textFormatTypeField
		responseFormatField
		maxOutputTokensField
		maxTokensField
		maxCompletionTokensField
		promptCacheRetentionField
		safetyIdentifierField
		promptCacheOptionsField
		inputField
		allRequestViewFields = modelField | streamField | promptCacheKeyField |
			previousResponseIDField | serviceTierField | reasoningField | reasoningEffortTopField |
			metadataField | instructionsField | typeField |
			textVerbosityField | textFormatTypeField | responseFormatField |
			maxOutputTokensField | maxTokensField |
			maxCompletionTokensField | promptCacheRetentionField | safetyIdentifierField |
			promptCacheOptionsField | inputField
	)

	view := openAIRequestView{body: body, InstructionsEmpty: true}
	root := parseRawJSONView(body)
	if !root.IsObject() {
		return view
	}
	var seen uint32
	// 异步计费可能持有单个标量，克隆短字段避免同时保留整份请求体。
	field := func(value gjson.Result) string {
		return strings.Clone(strings.TrimSpace(value.String()))
	}
	root.ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "model":
			if seen&modelField == 0 {
				view.Model = field(value)
				seen |= modelField
			}
		case "stream":
			if seen&streamField == 0 {
				view.Stream = value.Bool()
				seen |= streamField
			}
		case "prompt_cache_key":
			if seen&promptCacheKeyField == 0 {
				view.PromptCacheKey = field(value)
				seen |= promptCacheKeyField
			}
		case "previous_response_id":
			if seen&previousResponseIDField == 0 {
				view.HasPreviousResponseID = true
				view.PreviousResponseID = field(value)
				seen |= previousResponseIDField
			}
		case "service_tier":
			if seen&serviceTierField == 0 {
				view.ServiceTier = field(value)
				view.HasServiceTier = value.Exists()
				seen |= serviceTierField
			}
		case "reasoning":
			if seen&reasoningField == 0 {
				if effort := value.Get("effort"); effort.Exists() {
					view.ReasoningEffort = field(effort)
					seen |= reasoningField
				}
			}
		case "reasoning_effort":
			if seen&reasoningEffortTopField == 0 {
				view.ReasoningEffortTop = field(value)
				seen |= reasoningEffortTopField
			}
		case "metadata":
			if seen&metadataField == 0 {
				if uid := value.Get("user_id"); uid.Exists() {
					view.MetadataUserID = field(uid)
					seen |= metadataField
				}
			}
		case "instructions":
			if seen&instructionsField == 0 {
				view.InstructionsEmpty = value.Type != gjson.String || strings.TrimSpace(value.String()) == ""
				seen |= instructionsField
			}
		case "type":
			if seen&typeField == 0 {
				view.ResponseCreate = value.Str == "response.create"
				seen |= typeField
			}
		case "text":
			if value.IsObject() {
				if seen&textVerbosityField == 0 && value.Get("verbosity").Exists() {
					view.HasTextVerbosity = true
					seen |= textVerbosityField
				}
				if seen&textFormatTypeField == 0 {
					if ft := value.Get("format.type"); ft.Exists() {
						view.TextFormatType = field(ft)
						seen |= textFormatTypeField
					}
				}
			}
		case "response_format":
			if seen&responseFormatField == 0 && value.IsObject() {
				if rt := value.Get("type"); rt.Exists() {
					view.ResponseFormatType = field(rt)
					seen |= responseFormatField
				}
			}
		case "max_output_tokens":
			if seen&maxOutputTokensField == 0 {
				view.MaxOutputTokens = value
				seen |= maxOutputTokensField
			}
		case "max_tokens":
			if seen&maxTokensField == 0 {
				view.MaxTokens = value
				seen |= maxTokensField
			}
		case "max_completion_tokens":
			if seen&maxCompletionTokensField == 0 {
				view.HasMaxCompletionTokens = true
				seen |= maxCompletionTokensField
			}
		case "prompt_cache_retention":
			if seen&promptCacheRetentionField == 0 {
				view.HasPromptCacheRetention = true
				seen |= promptCacheRetentionField
			}
		case "safety_identifier":
			if seen&safetyIdentifierField == 0 {
				view.HasSafetyIdentifier = true
				seen |= safetyIdentifierField
			}
		case "prompt_cache_options":
			if seen&promptCacheOptionsField == 0 {
				view.HasPromptCacheOptions = true
				seen |= promptCacheOptionsField
			}
		case "input":
			if seen&inputField == 0 {
				view.Input = value
				seen |= inputField
			}
		}
		return seen != allRequestViewFields
	})
	return view
}

// Decode 保留阶段一既有 full-map 行为；后续阶段会把调用点下沉到复杂分支。
func (v *openAIRequestView) Decode(c *gin.Context) (map[string]any, error) {
	return getOpenAIRequestBodyMap(c, v.body)
}

func (v *openAIRequestView) MarkPatchSet(path string, value any) {
	if v == nil || v.patchesDisabled {
		return
	}
	path = strings.TrimSpace(path)
	if !isSimpleOpenAIRequestPatchPath(path) {
		v.DisablePatches()
		return
	}
	v.patches = append(v.patches, openAIRequestPatch{path: path, value: value})
}

func (v *openAIRequestView) MarkPatchDelete(path string) {
	if v == nil || v.patchesDisabled {
		return
	}
	path = strings.TrimSpace(path)
	if !isSimpleOpenAIRequestPatchPath(path) {
		v.DisablePatches()
		return
	}
	v.patches = append(v.patches, openAIRequestPatch{path: path, delete: true})
}

func isSimpleOpenAIRequestPatchPath(path string) bool {
	if path == "" || strings.ContainsRune(path, '\\') {
		return false
	}
	for _, part := range strings.Split(path, ".") {
		if strings.TrimSpace(part) == "" {
			return false
		}
	}
	return true
}

func (v *openAIRequestView) DisablePatches() {
	if v == nil {
		return
	}
	v.patchesDisabled = true
	v.patches = nil
}

func (v *openAIRequestView) HasPatches() bool {
	return !v.patchesDisabled && len(v.patches) > 0
}

func (v *openAIRequestView) ApplyPatches() ([]byte, error) {
	if v.patchesDisabled || len(v.patches) == 0 {
		return nil, errors.New("openai request patches disabled")
	}
	body := v.body
	for _, patch := range v.patches {
		var err error
		if patch.delete {
			body, err = sjson.DeleteBytes(body, patch.path)
		} else {
			body, err = sjson.SetBytes(body, patch.path, patch.value)
		}
		if err != nil {
			return nil, err
		}
	}
	return body, nil
}

func setOpenAIRequestMapPath(reqBody map[string]any, path string, value any) {
	path = strings.TrimSpace(path)
	if reqBody == nil || path == "" {
		return
	}
	parts := strings.Split(path, ".")
	current := reqBody
	for _, part := range parts[:len(parts)-1] {
		part = strings.TrimSpace(part)
		if part == "" {
			return
		}
		next, _ := current[part].(map[string]any)
		if next == nil {
			next = map[string]any{}
			current[part] = next
		}
		current = next
	}
	last := strings.TrimSpace(parts[len(parts)-1])
	if last != "" {
		current[last] = value
	}
}

func deleteOpenAIRequestMapPath(reqBody map[string]any, path string) {
	path = strings.TrimSpace(path)
	if reqBody == nil || path == "" {
		return
	}
	parts := strings.Split(path, ".")
	current := reqBody
	for _, part := range parts[:len(parts)-1] {
		part = strings.TrimSpace(part)
		if part == "" {
			return
		}
		next, _ := current[part].(map[string]any)
		if next == nil {
			return
		}
		current = next
	}
	last := strings.TrimSpace(parts[len(parts)-1])
	if last != "" {
		delete(current, last)
	}
}

func extractOpenAIRequestMetaFromBody(body []byte) (model string, stream bool, promptCacheKey string) {
	view := newOpenAIRequestView(body)
	return view.Model, view.Stream, view.PromptCacheKey
}

func collectOpenAIContentBreakpointEdits(content gjson.Result, edits *[]jsonSpanEdit) error {
	if !content.IsArray() {
		return nil
	}
	var editErr error
	content.ForEach(func(_, part gjson.Result) bool {
		if !part.IsObject() || !part.Get("prompt_cache_breakpoint").Exists() {
			return true
		}
		cleaned, err := sjson.Delete(part.Raw, "prompt_cache_breakpoint")
		if err != nil {
			editErr = err
			return false
		}
		edit, ok := newJSONSpanEdit(part, cleaned)
		if !ok {
			editErr = fmt.Errorf("locate prompt_cache_breakpoint content part")
			return false
		}
		*edits = append(*edits, edit)
		return true
	})
	return editErr
}

func stripOpenAIInputFieldsAndContentBreakpoints(body []byte, itemKeys ...string) ([]byte, bool, error) {
	input := parseRawJSONView(body).Get("input")
	if !input.IsArray() {
		return body, false, nil
	}
	var edits []jsonSpanEdit
	var editErr error
	input.ForEach(func(_, item gjson.Result) bool {
		if !item.IsObject() {
			return true
		}
		raw := item.Raw
		itemChanged := false
		for _, key := range itemKeys {
			if !item.Get(key).Exists() {
				continue
			}
			var err error
			raw, err = sjson.Delete(raw, key)
			if err != nil {
				editErr = err
				return false
			}
			itemChanged = true
		}
		if itemChanged {
			var innerEdits []jsonSpanEdit
			if err := collectOpenAIContentBreakpointEdits(gjson.Parse(raw).Get("content"), &innerEdits); err != nil {
				editErr = err
				return false
			}
			if len(innerEdits) > 0 {
				next, ok := applyJSONSpanEdits([]byte(raw), innerEdits)
				if !ok {
					editErr = fmt.Errorf("apply prompt_cache_breakpoint edits on content")
					return false
				}
				raw = string(next)
			}
			edit, ok := newJSONSpanEdit(item, raw)
			if !ok {
				editErr = fmt.Errorf("locate input item edit")
				return false
			}
			edits = append(edits, edit)
			return true
		}
		if err := collectOpenAIContentBreakpointEdits(item.Get("content"), &edits); err != nil {
			editErr = err
			return false
		}
		return true
	})
	if editErr != nil {
		return nil, false, editErr
	}
	if len(edits) == 0 {
		return body, false, nil
	}
	out, ok := applyJSONSpanEdits(body, edits)
	if !ok {
		return nil, false, fmt.Errorf("apply input field edits")
	}
	return out, true, nil
}

func normalizeOpenAIOAuthResponsesCompatibilityFields(reqBody map[string]any) bool {
	if reqBody == nil {
		return false
	}
	changed := false
	if prompt, exists := reqBody["prompt"]; exists {
		if input, hasInput := reqBody["input"]; !hasInput || input == nil {
			if prompt != nil {
				reqBody["input"] = prompt
			}
		}
		delete(reqBody, "prompt")
		changed = true
	}
	if _, exists := reqBody["commands"]; exists {
		delete(reqBody, "commands")
		changed = true
	}
	// Codex 拒绝显式的 prompt_cache_breakpoint 提示。
	if _, exists := reqBody["prompt_cache_breakpoint"]; exists {
		delete(reqBody, "prompt_cache_breakpoint")
		changed = true
	}
	// 自定义提供商名为 OpenAI 时可能带入 Codex 内部消息元数据，需移除以免上游拒绝。
	input, _ := reqBody["input"].([]any)
	for _, value := range input {
		item, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if _, exists := item[openAIOAuthInputInternalMetadataField]; exists {
			delete(item, openAIOAuthInputInternalMetadataField)
			changed = true
		}
		if _, exists := item["prompt_cache_breakpoint"]; exists {
			delete(item, "prompt_cache_breakpoint")
			changed = true
		}
		content, _ := item["content"].([]any)
		for _, partValue := range content {
			part, ok := partValue.(map[string]any)
			if !ok {
				continue
			}
			if _, exists := part["prompt_cache_breakpoint"]; exists {
				delete(part, "prompt_cache_breakpoint")
				changed = true
			}
		}
	}
	return changed
}

// openAIOAuthInputInternalMetadataField 是 Codex 附带在 input 项上的内部元数据字段名。
const openAIOAuthInputInternalMetadataField = "internal_chat_message_metadata_passthrough"

func normalizeOpenAIOAuthResponsesCompatibilityBody(body []byte) ([]byte, bool, error) {
	if len(body) == 0 {
		return body, false, nil
	}
	normalized := body
	changed := false
	prompt := gjson.GetBytes(normalized, "prompt")
	if prompt.Exists() {
		input := gjson.GetBytes(normalized, "input")
		if prompt.Type != gjson.Null && (!input.Exists() || input.Type == gjson.Null) {
			next, err := sjson.SetRawBytes(normalized, "input", []byte(prompt.Raw))
			if err != nil {
				return body, false, fmt.Errorf("normalize oauth responses prompt: %w", err)
			}
			normalized = next
		}
		next, err := sjson.DeleteBytes(normalized, "prompt")
		if err != nil {
			return body, false, fmt.Errorf("normalize oauth responses delete prompt: %w", err)
		}
		normalized = next
		changed = true
	}
	if gjson.GetBytes(normalized, "commands").Exists() {
		next, err := sjson.DeleteBytes(normalized, "commands")
		if err != nil {
			return body, false, fmt.Errorf("normalize oauth responses delete commands: %w", err)
		}
		normalized = next
		changed = true
	}
	mayEscape := JSONMayEscapePlainASCII(normalized)
	hasBreakpoint := mayEscape || bytes.Contains(normalized, []byte("prompt_cache_breakpoint"))
	if hasBreakpoint && parseRawJSONView(normalized).Get("prompt_cache_breakpoint").Exists() {
		next, err := sjson.DeleteBytes(normalized, "prompt_cache_breakpoint")
		if err != nil {
			return body, false, fmt.Errorf("normalize oauth responses delete prompt_cache_breakpoint: %w", err)
		}
		normalized = next
		changed = true
	}
	// 只清理输入项上的兼容字段和内容块的缓存断点，用户正文中同名字段保留。
	if hasBreakpoint || bytes.Contains(normalized, []byte("internal_chat_message_metadata_passthrough")) {
		next, inputChanged, err := stripOpenAIInputFieldsAndContentBreakpoints(
			normalized,
			"internal_chat_message_metadata_passthrough",
			"prompt_cache_breakpoint",
		)
		if err != nil {
			return body, false, fmt.Errorf("normalize oauth input compatibility fields: %w", err)
		}
		if inputChanged {
			return next, true, nil
		}
	}
	return normalized, changed, nil
}

func normalizeOpenAIResponsesReasoningMode(body []byte) ([]byte, bool, error) {
	if len(body) == 0 {
		return body, false, nil
	}
	mode := gjson.GetBytes(body, "reasoning.mode")
	if !mode.Exists() || mode.Type != gjson.String {
		return body, false, nil
	}
	updated := body
	effort := gjson.GetBytes(body, "reasoning.effort")
	if (!effort.Exists() || effort.Type == gjson.Null || strings.TrimSpace(effort.String()) == "") &&
		strings.EqualFold(strings.TrimSpace(mode.String()), "pro") {
		var err error
		updated, err = sjson.SetBytes(updated, "reasoning.effort", "max")
		if err != nil {
			return body, false, fmt.Errorf("set reasoning effort for mode=pro: %w", err)
		}
	}
	updated, err := sjson.DeleteBytes(updated, "reasoning.mode")
	if err != nil {
		return body, false, fmt.Errorf("delete unsupported reasoning.mode: %w", err)
	}
	if reasoning := gjson.GetBytes(updated, "reasoning"); reasoning.Exists() && reasoning.IsObject() && len(reasoning.Map()) == 0 {
		updated, err = sjson.DeleteBytes(updated, "reasoning")
		if err != nil {
			return body, false, fmt.Errorf("delete empty reasoning object: %w", err)
		}
	}
	return updated, true, nil
}

func normalizeOpenAIResponseFormatSchemasBody(body []byte) ([]byte, bool, error) {
	if len(body) == 0 {
		return body, false, nil
	}
	textFormat := strings.TrimSpace(gjson.GetBytes(body, "text.format.type").String())
	responseFormat := strings.TrimSpace(gjson.GetBytes(body, "response_format.type").String())
	if textFormat != "json_schema" && responseFormat != "json_schema" {
		return body, false, nil
	}
	var reqBody map[string]any
	if err := decodeOpenAIJSONUseNumber(body, &reqBody); err != nil {
		return body, false, fmt.Errorf("normalize responses schema body: %w", err)
	}
	if !normalizeOpenAIResponseFormatSchemas(reqBody) {
		return body, false, nil
	}
	normalized, err := json.Marshal(reqBody)
	if err != nil {
		return body, false, fmt.Errorf("serialize normalized responses schema body: %w", err)
	}
	return normalized, true, nil
}

func normalizeOpenAIResponsesWebSocketCompatibilityBody(body []byte, account *Account, responsesLite bool) ([]byte, bool, error) {
	return normalizeOpenAIResponsesCompatibilityBodyWithOptions(body, account, openAIResponsesCompatibilityOptions{ResponsesLite: responsesLite, WebSocket: true})
}

// 显式传入转换配置，保证 HTTP 与 WS 的输出预算规则一致。
func normalizeOpenAIResponsesWebSocketCompatibilityBodyWithConfig(cfg *config.Config, body []byte, account *Account, responsesLite bool) ([]byte, bool, error) {
	return normalizeOpenAIResponsesCompatibilityBodyWithOptions(body, account, openAIResponsesCompatibilityOptions{Config: cfg, ResponsesLite: responsesLite, WebSocket: true})
}

type openAIResponsesCompatibilityOptions struct {
	Config        *config.Config
	ResponsesLite bool
	// Compact 标记压缩端点，其报文不进行搜索历史等请求形态改写。
	Compact bool
	// 原生 WebSocket 需保留 additional_tools 的原始标识，否则预热后的会话可能被关闭。
	// 切到 HTTP 桥后再按 HTTP 转发要求压缩标识。
	WebSocket bool
}

func normalizeOpenAIResponsesCompatibilityBodyWithOptions(body []byte, account *Account, opts openAIResponsesCompatibilityOptions) ([]byte, bool, error) {
	responsesLite := opts.ResponsesLite
	if account == nil || !account.IsOpenAI() {
		return body, false, nil
	}
	normalized := body
	changed := false
	if account.IsOpenAIOAuthLike() {
		var err error
		normalized, changed, err = normalizeOpenAIResponsesLegacyIngressWithConfig(opts.Config, body)
		if err != nil {
			return body, false, err
		}
		if !opts.WebSocket {
			if next, idsChanged, err := normalizeCodexAdditionalToolsIDsBody(normalized); err != nil {
				return body, false, err
			} else if idsChanged {
				normalized = next
				changed = true
			}
		}
	}
	if next, dropped, err := dropOpenAIPlaceholderTools(normalized); err != nil {
		return body, false, err
	} else if dropped {
		normalized = next
		changed = true
	}
	if next, normalizedReasoningContent, err := normalizeOpenAIResponsesReasoningContentReplay(normalized); err != nil {
		return body, false, err
	} else if normalizedReasoningContent {
		normalized = next
		changed = true
	}
	if account.IsOpenAIApiKey() {
		if next, normalizedParallel, err := normalizeOpenAIParallelToolCallsWithoutTools(normalized, responsesLite); err != nil {
			return body, false, err
		} else if normalizedParallel {
			normalized = next
			changed = true
		}
		if next, normalizedReasoning, err := normalizeOpenAIAPIKeyStoreFalseReasoningReplay(normalized, false); err != nil {
			return body, false, err
		} else if normalizedReasoning {
			normalized = next
			changed = true
		}
	}
	if sanitized, idsChanged, err := sanitizeOpenAIResponsesInputItemIDs(normalized); err != nil {
		return body, false, fmt.Errorf("sanitize websocket Responses input item IDs: %w", err)
	} else if idsChanged {
		normalized = sanitized
		changed = true
	}
	if account != nil && account.IsOpenAI() && account.IsOAuth() {
		if reasoningBody, reasoningChanged, err := normalizeOpenAIResponsesReasoningMode(normalized); err != nil {
			return body, false, err
		} else if reasoningChanged {
			normalized = reasoningBody
			changed = true
		}
	}
	if account != nil && account.IsOpenAIOAuthLike() {
		oauthBody, oauthChanged, err := normalizeOpenAIOAuthResponsesCompatibilityBody(normalized)
		if err != nil {
			return body, false, err
		}
		normalized = oauthBody
		changed = changed || oauthChanged
		for _, field := range openAIChatGPTInternalUnsupportedFields {
			if !gjson.GetBytes(normalized, field).Exists() {
				continue
			}
			next, deleteErr := sjson.DeleteBytes(normalized, field)
			if deleteErr != nil {
				return body, false, fmt.Errorf("normalize websocket body delete %s: %w", field, deleteErr)
			}
			normalized = next
			changed = true
		}
		// 完整请求保留明确输出上限，旧 Compact 和空值按未指定处理。
		if output := gjson.GetBytes(normalized, "max_output_tokens"); output.Exists() && (opts.Compact || output.Type == gjson.Null) {
			next, err := sjson.DeleteBytes(normalized, "max_output_tokens")
			if err != nil {
				return body, false, err
			}
			normalized, changed = next, true
		}
		if !opts.Compact {
			webSearchBody, webSearchChanged, err := ensureOpenAIOAuthWebSearchToolForHistoryBody(normalized, responsesLite)
			if err != nil {
				return body, false, fmt.Errorf("normalize websocket body: %w", err)
			}
			normalized = webSearchBody
			changed = changed || webSearchChanged
		}
	}
	needsOrphanCleanup := account != nil && account.IsOpenAIOAuthLike() &&
		gjson.GetBytes(normalized, "input").IsArray()
	if needsOrphanCleanup || openAIResponsesInputMayNeedTruncation(normalized) {
		var reqBody map[string]any
		if err := decodeOpenAIJSONUseNumber(normalized, &reqBody); err != nil {
			return body, false, fmt.Errorf("normalize websocket Responses body: %w", err)
		}
		mapChanged := false
		if needsOrphanCleanup {
			if input, ok := reqBody["input"].([]any); ok && sanitizeOpenAIResponsesOrphanToolOutputs(
				reqBody,
				input,
				strings.TrimSpace(firstNonEmptyString(reqBody["previous_response_id"])) != "",
			) {
				mapChanged = true
			}
		}
		if truncateOpenAIResponsesInputText(reqBody) {
			mapChanged = true
		}
		if mapChanged {
			next, err := marshalOpenAIUpstreamJSON(reqBody)
			if err != nil {
				return body, false, fmt.Errorf("serialize normalized websocket Responses body: %w", err)
			}
			normalized = next
			changed = true
		}
	}
	if schemaBody, schemaChanged, err := normalizeOpenAIResponseFormatSchemasBody(normalized); err != nil {
		return body, false, err
	} else if schemaChanged {
		normalized = schemaBody
		changed = true
	}
	if openAIRequestBodyImageGenerationToolNeedsNormalization(normalized) {
		var reqBody map[string]any
		if err := json.Unmarshal(normalized, &reqBody); err != nil {
			return body, false, fmt.Errorf("normalize websocket image tool body: %w", err)
		}
		if normalizeOpenAIResponsesImageGenerationTools(reqBody) {
			next, err := json.Marshal(reqBody)
			if err != nil {
				return body, false, fmt.Errorf("serialize normalized websocket image tool body: %w", err)
			}
			normalized = next
			changed = true
		}
	}
	if account != nil {
		if schemaBody, schemaChanged, err := sanitizeOpenAIResponsesToolSchemasForPlatform(normalized, account.Platform); err != nil {
			return body, false, fmt.Errorf("normalize websocket tool schemas: %w", err)
		} else if schemaChanged {
			normalized = schemaBody
			changed = true
		}
	}
	// Keep this last: earlier compatibility passes may filter or rebuild input.
	// Remote compaction v2 requires one trigger as the final input item.
	if triggerBody, triggerChanged, err := NormalizeCompactionTriggerInputOrder(normalized); err != nil {
		return body, false, fmt.Errorf("normalize websocket compaction trigger order: %w", err)
	} else if triggerChanged {
		normalized = triggerBody
		changed = true
	}
	return normalized, changed, nil
}

// normalizeOpenAIPassthroughOAuthBody 将透传 OAuth 请求体收敛为旧链路关键行为：
// 1) 删除 ChatGPT internal API 不支持的顶层 Responses 参数
// 2) store=false 3) 非 compact 保持 stream=true；compact 强制 stream=false
func normalizeOpenAIPassthroughOAuthBody(body []byte, compact bool) ([]byte, bool, error) {
	if len(body) == 0 {
		return body, false, nil
	}

	normalized, changed, err := normalizeOpenAIOAuthResponsesCompatibilityBody(body)
	if err != nil {
		return body, false, err
	}
	if reasoningBody, reasoningChanged, reasoningErr := normalizeOpenAIResponsesReasoningMode(normalized); reasoningErr != nil {
		return body, false, reasoningErr
	} else if reasoningChanged {
		normalized = reasoningBody
		changed = true
	}

	for _, field := range openAIChatGPTInternalUnsupportedFields {
		if value := gjson.GetBytes(normalized, field); !value.Exists() {
			continue
		}
		next, err := sjson.DeleteBytes(normalized, field)
		if err != nil {
			return body, false, fmt.Errorf("normalize passthrough body delete %s: %w", field, err)
		}
		normalized = next
		changed = true
	}
	// 完整请求保留明确输出上限，旧 Compact 和空值按未指定处理。
	if output := gjson.GetBytes(normalized, "max_output_tokens"); output.Exists() && (compact || output.Type == gjson.Null) {
		next, err := sjson.DeleteBytes(normalized, "max_output_tokens")
		if err != nil {
			return body, false, err
		}
		normalized, changed = next, true
	}
	if schemaBody, schemaChanged, schemaErr := normalizeOpenAIResponseFormatSchemasBody(normalized); schemaErr != nil {
		return body, false, schemaErr
	} else if schemaChanged {
		normalized = schemaBody
		changed = true
	}

	// ChatGPT internal API 要求 input 必须是条目数组。
	if inputResult := parseRawJSONView(normalized).Get("input"); inputResult.Exists() {
		switch {
		case inputResult.Type == gjson.String:
			text := inputResult.String()
			var inputValue any
			if strings.TrimSpace(text) != "" {
				inputValue = []any{map[string]any{
					"type": "message", "role": "user", "content": text,
				}}
			} else {
				inputValue = []any{}
			}
			next, err := sjson.SetBytes(normalized, "input", inputValue)
			if err != nil {
				return body, false, fmt.Errorf("normalize passthrough body input string: %w", err)
			}
			normalized = next
			changed = true
		case inputResult.Type == gjson.JSON && !inputResult.IsArray():
			next, err := sjson.SetRawBytes(normalized, "input", []byte("["+inputResult.Raw+"]"))
			if err != nil {
				return body, false, fmt.Errorf("normalize passthrough body input object: %w", err)
			}
			normalized = next
			changed = true
		}
	}

	if compact {
		if store := gjson.GetBytes(normalized, "store"); store.Exists() {
			next, err := sjson.DeleteBytes(normalized, "store")
			if err != nil {
				return body, false, fmt.Errorf("normalize passthrough body delete store: %w", err)
			}
			normalized = next
			changed = true
		}
		if stream := gjson.GetBytes(normalized, "stream"); stream.Exists() {
			next, err := sjson.DeleteBytes(normalized, "stream")
			if err != nil {
				return body, false, fmt.Errorf("normalize passthrough body delete stream: %w", err)
			}
			normalized = next
			changed = true
		}
	} else {
		if store := gjson.GetBytes(normalized, "store"); !store.Exists() || store.Type != gjson.False {
			next, err := sjson.SetBytes(normalized, "store", false)
			if err != nil {
				return body, false, fmt.Errorf("normalize passthrough body store=false: %w", err)
			}
			normalized = next
			changed = true
		}
		if stream := gjson.GetBytes(normalized, "stream"); !stream.Exists() || stream.Type != gjson.True {
			next, err := sjson.SetBytes(normalized, "stream", true)
			if err != nil {
				return body, false, fmt.Errorf("normalize passthrough body stream=true: %w", err)
			}
			normalized = next
			changed = true
		}
	}

	return normalized, changed, nil
}

func detectOpenAIPassthroughInstructionsRejectReason(reqModel string, body []byte) string {
	if !isOpenAICodexModel(reqModel) {
		return ""
	}

	instructions := gjson.GetBytes(body, "instructions")
	if !instructions.Exists() {
		return ""
	}
	if instructions.Type != gjson.String {
		return "instructions_not_string"
	}
	if strings.TrimSpace(instructions.String()) == "" {
		return "instructions_empty"
	}
	return ""
}

// isOpenAICodexModel 判断请求模型是否属于需要 Codex 指令语义的模型族。
func isOpenAICodexModel(model string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(model)), "codex")
}

// extractOpenAIReasoningEffortFromBody 按优先级传入模型候选（如 upstreamModel,
// billingModel, originalModel）。显式 effort 只做格式归一化并如实记录；body 未携带
// effort 时才从模型后缀推导并执行模型能力判断。OAuth 的 normalizeCodexModel 会
// 剥掉 upstreamModel 的 effort 后缀，因此推导时必须保留原始模型候选。
func extractOpenAIReasoningEffortFromBody(body []byte, modelCandidates ...string) *string {
	reasoningEffort := strings.TrimSpace(gjson.GetBytes(body, "reasoning.effort").String())
	if reasoningEffort == "" {
		reasoningEffort = strings.TrimSpace(gjson.GetBytes(body, "reasoning_effort").String())
	}
	if latest, _ := latestResponsesInputEffort(body); latest != "" {
		reasoningEffort = latest
	}
	return resolveOpenAIReasoningEffort(reasoningEffort, modelCandidates)
}

// 复用当前请求视图读取实际转发档位，历史中的有效配置更新仍优先于顶层声明。
func extractOpenAIReasoningEffortFromView(view *openAIRequestView, modelCandidates ...string) *string {
	effort := firstNonEmpty(view.ReasoningEffort, view.ReasoningEffortTop)
	if view.Input.IsArray() && (strings.Contains(view.Input.Raw, responsesConfigurationUpdate) || JSONMayEscapePlainASCII(view.body)) {
		if latest, _ := latestResponsesInputEffortFromInput(view.Input); latest != "" {
			effort = latest
		}
	}
	return resolveOpenAIReasoningEffort(effort, modelCandidates)
}

// 实际转发档位按原值规范化，只有缺省时才从模型后缀推导。
func resolveOpenAIReasoningEffort(reasoningEffort string, modelCandidates []string) *string {
	if reasoningEffort != "" {
		normalized := normalizeOpenAIReasoningEffort(reasoningEffort)
		if normalized == "" {
			return nil
		}
		return &normalized
	}

	value := deriveOpenAIReasoningEffortFromModelCandidates(modelCandidates)
	if value == "" {
		return nil
	}
	return &value
}

const responsesConfigurationUpdate = "configuration_update"

// 客户端可固定顶层档位以命中缓存，请求日志优先采用本轮最后一次有效配置更新。
func latestResponsesInputEffort(body []byte) (string, int) {
	if !bytes.Contains(body, []byte(responsesConfigurationUpdate)) && !JSONMayEscapePlainASCII(body) {
		return "", -1
	}
	return latestResponsesInputEffortFromInput(parseRawJSONView(body).Get("input"))
}

// disabled 是持久推理，ultra 必须交给参数校验拒绝。其它未知字符串不能覆盖仍生效的档位。
func recognizedResponsesInputEffort(effort string) bool {
	return strings.EqualFold(effort, "disabled") || strings.EqualFold(effort, "ultra") ||
		strings.EqualFold(effort, "none") || NormalizeMaxReasoningEffort(effort) != ""
}

// 只把最后一条能识别的配置交给分组策略。若仅有未知值，保留原值供审计，避免误记顶层档位。
func latestResponsesInputEffortFromInput(input gjson.Result) (string, int) {
	if !input.IsArray() {
		return "", -1
	}
	var latest string
	index := -1
	input.ForEach(func(key, item gjson.Result) bool {
		if item.Get("type").Str == responsesConfigurationUpdate {
			if effort := strings.TrimSpace(item.Get("reasoning.effort").Str); effort != "" {
				if recognizedResponsesInputEffort(effort) {
					latest, index = effort, int(key.Int())
				} else if index < 0 {
					latest = effort
				}
			}
		}
		return true
	})
	return latest, index
}

// 解码后的请求遵循与原始 JSON 相同的配置更新优先级。
func latestResponsesInputEffortFromMap(reqBody map[string]any) string {
	items, _ := reqBody["input"].([]any)
	var unknown string
	for i := len(items) - 1; i >= 0; i-- {
		item, _ := items[i].(map[string]any)
		if kind, _ := item["type"].(string); kind != responsesConfigurationUpdate {
			continue
		}
		reasoning, _ := item["reasoning"].(map[string]any)
		effort, _ := reasoning["effort"].(string)
		effort = strings.TrimSpace(effort)
		if effort == "" {
			continue
		}
		if recognizedResponsesInputEffort(effort) {
			return effort
		}
		if unknown == "" {
			unknown = effort
		}
	}
	return unknown
}

// CanonicalRequestedReasoningEffort 提取策略改写前客户端请求的推理档位。
// 显式字段优先（包括 none）；缺失显式字段时再从模型名末尾的档位后缀推导。
func CanonicalRequestedReasoningEffort(body []byte, modelCandidates ...string) *string {
	raw := strings.TrimSpace(gjson.GetBytes(body, "reasoning.effort").String())
	if raw == "" {
		raw = strings.TrimSpace(gjson.GetBytes(body, "reasoning_effort").String())
	}
	if raw == "" {
		raw = strings.TrimSpace(gjson.GetBytes(body, "output_config.effort").String())
	}
	return canonicalRequestedEffort(body, raw, modelCandidates, true)
}

// CanonicalRequestedReasoningEffortWithFields 复用入口读到的请求档位与模型名，保留配置更新优先级。
// modelCandidates 已包含入站模型时，无需在无后缀请求上再次扫描正文。
func CanonicalRequestedReasoningEffortWithFields(body []byte, reasoningEffort, reasoningEffortTop, outputConfigEffort string, modelCandidates ...string) *string {
	raw := firstNonEmpty(reasoningEffort, reasoningEffortTop, outputConfigEffort)
	return canonicalRequestedEffort(body, raw, modelCandidates, len(modelCandidates) == 0)
}

func canonicalRequestedEffort(body []byte, raw string, modelCandidates []string, readBodyModel bool) *string {
	if latest, _ := latestResponsesInputEffort(body); latest != "" {
		raw = latest
	}
	if raw != "" {
		canonical := normalizeRequestedOpenAIReasoningEffort(raw)
		if canonical == "" {
			return nil
		}
		return &canonical
	}
	for _, model := range modelCandidates {
		if effort := canonicalReasoningEffortFromModelSuffix(model); effort != "" {
			return &effort
		}
	}
	if readBodyModel {
		model := strings.TrimSpace(gjson.GetBytes(body, "model").String())
		if effort := canonicalReasoningEffortFromModelSuffix(model); effort != "" {
			return &effort
		}
	}
	return nil
}

func canonicalReasoningEffortFromModelSuffix(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	if slash := strings.LastIndexByte(model, '/'); slash >= 0 {
		model = model[slash+1:]
	}
	parts := strings.FieldsFunc(strings.ToLower(model), func(r rune) bool {
		return r == '-' || r == '_' || r == ' '
	})
	if len(parts) == 0 {
		return ""
	}
	return NormalizeMaxReasoningEffort(parts[len(parts)-1])
}

// extractEffectiveOpenAIReasoningEffortFromBody 从最终上游请求体读取实际转发档位。
// 原请求提供非空 effort、但最终请求体已不再携带时，不允许再从模型后缀补值；
// 空字符串、空白字符串和 null 沿用既有语义，视为未提供。
func extractEffectiveOpenAIReasoningEffortFromBody(upstreamBody, originalBody []byte, modelCandidates ...string) *string {
	latest, _ := latestResponsesInputEffort(originalBody)
	if latest != "" || strings.TrimSpace(gjson.GetBytes(originalBody, "reasoning.effort").String()) != "" ||
		strings.TrimSpace(gjson.GetBytes(originalBody, "reasoning_effort").String()) != "" {
		return extractOpenAIReasoningEffortFromBody(upstreamBody)
	}
	return extractOpenAIReasoningEffortFromBody(upstreamBody, modelCandidates...)
}

func extractOpenAIServiceTier(reqBody map[string]any) *string {
	if reqBody == nil {
		return nil
	}
	raw, ok := reqBody["service_tier"].(string)
	if !ok {
		return nil
	}
	return normalizeOpenAIServiceTier(raw)
}

func extractOpenAIServiceTierFromBody(body []byte) *string {
	if len(body) == 0 {
		return nil
	}
	return normalizeOpenAIServiceTier(gjson.GetBytes(body, "service_tier").String())
}

func normalizeOpenAIServiceTier(raw string) *string {
	value := strings.ToLower(strings.TrimSpace(raw))
	if value == "" {
		return nil
	}
	if value == "fast" {
		value = "priority"
	}
	// 放过 OpenAI 官方文档定义的合法 tier 值，以及 Codex/API 新增的 ultrafast。
	// Codex 客户端会发 priority、flex 或 ultrafast；直连 OpenAI SDK 的用户还会
	// 透传 auto/default/scale。真未知值仍返回 nil，由
	// normalizeResponsesBodyServiceTier 从 body 中删除。
	switch value {
	case "priority", "flex", "auto", "default", "scale", OpenAIFastTierUltrafast:
		return &value
	default:
		return nil
	}
}

// OpenAIFastBlockedError 表示请求被 OpenAI Fast 策略的 block 动作拒绝。
// ErrInvalidOpenAIServiceTier 表示请求携带了未知的 service_tier。handler 会将其
// 转换为 400 invalid_request_error，避免静默剥离字段而掩盖客户端意图。
type ErrInvalidOpenAIServiceTier struct {
	Value string
}

func (e *ErrInvalidOpenAIServiceTier) Error() string {
	return fmt.Sprintf("invalid service_tier %q: must be one of auto, default, fast, flex, priority, scale, ultrafast", e.Value)
}

const invalidOpenAIServiceTierValueMaxLen = 64

func boundInvalidOpenAIServiceTierValue(raw string) string {
	if len(raw) <= invalidOpenAIServiceTierValueMaxLen {
		return raw
	}
	return raw[:invalidOpenAIServiceTierValueMaxLen] + "..."
}

// ValidateOpenAIServiceTierField 校验 OpenAI 兼容请求体中的 service_tier 字段。
//
// 空值或 null 保持兼容；fast 归一化为 priority；priority、flex、auto、default、
// scale、ultrafast 原样通过。显式的非字符串、空字符串或未知值返回校验错误。
func ValidateOpenAIServiceTierField(body []byte) (string, error) {
	if !bytes.Contains(body, []byte(`"service_tier"`)) && !JSONMayEscapePlainASCII(body) {
		return "", nil
	}
	return ValidateOpenAIServiceTierResult(parseRawJSONView(body).Get("service_tier"))
}

// ValidateOpenAIServiceTierResult 校验入口已提取的字段，确保异常信息不持有完整请求体。
func ValidateOpenAIServiceTierResult(tierResult gjson.Result) (string, error) {
	if !tierResult.Exists() || tierResult.Type == gjson.Null {
		return "", nil
	}
	if tierResult.Type != gjson.String {
		return "", &ErrInvalidOpenAIServiceTier{Value: "<non-string>"}
	}
	raw := strings.TrimSpace(tierResult.String())
	if raw == "" {
		return "", &ErrInvalidOpenAIServiceTier{Value: raw}
	}
	norm := normalizedOpenAIServiceTierValue(raw)
	if norm == "" {
		return "", &ErrInvalidOpenAIServiceTier{Value: strings.Clone(boundInvalidOpenAIServiceTierValue(raw))}
	}
	return norm, nil
}

// OpenAIFastBlockedError 表示请求被 OpenAI Fast 策略的 block 动作拒绝。
type OpenAIFastBlockedError struct {
	Message string
}

func (e *OpenAIFastBlockedError) Error() string { return e.Message }

// evaluateOpenAIFastPolicy 返回指定账号、模型和 service_tier 应执行的动作及错误消息。
// 策略服务不可用或没有规则命中时返回 pass，调用方可安全地直接放行。
//
// 匹配规则：
//   - Scope 按账号类型过滤（all / oauth / apikey / bedrock）
//   - UserIDs 非空时按 API Key 所属的可信用户 ID 过滤
//   - ServiceTier 必须为空、all 或等于归一化后的 tier；missing 只匹配专用规则
//   - ModelWhitelist 将规则限制到指定模型，FallbackAction 处理未匹配模型
//   - 用户专属规则优先于全局规则，两组内部均保持配置顺序并首条命中
//
// 与 Claude BetaPolicy 的差异（保留首条匹配 short-circuit）：
//   - BetaPolicy 处理的是 anthropic-beta header 中的 token 集合，不同
//     规则可能针对不同 token，filter 需要累加成 set；block 则 first-match。
//   - OpenAI fast policy 操作的是单个字段 service_tier：filter 即删字段，
//     没有可累加的对象。一次请求只携带一个 service_tier，规则的 tier
//     维度天然互斥；同一 (scope, tier) 下若多条规则的 model whitelist
//     发生重叠，admin 可通过规则顺序明确意图。因此采用 first-match 而
//     非 BetaPolicy 那样的"block 覆盖 filter 覆盖 pass"语义。
func (s *OpenAIGatewayService) evaluateOpenAIFastPolicy(ctx context.Context, account *Account, model, serviceTier string) (action, errMsg string) {
	if s == nil || s.settingService == nil {
		return BetaPolicyActionPass, ""
	}
	tier := strings.ToLower(strings.TrimSpace(serviceTier))
	if tier == "" {
		return BetaPolicyActionPass, ""
	}
	settings := openAIFastPolicySettingsFromContext(ctx)
	if settings == nil {
		fetched, err := s.settingService.GetOpenAIFastPolicySettings(ctx)
		if err != nil || fetched == nil {
			return BetaPolicyActionPass, ""
		}
		settings = fetched
	}
	return evaluateOpenAIFastPolicyWithSettings(settings, openAIFastPolicyUserID(ctx), account, model, tier)
}

// evaluateOpenAIFastPolicyWithSettings 是策略求值的纯函数核心，让 WS 等长会话
// 只预取一次配置，避免每一帧都访问 settingService。
func evaluateOpenAIFastPolicyWithSettings(settings *OpenAIFastPolicySettings, userID int64, account *Account, model, tier string) (action, errMsg string) {
	if settings == nil {
		return BetaPolicyActionPass, ""
	}
	isOAuth := account != nil && account.IsOAuth()
	isBedrock := account != nil && account.IsBedrock()

	// 用户专属规则先于全局规则。规则组内仍按配置顺序首条命中，允许
	// 管理员为某位用户配置例外，而不被先出现的全局规则覆盖。
	for _, userScoped := range []bool{true, false} {
		for _, rule := range settings.Rules {
			if (len(rule.UserIDs) > 0) != userScoped || !openAIFastPolicyUserMatches(rule.UserIDs, userID) {
				continue
			}
			if !betaPolicyScopeMatches(rule.Scope, isOAuth, isBedrock) {
				continue
			}
			ruleTier := strings.ToLower(strings.TrimSpace(rule.ServiceTier))
			if tier == OpenAIFastTierMissing {
				// 旧 all 规则只处理显式档位，不能在升级后悄悄扩大到缺省请求。
				if ruleTier != OpenAIFastTierMissing {
					continue
				}
			} else if ruleTier != "" && ruleTier != OpenAIFastTierAny && ruleTier != tier {
				continue
			}
			eff := BetaPolicyRule{
				Action:               rule.Action,
				ErrorMessage:         rule.ErrorMessage,
				ModelWhitelist:       rule.ModelWhitelist,
				FallbackAction:       rule.FallbackAction,
				FallbackErrorMessage: rule.FallbackErrorMessage,
			}
			return resolveRuleAction(eff, model)
		}
	}
	return BetaPolicyActionPass, ""
}

// shouldForceOpenAIFastPriorityForMissingTier 仅接受管理员显式配置的缺省档位强制规则。
func (s *OpenAIGatewayService) shouldForceOpenAIFastPriorityForMissingTier(ctx context.Context, account *Account, model string) bool {
	if account == nil || !account.IsOpenAI() {
		return false
	}
	action, _ := s.evaluateOpenAIFastPolicy(ctx, account, model, OpenAIFastTierMissing)
	return action == OpenAIFastPolicyActionForcePriority
}

// openAIFastPolicyUserID 从可信请求上下文读取 API Key 所属用户 ID。
func openAIFastPolicyUserID(ctx context.Context) int64 {
	if ctx == nil {
		return 0
	}
	userID, _ := ctx.Value(ctxkey.UserID).(int64)
	if userID <= 0 {
		return 0
	}
	return userID
}

// openAIFastPolicyUserMatches 判断全局规则或指定用户规则是否匹配当前用户。
func openAIFastPolicyUserMatches(ruleUserIDs []int64, userID int64) bool {
	if len(ruleUserIDs) == 0 {
		return true
	}
	for _, ruleUserID := range ruleUserIDs {
		if ruleUserID == userID {
			return true
		}
	}
	return false
}

// openAIFastPolicyCtxKey 是 context 中预取的 OpenAIFastPolicySettings 缓存
// 键，仅用于 WebSocket 长会话内多帧复用同一份策略快照，避免每帧 DB 命中。
//
// Trade-off：策略变更不会影响当前 WS session（只影响新 session）。这是
// 有意为之 —— 对长会话来说，"策略一致性"比"立刻生效"更重要，且 Claude
// BetaPolicy 的 gin.Context 缓存也是同样取舍。需要 hot-reload 时管理员
// 可以通过踢断 session 强制刷新。
type openAIFastPolicyCtxKeyType struct{}

var openAIFastPolicyCtxKey = openAIFastPolicyCtxKeyType{}

// withOpenAIFastPolicyContext 将一份 settings 快照绑定到 context，供该 ctx
// 衍生 goroutine 中的 evaluateOpenAIFastPolicy 复用。
func withOpenAIFastPolicyContext(ctx context.Context, settings *OpenAIFastPolicySettings) context.Context {
	if ctx == nil || settings == nil {
		return ctx
	}
	return context.WithValue(ctx, openAIFastPolicyCtxKey, settings)
}

func openAIFastPolicySettingsFromContext(ctx context.Context) *OpenAIFastPolicySettings {
	if ctx == nil {
		return nil
	}
	if v, ok := ctx.Value(openAIFastPolicyCtxKey).(*OpenAIFastPolicySettings); ok {
		return v
	}
	return nil
}

// openAIFastModeDecision 描述最终应写入、删除或拒绝的 OpenAI Fast 决策。
type openAIFastModeDecision struct {
	Tier        string
	DeleteField bool
	Blocked     *OpenAIFastBlockedError
}

// openAIModelSupportsUltrafast 判断 OpenAI 是否为该模型提供 Ultrafast 档位
// （GPT-6 Astra、GPT-6.1 Sol、GPT-6.2 Sol/Astra）。
// 组级强制档位与 Ultrafast 计费共用此判定，避免出现被强制 Ultrafast 却按较低倍率计费的漂移。
func openAIModelSupportsUltrafast(model string) bool {
	normalized := normalizeKnownOpenAICodexModel(model)
	return isOpenAIGPT6AstraModel(normalized) || normalized == "gpt-6.1-sol" || isOpenAIGPT62Model(normalized)
}

// gpt62PlanIncludesUltrafast 判断 ChatGPT 订阅套餐是否包含 GPT-6.2 Ultrafast：
// Pro 只包含 GPT-6.2 Sol，Pro Max 两个型号都包含；其它套餐不包含。
// 套餐名与账号套餐选择器使用同一组别名（忽略大小写、空格、连字符与下划线）。
func gpt62PlanIncludesUltrafast(account *Account, base string) bool {
	if account == nil || !account.IsOpenAIOAuthLike() || (base != "gpt-6.2-sol" && base != "gpt-6.2-astra") {
		return false
	}
	plan := strings.Map(func(r rune) rune {
		switch r {
		case ' ', '-', '_':
			return -1
		}
		return r
	}, strings.ToLower(strings.TrimSpace(account.GetCredential("plan_type"))))
	switch plan {
	case "pro", "chatgptpro":
		return base == "gpt-6.2-sol"
	case "promax":
		return true
	default:
		return false
	}
}

// openAIGroupForcedServiceTier 返回可信分组上下文为该上游模型强制的 service_tier，未强制时返回空串。
// 仅信任认证链路注入的、已完整加载的分组上下文；复合分组在请求期会投影到 OpenAI 账号，因此同样适用。
// 两个开关独立，优先级为 Ultra Fast > Fast > 客户端：Ultra Fast 只作用于支持的模型，
// 其余模型在同时开启强制 Fast 时写 priority，否则跟随客户端。
func openAIGroupForcedServiceTier(ctx context.Context, account *Account, model string) string {
	if ctx == nil || account == nil || account.Platform != PlatformOpenAI {
		return ""
	}
	group, _ := ctx.Value(ctxkey.Group).(*Group)
	if !IsGroupContextValid(group) || !groupSupportsOpenAIFast(group.Platform) {
		return ""
	}
	if group.ForceOpenAIUltrafast && openAIModelSupportsUltrafast(model) {
		// GPT-6.2 的 API 支持不代表订阅账号有资格：订阅账号只在套餐包含时才强制 Ultrafast，
		// 否则继续走下方的强制 Fast 或跟随客户端。
		if base := openAIGPT62ModelID(model); base == "" || !account.IsOpenAIOAuthLike() || gpt62PlanIncludesUltrafast(account, base) {
			return OpenAIFastTierUltrafast
		}
	}
	if group.ForceOpenAIFast {
		return OpenAIFastTierPriority
	}
	return ""
}

// resolveOpenAIFastModeDecision 统一解析系统策略与单 Key 策略。
// 系统先裁决原始 tier；Key 改写后再裁决一次，避免 force_on 绕过系统 filter/block。
// @project-doc docs/interfaces/openai_upstream.md#openai_missing_tier_policy
func (s *OpenAIGatewayService) resolveOpenAIFastModeDecision(
	ctx context.Context,
	account *Account,
	model string,
	rawTier string,
	hasField bool,
) openAIFastModeDecision {
	normTier := normalizedOpenAIServiceTierValue(rawTier)
	if strings.TrimSpace(rawTier) == "" && s.shouldForceOpenAIFastPriorityForMissingTier(ctx, account, model) {
		// 缺省规则只形成候选档位，继续经过本地系统 filter/block 和 Key force_off。
		// 不把其他无效档位误当缺省；原有请求字段校验仍负责拒绝非法输入。
		normTier = OpenAIFastTierPriority
		hasField = true
	}
	if forcedTier := openAIGroupForcedServiceTier(ctx, account, model); forcedTier != "" {
		// 组级强制先形成 priority/ultrafast，再交给全局策略裁决；这样没有显式
		// service_tier 的请求也能覆盖，同时 ForceOff 仍可删除该字段。
		normTier = forcedTier
		hasField = true
	}
	applySystemAction := func(tier string) (openAIFastModeDecision, bool) {
		action, errMsg := s.evaluateOpenAIFastPolicy(ctx, account, model, tier)
		switch action {
		case BetaPolicyActionBlock:
			if errMsg == "" {
				errMsg = fmt.Sprintf("openai service_tier=%s is not allowed for model %s", tier, model)
			}
			return openAIFastModeDecision{Blocked: &OpenAIFastBlockedError{Message: errMsg}}, true
		case BetaPolicyActionFilter:
			return openAIFastModeDecision{DeleteField: true}, true
		case OpenAIFastPolicyActionForcePriority:
			return openAIFastModeDecision{Tier: OpenAIFastTierPriority}, true
		default:
			return openAIFastModeDecision{}, false
		}
	}

	// 原始请求已命中的非 pass 系统动作直接生效，Key 策略不能覆盖。
	if normTier != "" {
		if decision, handled := applySystemAction(normTier); handled {
			return decision
		}
	}

	candidateTier := normTier
	policy := apiKeyFastModePolicyFromContext(ctx)
	keyPolicyApplicable := false
	switch policy {
	case APIKeyFastModePolicyForceOn:
		keyPolicyApplicable = s.openAIAPIKeyFastModeForceOnSupported(ctx, account, model)
	case APIKeyFastModePolicyForceOff:
		// 强制关闭只净化真正代表 Fast 的 priority，不依赖定价文件中的能力标记。
		keyPolicyApplicable = account != nil && account.IsOpenAI()
	}
	candidateChanged := false
	if keyPolicyApplicable {
		switch policy {
		case APIKeyFastModePolicyForceOn:
			candidateTier = OpenAIFastTierPriority
		case APIKeyFastModePolicyForceOff:
			// flex 是低优先级模式，auto/default/scale 也是官方合法 tier，均需保留。
			if normTier == OpenAIFastTierPriority {
				candidateTier = ""
			}
		}
		candidateChanged = candidateTier != normTier
	}

	// Key 注入或改写出的 tier 必须重新接受系统策略裁决。
	if candidateTier != "" {
		if candidateChanged {
			if decision, handled := applySystemAction(candidateTier); handled {
				return decision
			}
		}
		return openAIFastModeDecision{Tier: candidateTier}
	}
	if policy == APIKeyFastModePolicyForceOff && keyPolicyApplicable && normTier == OpenAIFastTierPriority {
		return openAIFastModeDecision{DeleteField: hasField}
	}
	return openAIFastModeDecision{}
}

// applyOpenAIFastPolicyToBody 对原始请求体应用系统策略和单 Key Fast 策略。
//
// Rationale for normalize-on-pass: chat-completions / messages 入口在调用本
// 函数之前已经通过 normalizeResponsesBodyServiceTier 把 service_tier 归一化
// 到了上游可识别值；passthrough（OpenAI 自动透传） / native /responses 等
// 入口没有这一前置步骤，pass 路径下若不在此处归一化，"fast" 就会被原样
// 透传到 OpenAI 上游导致 400/拒绝。把归一化收敛到本函数，所有入口行为一致。
func (s *OpenAIGatewayService) applyOpenAIFastPolicyToBody(ctx context.Context, account *Account, model string, body []byte) ([]byte, error) {
	if len(body) == 0 {
		return body, nil
	}
	tierResult := gjson.GetBytes(body, "service_tier")
	decision := s.resolveOpenAIFastModeDecision(ctx, account, model, tierResult.String(), tierResult.Exists())
	if decision.Blocked != nil {
		return body, decision.Blocked
	}
	if decision.DeleteField {
		trimmed, err := sjson.DeleteBytes(body, "service_tier")
		if err != nil {
			return body, fmt.Errorf("strip service_tier from body: %w", err)
		}
		return trimmed, nil
	}
	if decision.Tier != "" && (!tierResult.Exists() || decision.Tier != tierResult.String()) {
		updated, err := sjson.SetBytes(body, "service_tier", decision.Tier)
		if err != nil {
			return body, fmt.Errorf("apply service_tier to body: %w", err)
		}
		return updated, nil
	}
	return body, nil
}

// writeOpenAIFastPolicyBlockedResponse writes a 403 JSON response for a
// request blocked by the OpenAI fast policy.
func writeOpenAIFastPolicyBlockedResponse(c *gin.Context, err *OpenAIFastBlockedError) {
	if c == nil || err == nil {
		return
	}
	MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
	// body-signal compact 心跳可能已把响应头提交为 200（长排队后才进入
	// Forward），此时以 response.failed 终止事件回传；未提交时先停拍再写
	// JSON，保持原状态码语义（#3887）。
	if StopOpenAICompactSSEKeepaliveCommitted(c) {
		writeOpenAICompactSSEFailureMessage(c, http.StatusForbidden, "permission_error", err.Message)
		return
	}
	c.JSON(http.StatusForbidden, gin.H{
		"error": gin.H{
			"type":    "permission_error",
			"message": err.Message,
		},
	})
}

// applyOpenAIFastPolicyToWSResponseCreate 针对单个 client -> upstream WebSocket
// 帧评估 OpenAI fast policy，该帧的顶层 "type" 必须是 "response.create"。
// 该函数镜像 HTTP 侧 applyOpenAIFastPolicyToBody 的契约，但作用于
// Realtime/Responses WS payload：
//
//   - pass：保留 service_tier，并将 "fast" 等别名归一化为 "priority"
//   - filter：返回删除顶层 service_tier 的副本
//   - force_priority：保留 service_tier，并将其强制改写为 "priority"
//   - block：返回 (frame, *OpenAIFastBlockedError)
//
// 所有帧先校验 Ultra；只有 "type" 字段严格等于 "response.create" 的帧
// 会继续执行 fast policy 检查或修改。其它帧类型（包括空字符串）
// 在通过 Ultra 校验后原样透传。OpenAI Realtime client-event 规范要求设置
// "type"，因此空 type 被视为畸形帧，本层不拦截，由上游负责拒绝。
//
// service_tier 位于 response.create 顶层，与 Responses HTTP body 形态一致
// （参见 openai_gateway_chat_completions.go:304、extractOpenAIServiceTierFromBody
// 以及 openai_ws_forwarder_ingress_session_test.go:402 的测试样例）。因此这里只需
// 检查或剥离顶层字段；当前 schema 没有嵌套形式。
//
// 调用方负责传入用于上游请求的 model；该 helper 不会重新推导。
func (s *OpenAIGatewayService) applyOpenAIFastPolicyToWSResponseCreate(
	ctx context.Context,
	account *Account,
	model string,
	frame []byte,
) ([]byte, *OpenAIFastBlockedError, error) {
	if len(frame) == 0 {
		return frame, nil, nil
	}
	if !gjson.ValidBytes(frame) {
		return frame, nil, nil
	}
	// WS 会话允许逐帧切换参数，因此每个客户端帧都必须在上游转发前拒绝 Ultra。
	if err := validateOpenAIReasoningEffort(frame, model); err != nil {
		return frame, nil, err
	}
	frameType := strings.TrimSpace(gjson.GetBytes(frame, "type").String())
	// Strict match: only response.create is policy-checked. Empty / other
	// types pass through untouched so we never accidentally strip fields
	// from response.cancel, conversation.item.create, or any future
	// client-event the spec adds. The Realtime spec requires "type" on
	// every client event, so an empty type is malformed input — let the
	// upstream reject it rather than guessing at our layer.
	if frameType != "response.create" {
		return frame, nil, nil
	}
	normalized63, err63 := prepareGPT63Body(ctx, frame, model)
	if err63 != nil {
		return frame, nil, err63
	}
	frame = normalized63
	tierResult := gjson.GetBytes(frame, "service_tier")
	decision := s.resolveOpenAIFastModeDecision(ctx, account, model, tierResult.String(), tierResult.Exists())
	if decision.Blocked != nil {
		return frame, decision.Blocked, nil
	}
	if decision.DeleteField {
		trimmed, err := sjson.DeleteBytes(frame, "service_tier")
		if err != nil {
			return frame, nil, fmt.Errorf("strip service_tier from ws frame: %w", err)
		}
		return trimmed, nil, nil
	}
	if decision.Tier != "" && (!tierResult.Exists() || decision.Tier != tierResult.String()) {
		updated, err := sjson.SetBytes(frame, "service_tier", decision.Tier)
		if err != nil {
			return frame, nil, fmt.Errorf("apply service_tier in ws frame: %w", err)
		}
		return updated, nil, nil
	}
	return frame, nil, nil
}

// newOpenAIFastPolicyWSEventID returns a Realtime-style event_id for a
// server-emitted error event. Matches the loose "evt_<rand>" convention used
// by upstream Realtime servers; the exact value is not load-bearing and is
// only required for client-side log correlation. We reuse the existing
// google/uuid dependency rather than pulling a new one.
func newOpenAIFastPolicyWSEventID() string {
	id, err := uuid.NewRandom()
	if err != nil {
		// Extremely unlikely; fall back to a fixed prefix so the field is
		// still non-empty and the schema stays self-consistent.
		return "evt_openai_fast_policy"
	}
	// Strip dashes so it visually matches "evt_<hex>" rather than UUID v4
	// canonical form, mirroring what real Realtime traces look like.
	return "evt_" + strings.ReplaceAll(id.String(), "-", "")
}

// buildOpenAIFastPolicyBlockedWSEvent renders an OpenAI Realtime/Responses
// style "error" event payload for a request blocked by the OpenAI fast
// policy. The shape mirrors Realtime error events as observed in upstream
// traces and per the spec's server "error" event:
//
//	{
//	  "event_id": "evt_<random>",
//	  "type": "error",
//	  "error": {
//	    "type": "invalid_request_error",
//	    "code": "policy_violation",
//	    "message": "..."
//	  }
//	}
//
// event_id lets clients correlate the rejection in their logs; "code" gives
// programmatic clients a stable identifier (HTTP-side equivalent is the
// 403 permission_error JSON body).
func buildOpenAIFastPolicyBlockedWSEvent(err *OpenAIFastBlockedError) []byte {
	if err == nil {
		return nil
	}
	eventID := newOpenAIFastPolicyWSEventID()
	payload, mErr := json.Marshal(map[string]any{
		"event_id": eventID,
		"type":     "error",
		"error": map[string]any{
			"type":    "invalid_request_error",
			"code":    "policy_violation",
			"message": err.Message,
		},
	})
	if mErr != nil {
		// Fallback to a minimal hand-rolled payload; Marshal of the literal
		// shape above should never fail in practice.
		return []byte(`{"event_id":"` + eventID + `","type":"error","error":{"type":"invalid_request_error","code":"policy_violation","message":"openai fast policy blocked this request"}}`)
	}
	return payload
}

func openAIRequestBodyMayContainImageInput(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	root := parseRawJSONView(body)
	input := root.Get("input")
	messages := root.Get("messages.#-1")
	return openAIJSONValueMayContainImageInput(input) || openAIJSONValueMayContainImageInput(messages)
}

func openAIJSONValueMayContainImageInput(value gjson.Result) bool {
	if !value.Exists() {
		return false
	}
	if value.IsArray() {
		found := false
		value.ForEach(func(_, item gjson.Result) bool {
			if openAIJSONValueMayContainImageInput(item) {
				found = true
				return false
			}
			return true
		})
		return found
	}
	if value.IsObject() {
		if strings.TrimSpace(value.Get("type").String()) == "input_image" || value.Get("image_url").Exists() {
			return true
		}
		return openAIJSONValueMayContainImageInput(value.Get("content"))
	}
	return false
}

var openAIBase64PrefixBytes = []byte("base64,")

func openAIRequestBodyMayContainEmptyBase64InputImage(body []byte) bool {
	if len(body) == 0 || !openAIRequestBodyMayContainEmptyBase64DataURI(body) || !openAIRequestBodyMayContainInputImageToken(body) {
		return false
	}
	input := parseRawJSONView(body).Get("input")
	if !input.Exists() {
		return false
	}
	return openAIJSONValueMayContainEmptyBase64InputImage(input)
}

// openAIRequestBodyMayContainEmptyBase64DataURI 检查请求体是否存在可能解码为空 base64 data URI 的候选片段。
// 非空 base64 图片在 "base64," 后紧跟 ASCII base64 字符，单字节即可跳过；
// 仅当存在 \u 平面 ASCII 转义、或某个 "base64," 后紧跟纯空白/转义并以引号结束时返回 true。
func openAIRequestBodyMayContainEmptyBase64DataURI(body []byte) bool {
	if JSONMayEscapePlainASCII(body) {
		return true
	}
	rest := body
	for {
		idx := bytes.Index(rest, openAIBase64PrefixBytes)
		if idx < 0 {
			return false
		}
		i := idx + len(openAIBase64PrefixBytes)
		for i < len(rest) {
			b := rest[i]
			switch b {
			case '"':
				return true
			case ' ', '\t', '\n', '\r':
				i++
			case '\\':
				if i+1 >= len(rest) {
					return true
				}
				switch rest[i+1] {
				case 't', 'n', 'r', 'f', 'u':
					// 可能是转义空白（如 \n/\t/\u0020/\u3000），继续或保守放行
					if rest[i+1] == 'u' {
						return true
					}
					i += 2
				default:
					// 非空白转义（如 \/），不为空
					goto nextMatch
				}
			default:
				if b >= 0x80 {
					// 可能是多字节 Unicode 空白，保守交由结构扫描判定
					return true
				}
				goto nextMatch
			}
		}
		if i >= len(rest) {
			return true
		}
	nextMatch:
		rest = rest[idx+len(openAIBase64PrefixBytes):]
	}
}

func openAIRequestBodyMayContainInputImageToken(body []byte) bool {
	if bytes.Contains(body, []byte("input_image")) {
		return true
	}
	// JSON 字符串任意字符都可能被 unicode escape；只有能拼出可见 ASCII 字符的 \u
	// 才可能藏住 input_image，此时交给 gjson 解码后的结构扫描兜底。
	return JSONMayEscapePlainASCII(body)
}

func openAIJSONValueMayContainEmptyBase64InputImage(value gjson.Result) bool {
	if !value.Exists() {
		return false
	}
	if value.IsArray() {
		found := false
		value.ForEach(func(_, item gjson.Result) bool {
			if openAIJSONValueMayContainEmptyBase64InputImage(item) {
				found = true
				return false
			}
			return true
		})
		return found
	}
	if value.IsObject() {
		var (
			itemType     string
			imageURL     string
			content      gjson.Result
			seenType     bool
			seenImageURL bool
			seenContent  bool
		)
		value.ForEach(func(key, v gjson.Result) bool {
			switch key.Str {
			case "type":
				if !seenType {
					seenType = true
					itemType = strings.TrimSpace(v.String())
				}
			case "image_url":
				if !seenImageURL {
					seenImageURL = true
					imageURL = v.String()
				}
			case "content":
				if !seenContent {
					seenContent = true
					content = v
				}
			}
			return !seenType || !seenImageURL || !seenContent
		})
		if itemType == "input_image" && isEmptyBase64DataURI(imageURL) {
			return true
		}
		if seenContent {
			return openAIJSONValueMayContainEmptyBase64InputImage(content)
		}
		return false
	}
	return false
}

func sanitizeEmptyBase64InputImagesInOpenAIBody(body []byte) ([]byte, bool, error) {
	if !openAIRequestBodyMayContainEmptyBase64InputImage(body) {
		return body, false, nil
	}

	var reqBody map[string]any
	if err := json.Unmarshal(body, &reqBody); err != nil {
		return body, false, fmt.Errorf("sanitize request body: %w", err)
	}
	if !sanitizeEmptyBase64InputImagesInOpenAIRequestBodyMap(reqBody) {
		return body, false, nil
	}
	normalized, err := marshalOpenAIUpstreamJSON(reqBody)
	if err != nil {
		return body, false, fmt.Errorf("serialize sanitized request body: %w", err)
	}
	return normalized, true, nil
}

func sanitizeEmptyBase64InputImagesInOpenAIRequestBodyMap(reqBody map[string]any) bool {
	if reqBody == nil {
		return false
	}
	input, ok := reqBody["input"]
	if !ok {
		return false
	}
	normalizedInput, changed := sanitizeEmptyBase64InputImagesInOpenAIInput(input)
	if !changed {
		return false
	}
	reqBody["input"] = normalizedInput
	return true
}

func sanitizeEmptyBase64InputImagesInOpenAIInput(input any) (any, bool) {
	items, ok := input.([]any)
	if !ok {
		return input, false
	}

	normalizedItems := make([]any, 0, len(items))
	changed := false
	for _, item := range items {
		itemMap, ok := item.(map[string]any)
		if !ok {
			normalizedItems = append(normalizedItems, item)
			continue
		}
		if shouldDropEmptyBase64InputImagePart(itemMap) {
			changed = true
			continue
		}
		content, ok := itemMap["content"]
		if !ok {
			normalizedItems = append(normalizedItems, itemMap)
			continue
		}
		parts, ok := content.([]any)
		if !ok {
			normalizedItems = append(normalizedItems, itemMap)
			continue
		}

		normalizedParts := make([]any, 0, len(parts))
		itemChanged := false
		for _, part := range parts {
			if shouldDropEmptyBase64InputImagePart(part) {
				changed = true
				itemChanged = true
				continue
			}
			normalizedParts = append(normalizedParts, part)
		}
		if itemChanged {
			if len(normalizedParts) == 0 {
				continue
			}
			itemMap["content"] = normalizedParts
		}
		normalizedItems = append(normalizedItems, itemMap)
	}
	if !changed {
		return input, false
	}
	return normalizedItems, true
}

func shouldDropEmptyBase64InputImagePart(part any) bool {
	partMap, ok := part.(map[string]any)
	if !ok {
		return false
	}
	typeValue, _ := partMap["type"].(string)
	if strings.TrimSpace(typeValue) != "input_image" {
		return false
	}
	imageURL, _ := partMap["image_url"].(string)
	return isEmptyBase64DataURI(imageURL)
}

func isEmptyBase64DataURI(raw string) bool {
	if !strings.HasPrefix(raw, "data:") {
		return false
	}
	rest := strings.TrimPrefix(raw, "data:")
	semicolonIdx := strings.Index(rest, ";")
	if semicolonIdx < 0 {
		return false
	}
	rest = rest[semicolonIdx+1:]
	if !strings.HasPrefix(rest, "base64,") {
		return false
	}
	payload := strings.TrimPrefix(rest, "base64,")
	for i := 0; i < len(payload); {
		if b := payload[i]; b < 0x80 {
			if b != ' ' && b != '\t' && b != '\n' && b != '\r' && b != '\v' && b != '\f' {
				return false
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(payload[i:])
		if !unicode.IsSpace(r) {
			return false
		}
		i += size
	}
	return true
}

func getOpenAIRequestBodyMap(_ *gin.Context, body []byte) (map[string]any, error) {
	var reqBody map[string]any
	if err := decodeOpenAIJSONUseNumber(body, &reqBody); err != nil {
		return nil, fmt.Errorf("parse request: %w", err)
	}
	return reqBody, nil
}

// extractOpenAIReasoningEffort 的模型候选语义同 extractOpenAIReasoningEffortFromBody。
func extractOpenAIReasoningEffort(reqBody map[string]any, modelCandidates ...string) *string {
	if value, present := getOpenAIReasoningEffortFromReqBody(reqBody); present {
		if value == "" {
			return nil
		}
		return &value
	}

	value := deriveOpenAIReasoningEffortFromModelCandidates(modelCandidates)
	if value == "" {
		return nil
	}
	return &value
}

// CanonicalRequestedReasoningEffortFromReqBody 是 map 形态请求体的同等入口。
func CanonicalRequestedReasoningEffortFromReqBody(reqBody map[string]any, modelCandidates ...string) *string {
	if reqBody == nil {
		return CanonicalRequestedReasoningEffort(nil, modelCandidates...)
	}
	raw := ""
	if reasoning, ok := reqBody["reasoning"].(map[string]any); ok {
		if effort, ok := reasoning["effort"].(string); ok {
			raw = strings.TrimSpace(effort)
		}
	}
	if raw == "" {
		if effort, ok := reqBody["reasoning_effort"].(string); ok {
			raw = strings.TrimSpace(effort)
		}
	}
	if raw == "" {
		if outputConfig, ok := reqBody["output_config"].(map[string]any); ok {
			if effort, ok := outputConfig["effort"].(string); ok {
				raw = strings.TrimSpace(effort)
			}
		}
	}
	if latest := latestResponsesInputEffortFromMap(reqBody); latest != "" {
		raw = latest
	}
	if raw != "" {
		canonical := normalizeRequestedOpenAIReasoningEffort(raw)
		if canonical == "" {
			return nil
		}
		return &canonical
	}
	return CanonicalRequestedReasoningEffort(nil, modelCandidates...)
}

func normalizeOpenAIReasoningEffort(raw string) string {
	value := strings.ToLower(strings.TrimSpace(raw))
	if value == "" {
		return ""
	}

	// 兼容客户端常见的 x-high / x_high / x high 写法。
	value = strings.NewReplacer("-", "", "_", "", " ", "").Replace(value)

	switch value {
	case "none", "minimal", "low", "medium", "high":
		return value
	case "xhigh", "extrahigh":
		return "xhigh"
	case "max":
		return value
	default:
		// 只记录已知档位，避免未知客户端字段污染使用记录。
		return ""
	}
}
