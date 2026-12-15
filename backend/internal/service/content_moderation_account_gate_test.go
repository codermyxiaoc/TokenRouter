package service

import (
	"context"
	"encoding/json"
	"testing"

	infraerrors "github.com/TokenFlux/TokenRouter/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

// 仅用本地关键词验证豁免，不访问真实审核服务。
func newAccountModerationFixture(t *testing.T, enabled bool, ids ...int64) (*ContentModerationService, *contentModerationTestRepo) {
	t.Helper()
	cfg := defaultContentModerationConfig()
	cfg.Enabled, cfg.Mode = true, ContentModerationModePreBlock
	cfg.KeywordBlockingMode = ContentModerationKeywordModeKeywordOnly
	cfg.BlockedKeywords = []string{"deny-test"}
	cfg.AccountExclusionEnabled, cfg.ExcludedAccountIDs = enabled, ids
	cfg.AllGroups, cfg.GroupIDs = false, []int64{3}
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	repo := &contentModerationTestRepo{}
	settings := &contentModerationTestSettingRepo{values: map[string]string{
		SettingKeyRiskControlEnabled: "true", SettingKeyContentModerationConfig: string(raw), SettingKeyCyberPolicyUserAllowlist: "12",
	}}
	svc := NewContentModerationService(settings, repo, nil, nil, nil, nil, nil)
	t.Cleanup(svc.Stop)
	return svc, repo
}

func accountModerationInput() ContentModerationCheckInput {
	gid := int64(3)
	return ContentModerationCheckInput{GroupID: &gid, UserID: 11, Model: "example", Protocol: ContentModerationProtocolOpenAIResponses, Body: []byte(`{"input":"deny-test"}`)}
}

func TestContentModerationAccountExclusionDisabledOrEmpty(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		var accounts []int64
		if !enabled {
			accounts = []int64{4}
		}
		svc, _ := newAccountModerationFixture(t, enabled, accounts...)
		input := accountModerationInput()
		gate, decision, err := svc.PrepareAccountModeration(context.Background(), input)
		require.NoError(t, err)
		require.Nil(t, gate)
		require.True(t, decision.Blocked)
		input.AccountID = 4
		decision, err = svc.Check(context.Background(), input)
		require.NoError(t, err)
		require.True(t, decision.Blocked)
	}
}

func TestContentModerationAccountExclusionSwitchAndRefresh(t *testing.T) {
	svc, repo := newAccountModerationFixture(t, true, 4)
	ctx := context.Background()
	input := accountModerationInput()
	gate, decision, err := svc.PrepareAccountModeration(ctx, input)
	require.NoError(t, err)
	require.Nil(t, decision)
	require.NotNil(t, gate)
	clear(input.Body)
	*input.GroupID = 8
	require.Nil(t, gate.Blocked(ctx, 4))
	require.Zero(t, svc.preBlockChecked.Load())
	block := gate.Blocked(ctx, 5)
	require.NotNil(t, block)
	require.True(t, block.Blocked)
	require.Same(t, block, gate.Blocked(ctx, 6))
	require.Equal(t, int64(1), svc.preBlockChecked.Load())
	logs := requireContentModerationLogCount(t, repo, 1)
	require.Equal(t, int64(3), *logs[0].GroupID)
	require.Nil(t, gate.ForGroup(&Group{ID: 8}).Blocked(ctx, 5))
	// 入口不在范围内时，切到受审分组仍不能跳过复查。
	input = accountModerationInput()
	*input.GroupID = 8
	fallbackID := int64(3)
	input.FallbackGroupID = &fallbackID
	gate, _, err = svc.PrepareAccountModeration(ctx, input)
	require.NoError(t, err)
	require.Nil(t, gate.Blocked(ctx, 5))
	require.NotNil(t, gate.ForGroup(&Group{ID: 3}).Blocked(ctx, 5))
	input = accountModerationInput()
	input.AccountID = 4
	decision, err = svc.Check(ctx, input)
	require.NoError(t, err)
	require.True(t, decision.Allowed)
	disabled := false
	view, err := svc.UpdateConfig(ctx, UpdateContentModerationConfigInput{AccountExclusionEnabled: &disabled})
	require.NoError(t, err)
	require.False(t, view.AccountExclusionEnabled)
	require.Equal(t, []int64{4}, view.ExcludedAccountIDs)
	decision, err = svc.Check(ctx, input)
	require.NoError(t, err)
	require.True(t, decision.Blocked)
}

func TestContentModerationAccountExclusionPreservesActorPolicy(t *testing.T) {
	svc, repo := newAccountModerationFixture(t, true, 4)
	ctx := context.Background()
	input := accountModerationInput()
	input.UserID, input.BillingUserID, input.NoMediaRetention = 12, 11, true
	gate, _, err := svc.PrepareAccountModeration(ctx, input)
	require.NoError(t, err)
	require.Nil(t, gate.Blocked(ctx, 4))
	require.Nil(t, gate.Blocked(ctx, 5))
	require.Nil(t, gate.Blocked(ctx, 6))
	require.Equal(t, int64(1), svc.preBlockChecked.Load())
	logs := requireContentModerationLogCount(t, repo, 1)
	require.Equal(t, ContentModerationModeRiskControlLogOnly, logs[0].Mode)
	require.Empty(t, logs[0].InputExcerpt)
	require.Equal(t, int64(12), *logs[0].UserID)
	// 未知账号与付款人都不能继承豁免。
	input.UserID, input.BillingUserID = 11, 12
	decision, err := svc.Check(ctx, input)
	require.NoError(t, err)
	require.True(t, decision.Blocked)
}

func TestContentModerationVideoReselectReleasesHold(t *testing.T) {
	for _, firstExempt := range []bool{true, false} {
		id := int64(5)
		if firstExempt {
			id = 4
		}
		svc, _ := newAccountModerationFixture(t, true, id)
		ctx := context.Background()
		input := accountModerationInput()
		input.Protocol = ContentModerationProtocolOpenAIImages
		input.Body = []byte(`{"prompt":"deny-test"}`)
		gate, _, err := svc.PrepareAccountModeration(ctx, input)
		require.NoError(t, err)
		s, k, u, b, _, _ := newVideoRetryFixture()
		releases := 0
		for _, selection := range u.selections {
			selection.Release = func() { releases++ }
		}
		u.responses = []*VideoUpstreamResponse{retryVideoResponse(429, `{"error":{"code":"QuotaExceeded"}}`)}
		_, err = s.Submit(ctx, k, VideoTaskSubmitRequest{Moderation: gate, Body: []byte(`{"model":"video-model"}`)})
		require.Error(t, err)
		require.Equal(t, "content_policy_violation", infraerrors.Reason(err))
		if firstExempt {
			require.Equal(t, []int64{4}, u.attempted)
			require.Equal(t, 1, b.reserves)
			require.Equal(t, 1, b.releases)
			require.Equal(t, 2, releases)
		} else {
			require.Empty(t, u.attempted)
			require.Zero(t, b.reserves)
			require.Equal(t, 1, releases)
		}
	}
}

func TestContentModerationAccountExclusionObserveAndUpstreamEvidence(t *testing.T) {
	// 使用无消费者的有界队列直接检查入队次数，不发外部审核请求。
	ctx := context.Background()
	repo := &contentModerationTestRepo{}
	svc := &ContentModerationService{
		settingRepo: &contentModerationTestSettingRepo{values: map[string]string{
			SettingKeyRiskControlEnabled:      "true",
			SettingKeyContentModerationConfig: `{"enabled":true,"mode":"observe","all_groups":true,"sample_rate":100,"account_exclusion_enabled":true,"excluded_account_ids":[4],"cyber_warning_enabled":true}`,
		}},
		repo: repo, asyncQueue: make(chan contentModerationTask, 4),
	}
	input := accountModerationInput()
	gate, decision, err := svc.PrepareAccountModeration(ctx, input)
	require.NoError(t, err)
	require.Nil(t, decision)
	require.NotNil(t, gate)
	require.Nil(t, gate.Blocked(ctx, 4))
	require.Empty(t, svc.asyncQueue)
	require.Empty(t, repo.snapshotLogs())

	warning, err := svc.RecordCyberWarning(ctx, ContentModerationCyberWarningInput{
		UserID: input.UserID, GroupID: input.GroupID, AccountID: 4,
		ResponseBody: []byte(`{"error":{"code":"cyber_policy","message":"Request blocked by upstream cyber policy"}}`),
	})
	require.NoError(t, err)
	require.NotNil(t, warning)
	require.Equal(t, int64(4), *warning.AccountID)
	svc.RecordImageSafetyEvent(ctx, ImageSafetyRecordInput{UserID: input.UserID, GroupID: input.GroupID, UpstreamStatus: 400})
	logs := repo.snapshotLogs()
	require.Len(t, logs, 1)
	require.Equal(t, ContentModerationActionImageSafety, logs[0].Action)

	require.Nil(t, gate.Blocked(ctx, 5))
	require.Nil(t, gate.Blocked(ctx, 6))
	require.Len(t, svc.asyncQueue, 1)
	task := <-svc.asyncQueue
	require.Equal(t, int64(5), task.input.AccountID)
	require.Empty(t, task.input.Body)
}
