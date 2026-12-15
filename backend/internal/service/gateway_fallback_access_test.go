//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/TokenFlux/TokenRouter/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

// 同一条降级链必须同时约束通用和 OpenAI 调度器。中间节点也不得越过用户或套餐权限。
func TestGatewayFallbackAccessBothSchedulers(t *testing.T) {
	for _, tc := range []struct {
		name string
		deny bool
	}{
		{"允许访问专属组", false},
		{"已停用", true},
		{"专属组未授权", true},
		{"禁用公开组", true},
		{"指定订阅不覆盖", true},
		{"智能路由禁止传统降级", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := &Group{ID: 3, Status: StatusActive, IsExclusive: true, Platform: PlatformAnthropic, Hydrated: true}
			mid := &Group{ID: 2, Status: StatusActive, Platform: PlatformAnthropic, ClaudeCodeOnly: true, FallbackGroupID: &dst.ID}
			src := &Group{ID: 1, Status: StatusActive, Platform: PlatformAnthropic, ClaudeCodeOnly: true, FallbackGroupID: &mid.ID, Hydrated: true}
			key := &APIKey{ID: 101, GroupID: &src.ID, Group: src, User: &User{ID: 10, AllowedGroups: []int64{3}}, BillingMode: APIKeyBillingModeSubscription}
			sub := &UserSubscription{Plan: &SubscriptionPlan{GroupIDs: []int64{1, 2, 3}}}
			switch tc.name {
			case "已停用":
				dst.Status = StatusDisabled
			case "专属组未授权":
				key.User.AllowedGroups = nil
			case "禁用公开组":
				key.User.DisabledPublicGroups = []int64{2}
			case "指定订阅不覆盖":
				sub.Plan.GroupIDs = []int64{1, 2}
			case "智能路由禁止传统降级":
				key.SmartRouting = true
			}
			repo := &mockGroupRepoForGateway{groups: map[int64]*Group{2: mid, 3: dst}}
			ctx := context.WithValue(context.Background(), ctxkey.Group, src)
			ctx = WithHeaderOverrideRequestScope(ctx, key.User.ID, key.ID, key.GroupID)
			ctx = (&APIKeyService{groupRepo: repo}).WithGatewayFallbackAccess(ctx, key, sub)
			_, id, err := (&GatewayService{groupRepo: repo}).resolveGatewayGroup(ctx, key.GroupID)
			routed, oid, oerr := (&OpenAIGatewayService{}).resolveOpenAISchedulerGroup(ctx, key.GroupID)
			if tc.deny {
				require.ErrorIs(t, err, ErrClaudeCodeOnly)
				require.ErrorIs(t, oerr, ErrClaudeCodeOnly)
				require.Nil(t, id)
				require.Nil(t, oid)
				return
			}
			require.NoError(t, err)
			require.NoError(t, oerr)
			require.Equal(t, dst.ID, *id)
			require.Equal(t, dst.ID, *oid)
			require.Equal(t, 2, repo.getByIDLiteCalls)
			// Header 变量表示已认证 Key 绑定组，不能随调度借池改写。
			headers := http.Header{}
			headerOverrideVarsAccount(PlatformOpenAI, AccountTypeAPIKey, map[string]any{"x-id": "{{group_id}}"}).ApplyHeaderOverrides(routed, headers)
			require.Equal(t, []string{"1"}, headers["x-id"])
		})
	}
}

// 原组不在审核范围而目标在范围内时，必须命中目标策略；不使用备用组的 Claude Code 客户端不受影响。
func TestContentModerationFallbackGroupScope(t *testing.T) {
	src := &Group{ID: 1, ClaudeCodeOnly: true}
	dst := &Group{ID: 3, Name: "fallback", Status: StatusActive, Platform: PlatformAnthropic}
	src.FallbackGroupID = &dst.ID
	key := &APIKey{ID: 101, GroupID: &src.ID, Group: src, User: &User{ID: 11}}
	ctx := WithGatewayFallbackAccess(context.Background(), key, nil, func(context.Context, int64) (*Group, error) { return dst, nil })
	input := accountModerationInput()
	input.GroupID = &src.ID
	for _, enabled := range []bool{false, true} {
		svc, repo := newAccountModerationFixture(t, enabled, 4)
		gate, decision, err := svc.PrepareAccountModeration(SetClaudeCodeClient(ctx, true), input)
		require.NoError(t, err)
		require.Nil(t, gate)
		require.True(t, decision.Allowed)
		gate, decision, err = svc.PrepareAccountModeration(ctx, input)
		require.NoError(t, err)
		if enabled {
			require.NotNil(t, gate)
			require.Nil(t, gate.Blocked(ctx, 4))
			decision = gate.Blocked(ctx, 5)
		}
		require.True(t, decision.Blocked)
		require.Equal(t, dst.ID, *requireContentModerationLogCount(t, repo, 1)[0].GroupID)
	}
	// 无免审账号时，真正切组也要按目标策略检查初始正文。
	svc, _ := newAccountModerationFixture(t, false)
	input.FallbackGroupID = &dst.ID
	gate, _, err := svc.PrepareAccountModeration(context.Background(), input)
	require.NoError(t, err)
	require.NotNil(t, gate)
	require.Nil(t, gate.Blocked(context.Background(), 5))
	require.NotNil(t, gate.ForGroup(dst).Blocked(context.Background(), 5))
}
