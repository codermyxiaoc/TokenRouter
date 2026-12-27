package service

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 同一请求去重、实际账号豁免、团队归属和原始内容不落库必须同时成立。
func TestUpstreamSafetyAuditLogOnly(t *testing.T) {
	svc, repo := newImageSafetyTestService(t, map[string]string{
		SettingKeyRiskControlEnabled:      "true",
		SettingKeyContentModerationConfig: `{"all_groups":false,"group_ids":[7],"model_filter":{"type":"include","models":["test-model"]},"account_exclusion_enabled":true,"excluded_account_ids":[11],"auto_ban_enabled":true,"ban_threshold":1}`,
	})
	t.Cleanup(svc.Stop)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
	team, group, other := int64(5), int64(7), int64(8)
	in := ContentModerationCheckInput{Body: []byte("private prompt"), UserID: 31, BillingUserID: 13, TeamID: &team, GroupID: &group, APIKeyID: 12, Model: "test-model"}
	_, _, err := svc.PrepareAccountModeration(context.Background(), in)
	require.NoError(t, err)
	svc.PrepareUpstreamSafetyAudit(c, in)
	require.NotNil(t, getUpstreamSafetyAudit(c))
	require.Empty(t, getUpstreamSafetyAudit(c).input.Body)
	SetUpstreamSafetyAccount(c, 11)
	observeAnthropicSafety(c, 400, []byte(`{"error":{"message":"Triggered cyber-related safeguards"}}`))
	require.Zero(t, svc.asyncEnqueued.Load())
	SetUpstreamSafetyAccount(c, 12)
	rejection := []byte(`{"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"category":"private","fallback_credit_token":"sensitive-value"}}}`)
	observeAnthropicResponseModel(c, rejection)
	observeAnthropicResponseModel(c, rejection)
	logs := requireContentModerationLogCount(t, repo, 1)
	require.EqualValues(t, 1, svc.asyncEnqueued.Load())
	log := logs[0]
	require.Equal(t, ContentModerationActionClaudeSafeguard, log.Action)
	require.Equal(t, ContentModerationModeRiskControlLogOnly, log.Mode)
	require.Equal(t, &in.UserID, log.UserID)
	require.Equal(t, &in.BillingUserID, log.BillingUserID)
	require.Equal(t, &team, log.TeamID)
	require.Empty(t, log.InputExcerpt)
	require.Equal(t, "upstream_status=200 type=claude_safeguard:refusal", log.Error)
	require.False(t, log.AutoBanned || log.EmailSent)
	require.Zero(t, log.ViolationCount)
	require.Nil(t, GetOpsCyberPolicy(c))
	// 下一轮使用另一模型或不在范围的分组时，不复用旧的审核状态。
	in.GroupID = &other
	svc.PrepareUpstreamSafetyAudit(c, in)
	observeOpenAISafety(c, 400, []byte(`{"error":{"code":"content_policy_violation"}}`))
	require.EqualValues(t, 1, svc.asyncEnqueued.Load())
	in.GroupID = &group
	in.Model = "out-of-scope"
	svc.PrepareUpstreamSafetyAudit(c, in)
	observeOpenAISafety(c, 400, []byte(`{"error":{"code":"content_policy_violation"}}`))
	require.EqualValues(t, 1, svc.asyncEnqueued.Load())
	in.Model = "test-model"
	svc.PrepareUpstreamSafetyAudit(c, in)
	observeOpenAIServiceTierInContext(c, []byte(`{"type":"response.incomplete","response":{"incomplete_details":{"reason":"content_filter"}}}`), "response.incomplete")
	second := requireContentModerationLogCount(t, repo, 2)[1]
	require.Equal(t, ContentModerationActionOpenAISafety, second.Action)
	require.Equal(t, ContentModerationModeRiskControlLogOnly, second.Mode)
	require.Nil(t, GetOpsCyberPolicy(c))
}

func TestUpstreamSafetyAuditClassifiesExplicitErrorsOnly(t *testing.T) {
	for _, tt := range []struct {
		status int
		body   string
		want   bool
	}{
		{400, `{"error":{"message":"Your prompt triggered cyber-related safeguards."}}`, true},
		{403, `{"error":{"type":"policy_error","message":"Organization has been disabled"}}`, false},
		{403, `{"error":{"type":"policy_error","message":"Network policy denies this IP address"}}`, false},
		{403, `{"error":{"type":"policy_error","message":"Request restricted by content policy"}}`, true},
		{400, `{"error":{"code":"safeguard","param":"tools"}}`, false},
		{200, `{"type":"content_block_delta","delta":{"text":"triggered cyber-related safeguards"}}`, false},
		{200, `{"type":"error","error":{"message":"violates Anthropic's usage policy"}}`, true},
	} {
		hit, _, _ := DetectClaudeSafeguardError(tt.status, []byte(tt.body))
		require.Equal(t, tt.want, hit, tt.body)
	}
	for _, tt := range []struct {
		status int
		body   string
		want   bool
	}{
		{400, `{"error":{"code":"cyber_policy"}}`, false},
		{200, `{"type":"response.refusal.done","refusal":"declined"}`, true},
		{200, `{"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"refusal"}]}]}}`, true},
		{200, `{"choices":[{"delta":{"refusal":"declined"}}]}`, true},
		{200, `{"choices":[{"message":{"refusal":null,"content":"refusal"}}]}`, false},
		{200, `{"choices":[{"finish_reason":"image_safety"}]}`, true},
		{400, `{"error":{"type":"policy_error","message":"account policy"}}`, false},
		{400, `{"error":{"code":"invalid_prompt_cache_key"}}`, false},
		{400, `{"error":{"code":"invalid_prompt"}}`, true},
		{400, `{"error":{"code":"content_filter","param":"prompt"}}`, true},
		{400, `{"error":{"message":"Unknown parameter: content_filter"}}`, false},
		{200, `{"choices":[{"finish_reason":"content_filter"}]}`, true},
		{200, `{"type":"response.failed","response":{"error":{"code":"content_policy_violation"}}}`, true},
		{200, `{"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"}}}`, false},
	} {
		hit, _, _, _, _ := DetectOpenAIUpstreamSafetyRefusal(tt.status, []byte(tt.body))
		require.Equal(t, tt.want, hit, tt.body)
	}
}

func TestRedactContentModerationSecrets_UpstreamCredentials(t *testing.T) {
	text := `Authorization: Bearer test.token.value {"fallback_credit_token":"sensitive-value","api_key":"example-password"} https://example.org/secret-path ghp_0123456789abcdefghij`
	out := redactContentModerationSecrets(text)
	for _, secret := range []string{"test.token.value", "sensitive-value", "example-password", "secret-path", "0123456789abcdefghij"} {
		require.NotContains(t, out, secret)
	}
}
