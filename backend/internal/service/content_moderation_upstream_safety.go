package service

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const (
	ContentModerationActionClaudeSafeguard = "claude_safeguard"
	ContentModerationActionOpenAISafety    = "openai_safety"
	upstreamSafetyAuditKey                 = "content_moderation_upstream_safety"
)

// 一个 HTTP 请求或 WS 轮次仅留证一次。与 cyber_policy 独立，既不改变响应或计费，也不触发封禁、邮件和哈希黑名单。
// @project-doc docs/domains/content_moderation.md#upstream_safety_audit
type upstreamSafetyAudit struct {
	svc       *ContentModerationService
	input     ContentModerationCheckInput
	accountID atomic.Int64
	recorded  atomic.Bool
}

// PrepareUpstreamSafetyAudit 复用准入时已加载的策略和团队身份，不持有请求体或上游原文。
func (s *ContentModerationService) PrepareUpstreamSafetyAudit(c *gin.Context, input ContentModerationCheckInput) {
	if c == nil || c.Request == nil || s == nil {
		return
	}
	var audit *upstreamSafetyAudit
	if snapshot := s.runtimeSnapshot.Load(); snapshot != nil && snapshot.riskControlEnabled && snapshot.includesModel(input.Model) {
		input.Body = nil
		input = snapshot.withGatewayModerationGroup(c.Request.Context(), input)
		input.GroupID = cloneInt64Ptr(input.GroupID)
		input.TeamID = cloneInt64Ptr(input.TeamID)
		audit = &upstreamSafetyAudit{svc: s, input: input}
		audit.accountID.Store(input.AccountID)
	}
	// 同一 WS 连接复用 Gin 上下文，关闭时必须清掉上一轮的留证入口。
	c.Set(upstreamSafetyAuditKey, audit)
}

func getUpstreamSafetyAudit(c *gin.Context) *upstreamSafetyAudit {
	if c == nil {
		return nil
	}
	v, _ := c.Get(upstreamSafetyAuditKey)
	a, _ := v.(*upstreamSafetyAudit)
	return a
}

// SetUpstreamSafetyAccount 在每次实际选号时刷新豁免判断，避免切换账号沿用前一跳的结果。
func SetUpstreamSafetyAccount(c *gin.Context, accountID int64) {
	if audit := getUpstreamSafetyAudit(c); audit != nil {
		audit.accountID.Store(accountID)
	}
}

func (a *upstreamSafetyAudit) record(status int, provider, action, category string) {
	if a == nil || a.svc.repo == nil {
		return
	}
	in := a.input
	snapshot := a.svc.runtimeSnapshot.Load()
	if snapshot == nil || !snapshot.riskControlEnabled || !snapshot.includesGroup(in.GroupID) || !snapshot.includesModel(in.Model) {
		return
	}
	if compiled := snapshot.compiled; compiled != nil {
		if _, excluded := compiled.excludedAccounts[a.accountID.Load()]; excluded {
			return
		}
	}
	if !a.recorded.CompareAndSwap(false, true) {
		return
	}
	log := &ContentModerationLog{
		RequestID: in.RequestID, UserEmail: in.UserEmail, TeamID: in.TeamID, APIKeyName: in.APIKeyName,
		GroupID: in.GroupID, GroupName: in.GroupName, Endpoint: in.Endpoint,
		Provider: firstNonEmpty(in.Provider, provider), Model: in.Model,
		Mode: ContentModerationModeRiskControlLogOnly, Action: action, Flagged: true, HighestCategory: category, HighestScore: 1,
		Error: fmt.Sprintf("upstream_status=%d type=%s", status, category), CreatedAt: time.Now(),
	}
	if in.UserID > 0 {
		log.UserID = &in.UserID
	}
	if in.BillingUserID > 0 {
		log.BillingUserID = &in.BillingUserID
	}
	if in.APIKeyID > 0 {
		log.APIKeyID = &in.APIKeyID
	}
	a.svc.enqueueRecord(in, snapshot.config, log, "", false, false)
}

// 仅识别结构化拒绝及明确的安全错误，用户正文、模型输出和 stop_details 均不写入日志。
func observeAnthropicSafety(c *gin.Context, status int, payload []byte) {
	if status == http.StatusOK && !bytes.Contains(payload, []byte("refusal")) && !bytes.Contains(payload, []byte("error")) {
		return
	}
	a := getUpstreamSafetyAudit(c)
	if a == nil || a.recorded.Load() {
		return
	}
	if status == http.StatusOK {
		for _, path := range []string{"stop_reason", "delta.stop_reason", "message.stop_reason"} {
			if gjson.GetBytes(payload, path).String() == "refusal" {
				a.record(status, PlatformAnthropic, ContentModerationActionClaudeSafeguard, ContentModerationActionClaudeSafeguard+":refusal")
				return
			}
		}
	}
	if hit, category, _ := DetectClaudeSafeguardError(status, payload); hit {
		a.record(status, PlatformAnthropic, ContentModerationActionClaudeSafeguard, category)
	}
}

func observeOpenAISafety(c *gin.Context, status int, payload []byte) {
	a := getUpstreamSafetyAudit(c)
	if a == nil || a.recorded.Load() {
		return
	}
	if hit, _, _, category, _ := DetectOpenAIUpstreamSafetyRefusal(status, payload); hit {
		a.record(status, PlatformOpenAI, ContentModerationActionOpenAISafety, category)
	}
}

var claudeSafeguardExclusionMarkers = []string{
	"organization has been disabled",
	"credit balance",
	"identity verification is required",
	"updated consumer terms",
	"only authorized for use with claude code",
	"operation not allowed",
	"model use case details have not been submitted",
	"unrecognized request argument",
	"unknown parameter",
	"unsupported parameter",
	"unexpected parameter",
	"invalid parameter",
	"invalid value",
	"unrecognized parameter",
	"extra inputs are not permitted",
	"field required",
	"invalid schema",
}

var claudeSafeguardMessageMarkers = []string{
	"triggered cyber-related safeguards",
	"cyber-related safeguards",
	"triggered bio-related safeguards",
	"bio-related safeguards",
	"safeguards flagged this",
	"cyber verification program",
	"claude.com/form/cyber-use-case",
	"violate our usage policy",
	"violates our usage policy",
	"violate anthropic's usage policy",
	"violates anthropic's usage policy",
	"anthropic.com/legal/aup",
	"blocked by content filtering policy",
	"blocked by our safety systems",
	"rejected by our safety systems",
	"flagged by our safety systems",
}

// DetectClaudeSafeguardError 排除账号状态和参数问题后，按上游安全拒绝类型分类。
func DetectClaudeSafeguardError(statusCode int, payload []byte) (hit bool, category string, message string) {
	if len(payload) == 0 {
		return false, "", ""
	}
	bedrockFilter := isBedrockContentFilterError(statusCode, payload)
	if !bedrockFilter &&
		statusCode != http.StatusBadRequest &&
		statusCode != http.StatusForbidden &&
		statusCode != http.StatusOK {
		return false, "", ""
	}
	if statusCode == http.StatusOK {

		eventType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "type").String()))
		if eventType != "error" && !gjson.GetBytes(payload, "error").Exists() {
			return false, "", ""
		}
	}

	rawParam := strings.TrimSpace(gjson.GetBytes(payload, "error.param").String())
	if rawParam != "" {
		return false, "", ""
	}

	msg := strings.TrimSpace(extractUpstreamErrorMessage(payload))
	lowerMsg := strings.ToLower(msg)
	for _, excluded := range claudeSafeguardExclusionMarkers {
		if lowerMsg != "" && strings.Contains(lowerMsg, excluded) {
			return false, "", ""
		}
	}

	if bedrockFilter {
		return true, ContentModerationActionClaudeSafeguard + ":content_filter", msg
	}

	lowerCode := strings.ToLower(strings.TrimSpace(extractUpstreamErrorCode(payload)))
	lowerType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "error.type").String()))

	switch {
	case lowerCode == "cyber_policy":
		return true, ContentModerationActionClaudeSafeguard + ":cyber", msg
	case lowerCode == "content_filter" || lowerCode == "contentfilter" || strings.Contains(lowerCode, "content_filter"):
		return true, ContentModerationActionClaudeSafeguard + ":content_filter", msg
	case lowerCode == "content_policy_violation" ||
		lowerType == "content_policy_violation" ||
		lowerType == "policy_error" ||
		lowerCode == "safeguard" ||
		lowerCode == "safeguards" ||
		strings.Contains(lowerCode, "safeguard") ||
		strings.Contains(lowerCode, "content_policy") ||
		strings.Contains(lowerCode, "policy_violation") ||
		strings.Contains(lowerCode, "safety_violation"):
		return true, classifyClaudeSafeguardCategory(lowerMsg), msg
	}

	if lowerMsg == "" {
		return false, "", ""
	}
	for _, marker := range claudeSafeguardMessageMarkers {
		if strings.Contains(lowerMsg, marker) {
			return true, classifyClaudeSafeguardCategory(lowerMsg), msg
		}
	}
	return false, "", ""
}

func classifyClaudeSafeguardCategory(lowerMsg string) string {
	switch {
	case strings.Contains(lowerMsg, "cyber"):
		return ContentModerationActionClaudeSafeguard + ":cyber"
	case strings.Contains(lowerMsg, "bio-related") || strings.Contains(lowerMsg, "biological"):
		return ContentModerationActionClaudeSafeguard + ":bio"
	case strings.Contains(lowerMsg, "content filtering policy"):
		return ContentModerationActionClaudeSafeguard + ":content_filter"
	default:
		return ContentModerationActionClaudeSafeguard
	}
}

var (
	openAIContentFilterMarkerBytes = []byte("content_filter")
	openAIIncompleteMarkerBytes    = []byte("incomplete")
	openAIErrorMarkerBytes         = []byte("error")
	openAIFailedMarkerBytes        = []byte("failed")
)

var openAISafetyRefusalMessageMarkers = []string{
	"flagged as potentially violating our usage policy",
	"violating our usage policy",
	"violates our usage policy",
	"violate our usage policy",
	"rejected by the safety system",
	"as a result of our safety system",
	"content management policy",
}

// DetectOpenAIUpstreamSafetyRefusal 检查 Responses、Chat 和 HTTP 错误，原有 cyber_policy 独立处理。
func DetectOpenAIUpstreamSafetyRefusal(statusCode int, payload []byte) (hit bool, errType string, code string, category string, message string) {
	if len(payload) == 0 {
		return false, "", "", "", ""
	}
	if statusCode == http.StatusOK &&
		!bytes.Contains(payload, openAIContentFilterMarkerBytes) &&
		!bytes.Contains(payload, openAIIncompleteMarkerBytes) &&
		!bytes.Contains(payload, openAIErrorMarkerBytes) &&
		!bytes.Contains(payload, openAIFailedMarkerBytes) {
		return false, "", "", "", ""
	}
	if cyberHit, _, _ := detectOpenAICyberPolicy(payload); cyberHit {
		return false, "", "", "", ""
	}

	incompleteReason := strings.TrimSpace(gjson.GetBytes(payload, "incomplete_details.reason").String())
	if incompleteReason == "" {
		incompleteReason = strings.TrimSpace(gjson.GetBytes(payload, "response.incomplete_details.reason").String())
	}
	if strings.EqualFold(incompleteReason, "content_filter") || strings.EqualFold(incompleteReason, "moderation") {
		norm := strings.ToLower(incompleteReason)
		return true, "response_incomplete", norm, ContentModerationActionOpenAISafety + ":" + norm, "Response incomplete due to " + norm
	}

	if bytes.Contains(payload, openAIContentFilterMarkerBytes) {
		choices := gjson.GetBytes(payload, "choices")
		if choices.IsArray() {
			matchedFilter := false
			choices.ForEach(func(_, ch gjson.Result) bool {
				if strings.EqualFold(strings.TrimSpace(ch.Get("finish_reason").String()), "content_filter") {
					matchedFilter = true
					return false
				}
				return true
			})
			if matchedFilter {
				return true, "content_filter", "content_filter", ContentModerationActionOpenAISafety + ":content_filter", "Response filtered by upstream content_filter"
			}
		}
	}

	eventType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "type").String()))
	isErrorFrame := eventType == "response.failed" || eventType == "error" || gjson.GetBytes(payload, "error").Exists()
	isEligibleStatus := statusCode == http.StatusBadRequest ||
		statusCode == http.StatusForbidden ||
		(statusCode == http.StatusOK && isErrorFrame)
	if !isEligibleStatus {
		return false, "", "", "", ""
	}

	rawType := firstNonEmpty(
		strings.TrimSpace(gjson.GetBytes(payload, "error.type").String()),
		strings.TrimSpace(gjson.GetBytes(payload, "response.error.type").String()),
	)
	rawCode := firstNonEmpty(
		strings.TrimSpace(gjson.GetBytes(payload, "error.code").String()),
		strings.TrimSpace(gjson.GetBytes(payload, "response.error.code").String()),
	)
	rawParam := firstNonEmpty(
		strings.TrimSpace(gjson.GetBytes(payload, "error.param").String()),
		strings.TrimSpace(gjson.GetBytes(payload, "response.error.param").String()),
	)
	msg := extractOpenAISSEErrorMessage(payload)

	lowerCode := strings.ToLower(rawCode)
	lowerType := strings.ToLower(rawType)

	switch {
	case lowerCode == "invalid_prompt" || lowerType == "invalid_prompt":
		return true, rawType, firstNonEmpty(rawCode, "invalid_prompt"), ContentModerationActionOpenAISafety + ":invalid_prompt", msg
	case lowerCode == "moderation_blocked":
		return true, rawType, rawCode, ContentModerationActionOpenAISafety + ":moderation_blocked", msg
	case lowerCode == "content_filter" || lowerCode == "contentfilter" || strings.Contains(lowerCode, "content_filter"):
		return true, rawType, rawCode, ContentModerationActionOpenAISafety + ":content_filter", msg
	case lowerCode == "content_policy_violation" ||
		lowerType == "content_policy_violation" ||
		strings.Contains(lowerCode, "content_policy") ||
		strings.Contains(lowerCode, "policy_violation") ||
		strings.Contains(lowerCode, "safety_violation") ||
		strings.Contains(lowerCode, "responsibleaipolicyviolation"):
		return true, rawType, firstNonEmpty(rawCode, rawType), ContentModerationActionOpenAISafety + ":content_policy", msg
	}

	if rawParam != "" || msg == "" {
		return false, "", "", "", ""
	}
	if statusCode != http.StatusBadRequest && eventType != "response.failed" {
		return false, "", "", "", ""
	}
	lowerMsg := strings.ToLower(msg)
	for _, marker := range imageSafetyParameterErrorMarkers {
		if strings.Contains(lowerMsg, marker) {
			return false, "", "", "", ""
		}
	}
	for _, marker := range openAISafetyRefusalMessageMarkers {
		if strings.Contains(lowerMsg, marker) {
			return true, rawType, rawCode, ContentModerationActionOpenAISafety, msg
		}
	}
	return false, "", "", "", ""
}
