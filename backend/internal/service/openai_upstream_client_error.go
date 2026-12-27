package service

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// openAIUpstreamClientErrorFallbackType 是上游未返回 error.type 时的兜底类型。
const openAIUpstreamClientErrorFallbackType = "invalid_request_error"

// openAIUpstreamClientErrorFallbackMessage 是上游未返回可用消息时的兜底文案。
const openAIUpstreamClientErrorFallbackMessage = "Upstream rejected the request"

// isOpenAIDeterministicClientError 判断错误是否为不可通过换号或重试恢复的客户端请求错误。
// fork 的普通账号与池模式使用不同故障转移规则，因此必须同时检查既有分类结果。
func isOpenAIDeterministicClientError(statusCode int, shouldFailover bool) bool {
	return statusCode == http.StatusBadRequest && !shouldFailover
}

// writeOpenAIUpstreamClientError 以 OpenAI 错误信封回写确定性客户端错误。
// message 已由调用方完成身份脱敏和敏感查询参数清洗；这里只保留诊断必需字段，
// 不直接透传上游完整正文，避免把扩展字段或内部调试信息暴露给客户端。
// writeOpenAIContextLengthExceededError 将上下文过长错误按 Responses 协议返回，以便客户端压缩历史。
func writeOpenAIContextLengthExceededError(c *gin.Context, statusCode int, message string) {
	if isOpenAISSEStreamCommitted(c) {
		writeOpenAICompactSSERequestScopedFailureEvent(c, statusCode, "invalid_request_error", "context_length_exceeded", message)
		return
	}
	c.JSON(statusCode, gin.H{
		"error": gin.H{
			"type":    "invalid_request_error",
			"code":    "context_length_exceeded",
			"message": message,
		},
	})
}

func writeOpenAIUpstreamClientError(c *gin.Context, statusCode int, body []byte, upstreamMsg string) {
	errType := strings.TrimSpace(gjson.GetBytes(body, "error.type").String())
	if errType == "" {
		errType = openAIUpstreamClientErrorFallbackType
	}
	code := strings.TrimSpace(extractUpstreamErrorCode(body))
	message := strings.TrimSpace(upstreamMsg)
	if message == "" {
		message = openAIUpstreamClientErrorFallbackMessage
	}
	if isOpenAISSEStreamCommitted(c) {
		sseCode := code
		if sseCode == "" {
			sseCode = errType
		}
		writeOpenAICompactSSERequestScopedFailureEvent(c, statusCode, errType, sseCode, message)
		return
	}
	errorPayload := gin.H{
		"type":    errType,
		"message": message,
	}
	if code != "" {
		errorPayload["code"] = code
	}
	if param := strings.TrimSpace(gjson.GetBytes(body, "error.param").String()); param != "" {
		errorPayload["param"] = param
	}

	c.JSON(statusCode, gin.H{"error": errorPayload})
}

// 流内失败先分辨请求、账号与暂时性故障，不能仅凭 HTTP 200 推断归属。
func extractOpenAISSETerminalStringField(account *Account, payload []byte, paths ...string) string {
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return ""
	}
	for _, path := range paths {
		res := gjson.GetBytes(payload, path)
		if res.Type != gjson.String {
			continue
		}
		field := sanitizeOpenAIPassthroughClientErrorText(account, res.Str)
		if field == "" || len(field) > openAIPassthroughClientErrorFieldMaxBytes {
			continue
		}
		return field
	}
	return ""
}

// 从失败终态或裸错误中提取标量错误字段。最外层 type 是事件名，不作为错误分类。
func extractOpenAISSETerminalErrorFields(account *Account, payload []byte) (errType, code, param string) {
	errType = extractOpenAISSETerminalStringField(account, payload, "response.error.type", "error.type")
	code = extractOpenAISSETerminalStringField(account, payload, "response.error.code", "error.code", "code")
	param = extractOpenAISSETerminalStringField(account, payload, "response.error.param", "error.param", "param")
	return errType, code, param
}

func isOpenAIStreamDeterministicClientErrorCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "invalid_request",
		"invalid_request_error",
		"bad_request_error",
		"invalid_argument",
		"invalid_value",
		"invalid_type",
		"invalid_prompt",
		"invalid_json_schema",
		"invalid_encrypted_content",
		"invalid_image",
		"invalid_image_format",
		"invalid_image_url",
		"invalid_base64_image",
		"invalid_file",
		"missing_required_parameter",
		"unknown_parameter",
		"unsupported_value",
		"unsupported_parameter",
		"context_length_exceeded",
		"context_too_large",
		"string_above_max_length",
		"integer_below_min_value",
		"array_above_max_length",
		"previous_response_not_found",
		"thinking_signature_invalid",
		"cyber_policy",
		"content_policy_violation":
		return true
	default:
		return false
	}
}

func openAIStreamExplicitErrorStatus(payload []byte) (int, bool) {
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return 0, false
	}
	for _, path := range openAIStreamErrorStatusPaths {
		res := gjson.GetBytes(payload, path)
		if res.Type == gjson.Number {
			status := int(res.Int())
			if status >= http.StatusBadRequest && status <= 599 {
				return status, true
			}
		}
	}
	return 0, false
}

func isOpenAIStreamNonClientProviderCode(lowerCode string) bool {
	switch lowerCode {
	case "insufficient_quota",
		"billing_hard_limit_reached",
		"usage_limit_reached",
		"quota_exceeded",
		"rate_limit_exceeded",
		"rate_limit_error",
		"model_not_found",
		"model_not_available",
		"unsupported_model",
		"model_not_supported",
		"authentication_error",
		"permission_error",
		"permission_denied",
		"invalid_api_key",
		"token_expired",
		"token_revoked":
		return true
	default:
		return false
	}
}

func isOpenAIStreamGenericServerCodeOrType(lower string) bool {
	switch lower {
	case "server_error",
		"internal_server_error",
		"internal_error",
		"upstream_error",
		"service_unavailable",
		"overloaded_error",
		"api_error":
		return true
	default:
		return false
	}
}

func hasOpenAIStreamProviderOrAuthErrorMarker(combinedLower string) bool {
	if combinedLower == "" {
		return false
	}
	for _, marker := range []string{
		"insufficient_quota",
		"billing_hard_limit",
		"usage_limit",
		"quota_exceeded",
		"rate_limit",
		"model_not_found",
		"model not found",
		"model is not supported",
		"unknown model",
		"unknown provider for model",
		"unauthorized",
		"authentication",
		"invalid_api_key",
		"token_expired",
		"token expired",
		"token_revoked",
		"access denied",
		"forbidden",
		"permission_error",
		"permission_denied",
	} {
		if strings.Contains(combinedLower, marker) {
			return true
		}
	}
	return false
}

func hasOpenAIStreamTransientRetryMarker(combinedLower string) bool {
	if combinedLower == "" {
		return false
	}
	return strings.Contains(combinedLower, "temporary") ||
		strings.Contains(combinedLower, "try again") ||
		strings.Contains(combinedLower, "please retry")
}

// 判断流内错误能否确定为请求参数错误。显式非 400 状态、瞬时故障、降载、限流、
// 计费、模型可用性和账号授权问题优先按上游故障处理。
func isOpenAIStreamDeterministicClientError(payload []byte, message string) bool {
	if explicitStatus, ok := openAIStreamExplicitErrorStatus(payload); ok && explicitStatus != http.StatusBadRequest {
		return false
	}
	if isOpenAITransientProcessingError(http.StatusBadRequest, message, payload) ||
		isOpenAIUpstreamCapacityShedEvent(payload) ||
		isOpenAIUpstreamAccessStateError(message, payload) ||
		openAIStreamCredentialAuthFailure(payload) {
		return false
	}
	switch openAIStreamFailureStatus(payload, message) {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable, 529:
		return false
	}
	errType, code, _ := extractOpenAISSETerminalErrorFields(nil, payload)
	lowerType := strings.ToLower(errType)
	lowerCode := strings.ToLower(code)
	if isOpenAIStreamNonClientProviderCode(lowerCode) || isOpenAIStreamNonClientProviderCode(lowerType) {
		return false
	}
	combinedLower := strings.ToLower(strings.TrimSpace(message + " " + lowerCode + " " + lowerType))
	if hasOpenAIStreamProviderOrAuthErrorMarker(combinedLower) {
		return false
	}
	if isOpenAIContextWindowError(message, payload) {
		return true
	}
	if hit, _, _ := detectOpenAICyberPolicy(payload); hit {
		return true
	}
	if hasOpenAIStreamTransientRetryMarker(combinedLower) {
		return false
	}
	if isOpenAIStreamGenericServerCodeOrType(lowerCode) || isOpenAIStreamGenericServerCodeOrType(lowerType) {
		return false
	}
	if strings.Contains(lowerType, "invalid_request") ||
		lowerType == "bad_request_error" ||
		lowerType == "content_policy_violation" {
		return true
	}
	if isOpenAIStreamDeterministicClientErrorCode(lowerCode) {
		return true
	}
	explicitStatus, hasExplicit := openAIStreamExplicitErrorStatus(payload)
	return hasExplicit && explicitStatus == http.StatusBadRequest && lowerType == "" && lowerCode == ""
}

func openAINonStreamingClientErrorPayload(account *Account, payload []byte, message string) (errType, code, param, clientMsg string) {
	clientMsg = sanitizeOpenAIPassthroughClientErrorText(account, message)
	if clientMsg == "" {
		clientMsg = openAIUpstreamClientErrorFallbackMessage
	}
	rawType, rawCode, rawParam := extractOpenAISSETerminalErrorFields(account, payload)
	errType = openAIUpstreamClientErrorFallbackType
	code = rawCode
	param = rawParam
	if code == "" && rawType != "" && !strings.EqualFold(rawType, openAIUpstreamClientErrorFallbackType) {
		code = rawType
	}
	if isOpenAIContextWindowError(clientMsg, payload) &&
		(code == "" || strings.EqualFold(code, "upstream_error") || strings.EqualFold(code, "server_error")) {
		code = "context_length_exceeded"
	} else if strings.EqualFold(code, "upstream_error") || strings.EqualFold(code, "server_error") {
		code = ""
	}
	return errType, code, param, clientMsg
}

// 客户端参数错误不应改变账号状态或触发智能路由重放，向外仅返回脱敏文字。
func (s *OpenAIGatewayService) markDeterministicResponseError(c *gin.Context, account *Account, payload []byte, message string) string {
	if account != nil && c != nil && c.Request != nil {
		message = string(s.redactAgentIdentitySensitiveBody(c.Request.Context(), account, []byte(message)))
	}
	msg := sanitizeOpenAIPassthroughClientErrorText(account, message)
	if msg == "" {
		msg = openAIUpstreamClientErrorFallbackMessage
	}
	if c != nil {
		MarkOpsRequestScopedError(c, openAIUpstreamClientErrorFallbackType)
		setOpsUpstreamError(c, http.StatusBadRequest, msg, "")
	}
	return msg
}
