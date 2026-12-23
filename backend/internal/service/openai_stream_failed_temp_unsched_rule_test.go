//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/stretchr/testify/require"
)

type streamFailedTempUnschedRepo struct {
	mockAccountRepoForGemini
	tempCalls        int
	tempReason       string
	modelScopes      []string
	rateLimitedCalls int
	errorCalls       int
}

func (r *streamFailedTempUnschedRepo) SetTempUnschedulable(_ context.Context, _ int64, _ time.Time, reason string) error {
	r.tempCalls++
	r.tempReason = reason
	return nil
}

func (r *streamFailedTempUnschedRepo) SetModelRateLimit(_ context.Context, _ int64, scope string, _ time.Time, _ ...string) error {
	r.modelScopes = append(r.modelScopes, scope)
	return nil
}

func (r *streamFailedTempUnschedRepo) SetRateLimited(_ context.Context, _ int64, _ time.Time) error {
	r.rateLimitedCalls++
	return nil
}

func (r *streamFailedTempUnschedRepo) SetError(_ context.Context, _ int64, _ string) error {
	r.errorCalls++
	return nil
}

func streamFailedTempUnschedAccount(platform string, rules ...map[string]any) *Account {
	account := &Account{ID: 8307, Platform: platform, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{}}
	if len(rules) > 0 {
		ruleList := make([]any, 0, len(rules))
		for _, rule := range rules {
			ruleList = append(ruleList, rule)
		}
		account.Credentials["temp_unschedulable_enabled"] = true
		account.Credentials["temp_unschedulable_rules"] = ruleList
	}
	return account
}

func streamFailedTempUnschedRule(status int, keyword, scope string) map[string]any {
	rule := map[string]any{"error_code": status, "keywords": []any{keyword}, "duration_minutes": 10}
	if scope != "" {
		rule["scope"] = scope
	}
	return rule
}

func newStreamFailedTempUnschedService() (*OpenAIGatewayService, *streamFailedTempUnschedRepo) {
	repo := &streamFailedTempUnschedRepo{}
	return &OpenAIGatewayService{rateLimitService: NewRateLimitService(repo, nil, &config.Config{}, nil, nil)}, repo
}

// 中转在 HTTP 200 流内返回明确的上游 503，按真实状态匹配规则。
const streamFailed503Payload = `{"type":"response.failed","response":{"status":"failed","instructions":"never match on instructions",` +
	`"error":{"status_code":503,"type":"upstream_error","message":"Upstream service temporarily unavailable"}}}`

func TestOpenAIStreamFailedTempUnschedRule_UpstreamStatusMatchesRule(t *testing.T) {
	svc, repo := newStreamFailedTempUnschedService()
	account := streamFailedTempUnschedAccount(PlatformOpenAI,
		streamFailedTempUnschedRule(http.StatusServiceUnavailable, "temporarily unavailable", TempUnschedScopeAccount))

	status, handled := svc.handleOpenAIStreamTerminalAccountSideEffects(nil, account, []byte(streamFailed503Payload),
		"Upstream service temporarily unavailable", nil, "gpt-5.4")

	require.Equal(t, http.StatusServiceUnavailable, status, "显式上游状态应保留")
	require.True(t, handled)
	require.Equal(t, 1, repo.tempCalls)
	require.Empty(t, repo.modelScopes)
	var state TempUnschedState
	require.NoError(t, json.Unmarshal([]byte(repo.tempReason), &state))
	require.Equal(t, http.StatusServiceUnavailable, state.StatusCode, "停调规则使用上游状态")
	require.Equal(t, "temporarily unavailable", state.MatchedKeyword)
	require.NotContains(t, state.ErrorMessage, "instructions", "only the error fields are matched and persisted")
}

func TestOpenAIStreamFailedTempUnschedRule_DefaultScopeCoolsModel(t *testing.T) {
	svc, repo := newStreamFailedTempUnschedService()
	account := streamFailedTempUnschedAccount(PlatformOpenAI,
		streamFailedTempUnschedRule(http.StatusServiceUnavailable, "temporarily unavailable", ""))

	_, handled := svc.handleOpenAIStreamTerminalAccountSideEffects(nil, account, []byte(streamFailed503Payload), "", nil, "gpt-5.4")

	require.True(t, handled)
	require.Zero(t, repo.tempCalls)
	require.Equal(t, []string{"gpt-5.4"}, repo.modelScopes)
}

func TestOpenAIStreamFailedTempUnschedRule_NoMatchLeavesAccountAlone(t *testing.T) {
	for name, account := range map[string]*Account{
		"instructions_only": streamFailedTempUnschedAccount(PlatformOpenAI, streamFailedTempUnschedRule(http.StatusServiceUnavailable, "never match", TempUnschedScopeAccount)),
		"no_rules":          streamFailedTempUnschedAccount(PlatformOpenAI),
		"keyword_mismatch":  streamFailedTempUnschedAccount(PlatformOpenAI, streamFailedTempUnschedRule(http.StatusServiceUnavailable, "quota exhausted", TempUnschedScopeAccount)),
		"status_mismatch":   streamFailedTempUnschedAccount(PlatformOpenAI, streamFailedTempUnschedRule(http.StatusBadGateway, "temporarily unavailable", TempUnschedScopeAccount)),
	} {
		t.Run(name, func(t *testing.T) {
			svc, repo := newStreamFailedTempUnschedService()

			status, handled := svc.handleOpenAIStreamTerminalAccountSideEffects(nil, account, []byte(streamFailed503Payload), "", nil, "gpt-5.4")

			require.Equal(t, http.StatusServiceUnavailable, status)
			require.False(t, handled)
			require.Zero(t, repo.tempCalls)
			require.Empty(t, repo.modelScopes)
			require.Zero(t, repo.rateLimitedCalls)
			require.Zero(t, repo.errorCalls)
		})
	}
}
