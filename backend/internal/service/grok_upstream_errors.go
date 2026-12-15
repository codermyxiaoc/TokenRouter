package service

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// isGrokContentPolicyRejection 识别 xAI 针对单次请求的内容安全拒绝。
// 这类失败由提示词或媒体内容引起，切换 OAuth 账号无法改变结果，反而会错误消耗账号池。
// 匹配条件必须保持严格：账号权益或封禁消息也可能提到策略，但仍应走正常的账号故障转移路径。
func isGrokContentPolicyRejection(statusCode int, responseBody []byte) bool {
	if statusCode != http.StatusForbidden || len(responseBody) == 0 {
		return false
	}
	if grokAccountAccessMessage(string(responseBody)) {
		return false
	}

	var payload any
	if json.Unmarshal(responseBody, &payload) == nil {
		if grokStructuredAccountAccessMarker(payload) {
			return false
		}
		if grokStructuredContentPolicyMarker(payload) {
			return true
		}
	}

	return grokContentPolicyMessage(string(responseBody))
}

func grokStructuredAccountAccessMarker(value any) bool {
	switch node := value.(type) {
	case map[string]any:
		for key, child := range node {
			normalizedKey := normalizeGrokErrorMarker(key)
			switch normalizedKey {
			case "code", "error_code", "type", "category", "reason":
				if marker, ok := child.(string); ok && isGrokAccountAccessCode(marker) {
					return true
				}
			}
			if grokStructuredAccountAccessMarker(child) {
				return true
			}
		}
	case []any:
		for _, child := range node {
			if grokStructuredAccountAccessMarker(child) {
				return true
			}
		}
	}
	return false
}

func grokStructuredContentPolicyMarker(value any) bool {
	switch node := value.(type) {
	case map[string]any:
		for key, child := range node {
			normalizedKey := normalizeGrokErrorMarker(key)
			switch normalizedKey {
			case "code", "error_code", "type", "category", "reason":
				if marker, ok := child.(string); ok && isGrokContentPolicyCode(marker) {
					return true
				}
			}
			if grokStructuredContentPolicyMarker(child) {
				return true
			}
		}
	case []any:
		for _, child := range node {
			if grokStructuredContentPolicyMarker(child) {
				return true
			}
		}
	}
	return false
}

func normalizeGrokErrorMarker(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.ReplaceAll(value, "-", "_")
	value = strings.ReplaceAll(value, " ", "_")
	return value
}

func isGrokContentPolicyCode(value string) bool {
	switch normalizeGrokErrorMarker(value) {
	case "content_filter",
		"content_policy",
		"content_policy_violation",
		"content_moderation",
		"cyber_policy",
		"new_sensitive":
		return true
	default:
		return false
	}
}

func isGrokAccountAccessCode(value string) bool {
	switch normalizeGrokErrorMarker(value) {
	case "account_suspended",
		"account_disabled",
		"user_suspended",
		"user_disabled",
		"subscription_required",
		"entitlement_required",
		"not_entitled",
		"plan_required":
		// permission-denied 同时用于权益拒绝和请求级安全拦截，交由错误消息进一步判断。
		return true
	default:
		return false
	}
}

func grokAccountAccessMessage(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	for _, phrase := range []string{
		"account suspended",
		"account has been suspended",
		"account disabled",
		"account has been disabled",
		"user suspended",
		"user has been suspended",
		"subscription required",
		"entitlement required",
		"not entitled",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

func grokContentPolicyMessage(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	if lower == "" {
		return false
	}

	// xAI 媒体安全响应会使用这些明确短语，不会与普通账号策略或权益消息混淆。
	for _, phrase := range []string{
		"the moderation feature is not available",
		"image is sensitive",
		"text is sensitive",
		"prohibited content",
		"forbidden content",
		"content policy violation",
		"content policy rejection",
		"content policy rejected",
		"content moderation rejection",
		"content moderation rejected",
		"content moderation blocked",
		"request blocked by content moderation",
		"request rejected by content moderation",
		"request blocked by policy",
		"request rejected by policy",
		"request violates policy",
		"prompt violates content policy",
		"prompt violates policy",
		"input violates content policy",
		"input violates policy",
		"violates usage guidelines",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}

	return false
}

func grokContentPolicyClientMessage(responseBody []byte) string {
	message := sanitizeUpstreamErrorMessage(strings.TrimSpace(grokUpstreamErrorMessage(responseBody)))
	if message == "" {
		return "Request blocked by upstream content policy"
	}
	return message
}

// shouldFailoverGrokUpstreamError 在状态码之外结合响应体判断是否故障转移。
// Grok 内容拒绝必须留在当前账号并返回调用方，不能继续消耗账号池。
func (s *OpenAIGatewayService) shouldFailoverGrokUpstreamError(statusCode int, responseBody []byte) bool {
	if isGrokContentPolicyRejection(statusCode, responseBody) {
		return false
	}
	// A 422 emitted by xAI's ModelInput decoder is account/runtime compatibility,
	// not quota exhaustion. Another account may run a different upstream build,
	// so fail over without applying an account cooldown.
	if isGrokDecoderCompatibilityError(statusCode, responseBody) {
		return true
	}
	// xAI 某些兼容端点用 405 表示当前账号不支持该接口；切换账号后仍可能
	// 命中另一种能力配置，因此不能沿用 OpenAI 通用状态码集合将其留在原账号。
	if statusCode == http.StatusMethodNotAllowed {
		return true
	}
	decision := classifyGrokUpstreamFailure(statusCode, responseBody, "")
	switch decision.Class {
	case GrokFailureFreeUsage, GrokFailureEmptyUpstream, GrokFailureBilling, GrokFailureModelCapacity, GrokFailureCompatibility:
		return decision.ShouldFailover
	}
	return s.shouldFailoverUpstreamError(statusCode)
}

func isGrokDecoderCompatibilityError(statusCode int, responseBody []byte) bool {
	if statusCode != http.StatusUnprocessableEntity || len(responseBody) == 0 {
		return false
	}
	for _, candidate := range grokStructuredErrorMessageCandidates(responseBody) {
		message := strings.ToLower(candidate)
		decoderSignal := strings.Contains(message, "untagged enum") ||
			strings.Contains(message, "decode") ||
			strings.Contains(message, "deserialize") ||
			strings.Contains(message, "deserializ") ||
			strings.Contains(message, "decoder")
		inputSignal := strings.Contains(message, "modelinput") ||
			strings.Contains(message, "model input") ||
			strings.Contains(message, "input[") ||
			strings.Contains(message, "input.")
		messageContentSignal := (strings.Contains(message, "messages[") ||
			strings.Contains(message, "messages.")) &&
			strings.Contains(message, "content") &&
			strings.Contains(message, "did not match any variant")
		if decoderSignal && (inputSignal || messageContentSignal) {
			return true
		}
	}
	return false
}

func grokStructuredErrorMessageCandidates(body []byte) []string {
	candidates := make([]string, 0, 6)
	appendCandidate := func(result gjson.Result) {
		if !result.Exists() {
			return
		}
		value := strings.TrimSpace(result.String())
		if value != "" {
			candidates = append(candidates, value)
		}
	}
	appendCandidate(gjson.GetBytes(body, "error.message"))
	appendCandidate(gjson.GetBytes(body, "error.error"))
	errorNode := gjson.GetBytes(body, "error")
	if errorNode.Type == gjson.String {
		appendCandidate(errorNode)
	}
	appendCandidate(gjson.GetBytes(body, "message"))
	appendCandidate(gjson.GetBytes(body, "detail"))
	if !json.Valid(body) {
		if plaintext := strings.TrimSpace(string(body)); plaintext != "" {
			candidates = append(candidates, plaintext)
		}
	}
	return candidates
}

// applyGrokForbiddenPolicy applies an administrator's existing temporary
// unschedulable rules to a non-content 403. It reports true only when a rule
// matched; unmatched responses retain the legacy entitlement cooldown.
func (s *OpenAIGatewayService) applyGrokForbiddenPolicy(ctx context.Context, account *Account, responseBody []byte) bool {
	if account == nil || !account.IsTempUnschedulableEnabled() {
		return false
	}

	matches := matchTempUnschedulableRules(account, http.StatusForbidden, responseBody)
	if len(matches) == 0 {
		return false
	}

	match := matches[0]
	// 存储库可用时复用中心策略实现，以保持既有原因和缓存格式并避免重复写入。
	if s != nil && s.rateLimitService != nil && s.rateLimitService.accountRepo != nil {
		stateCtx, cancel := openAIAccountStateContext(ctx)
		handled := s.rateLimitService.tryTempUnschedulable(
			stateCtx,
			account,
			http.StatusForbidden,
			responseBody,
		)
		cancel()
		if handled {
			return true
		}
	}

	// 服务未完整构造时（例如单元测试网关）仍遵循配置时长，不能静默回退到 30 分钟。
	cooldown := time.Duration(match.rule.DurationMinutes) * time.Minute
	if cooldown > 0 {
		s.tempUnscheduleGrok(ctx, account, cooldown, "grok configured forbidden rule")
	}
	return true
}

// grokContextLengthExceededMarker 是 xAI 超过上下文窗口的明确标识，普通 invalid-argument 不代表输入过长。
const grokContextLengthExceededMarker = "[input_too_large]"

const grokContextLengthExceededMessage = "The prompt is too long for this model's context window"

// grokContextWindowHeader 将上游声明的上下文上限传给客户端，用于压缩历史后重试。
const grokContextWindowHeader = "X-Grok-Context-Window"

var reGrokContextWindowTokens = regexp.MustCompile(`\((\d+)\s+tokens\s*>\s*(\d+)\s+tokens\)`)

// grokContextLengthExceeded 描述明确的上下文过长拒绝，未知窗口大小为零。
type grokContextLengthExceeded struct {
	Message string
	Window  int64
}

// detectGrokContextLengthExceeded 只识别上游明确的输入过长错误，缺少可信计数时不推测具体数值。
func detectGrokContextLengthExceeded(statusCode int, body []byte) (grokContextLengthExceeded, bool) {
	if statusCode != http.StatusBadRequest || len(body) == 0 {
		return grokContextLengthExceeded{}, false
	}
	for _, candidate := range grokStructuredErrorMessageCandidates(body) {
		if !strings.Contains(strings.ToLower(candidate), grokContextLengthExceededMarker) {
			continue
		}
		result := grokContextLengthExceeded{Message: grokContextLengthExceededMessage}
		if m := reGrokContextWindowTokens.FindStringSubmatch(candidate); len(m) == 3 {
			actual, errA := strconv.ParseInt(m[1], 10, 64)
			limit, errB := strconv.ParseInt(m[2], 10, 64)
			if errA == nil && errB == nil && limit > 0 {
				result.Message += " (" + strconv.FormatInt(actual, 10) + " tokens > " + strconv.FormatInt(limit, 10) + " tokens)"
				result.Window = limit
			}
		}
		return result, true
	}
	return grokContextLengthExceeded{}, false
}

// grokContextWindowForClient 优先使用上游响应头，再使用错误正文中的上限，缺少正整数时不输出响应头。
func grokContextWindowForClient(upstreamHeaders http.Header, statedWindow int64) int64 {
	if upstreamHeaders != nil {
		if raw := strings.TrimSpace(upstreamHeaders.Get(grokContextWindowHeader)); raw != "" {
			if window, err := strconv.ParseInt(raw, 10, 64); err == nil && window > 0 {
				return window
			}
		}
	}
	if statedWindow > 0 {
		return statedWindow
	}
	return 0
}

// grokUpstreamErrorMessage 在共享提取器基础上补充 xAI 扁平错误体 {"code":"...","error":"..."}。
// 只供 Grok 使用：共享的 extractUpstreamErrorMessage 驱动所有平台的故障转移、模型不存在冷却与
// 账号禁用判定，不能随 xAI 格式变化。非字符串的 error 值不透出，避免泄露未知对象。
func grokUpstreamErrorMessage(body []byte) string {
	if message := extractUpstreamErrorMessage(body); strings.TrimSpace(message) != "" {
		return message
	}
	if errValue := gjson.GetBytes(body, "error"); errValue.Type == gjson.String {
		return errValue.String()
	}
	return ""
}

// grokUpstreamErrorCode 在共享提取器基础上补充 xAI 顶层 code，嵌套的 error.code 仍优先。
// 同样只供 Grok 使用：顶层 code 若进入共享提取器，会让 {"object":"error","message":"model not found","code":400}
// 这类 OpenAI 兼容错误体绕过模型不存在故障转移。
func grokUpstreamErrorCode(body []byte) string {
	if code := strings.TrimSpace(extractUpstreamErrorCode(body)); code != "" {
		return code
	}
	if code := gjson.GetBytes(body, "code"); code.Type == gjson.String || code.Type == gjson.Number {
		return strings.TrimSpace(code.String())
	}
	return ""
}

// applyGrokImagesUpstreamErrorFields 用 Grok 专用提取器补齐图片错误的消息与错误码；
// 共享构造已读到消息或错误码时保持原值，只在其缺失时使用 xAI 扁平字段。
func applyGrokImagesUpstreamErrorFields(upstreamErr *OpenAIImagesUpstreamError, body []byte) {
	if upstreamErr == nil {
		return
	}
	if strings.TrimSpace(extractUpstreamErrorMessage(body)) == "" {
		if message := sanitizeUpstreamErrorMessage(strings.TrimSpace(grokUpstreamErrorMessage(body))); message != "" {
			upstreamErr.Message = message
		}
	}
	if strings.TrimSpace(upstreamErr.Code) == "" {
		if code := sanitizeUpstreamErrorMessage(strings.TrimSpace(grokUpstreamErrorCode(body))); code != "" {
			upstreamErr.Code = code
		}
	}
}
