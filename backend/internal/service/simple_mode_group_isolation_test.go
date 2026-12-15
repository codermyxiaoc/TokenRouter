//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/TokenFlux/TokenRouter/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

func TestSimpleModeGroupIsolationOpenAISelection(t *testing.T) {
	groupA, groupB, emptyGroup := int64(10), int64(20), int64(30)
	accounts := []Account{
		{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Priority: 1, GroupIDs: []int64{groupA}},
		{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Priority: 2, GroupIDs: []int64{groupB}},
		{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Priority: 3},
	}
	repo := schedulerGroupAwareOpenAIAccountRepo{schedulerTestOpenAIAccountRepo{accounts: accounts}}
	for _, tt := range []struct {
		name    string
		isolate bool
		group   *int64
		wantID  int64
	}{
		{"default shared pool", false, &groupB, 1},
		{"bound key", true, &groupB, 2},
		{"unbound key", true, nil, 3},
		{"empty group", true, &emptyGroup, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc := &OpenAIGatewayService{accountRepo: repo, cfg: &config.Config{
				RunMode: config.RunModeSimple, SimpleMode: config.SimpleModeConfig{GroupIsolation: tt.isolate},
			}}
			account, err := svc.SelectAccountForModel(context.Background(), tt.group, "", "gpt-5.1")
			if tt.wantID == 0 {
				require.Error(t, err)
				require.Nil(t, account)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantID, account.ID)
		})
	}
}

func TestSimpleModeGroupIsolationSnapshot(t *testing.T) {
	cfg := &config.Config{RunMode: config.RunModeSimple, SimpleMode: config.SimpleModeConfig{GroupIsolation: true}}
	cfg.Gateway.Scheduling.DbFallbackEnabled = true
	groupA, groupB := int64(10), int64(20)
	repo := newBatchAccountQueryRepo()
	svc := NewSchedulerSnapshotService(nil, nil, repo, nil, cfg)
	bucket := svc.bucketFor(&groupB, PlatformOpenAI, SchedulerModeSingle)
	require.Equal(t, groupB, bucket.GroupID)
	require.ElementsMatch(t, []int64{groupA, groupB}, svc.normalizeGroupIDs([]int64{groupA, groupB}))
	_, _, err := svc.ListSchedulableAccounts(context.Background(), &groupB, PlatformOpenAI, false)
	require.NoError(t, err)
	require.Equal(t, 1, repo.callCount(batchAccountQueryKey{groupID: groupB, platform: PlatformOpenAI}))

	// 开启隔离前生成的旧快照可能仍然包含整个平台。
	svc.cache = &openAISnapshotCacheStub{snapshotAccounts: []*Account{
		{ID: 1, Status: StatusActive, Schedulable: true, GroupIDs: []int64{groupA}},
		{ID: 2, Status: StatusActive, Schedulable: true, AccountGroups: []AccountGroup{{GroupID: groupB}}},
		{ID: 3, Status: StatusActive, Schedulable: true},
	}}
	for _, tt := range []struct {
		group *int64
		id    int64
	}{{&groupB, 2}, {nil, 3}} {
		got, _, err := svc.ListSchedulableAccounts(context.Background(), tt.group, PlatformOpenAI, false)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, tt.id, got[0].ID)
	}
}

func TestSimpleModeGroupIsolationGeminiForcedAndSticky(t *testing.T) {
	ctx := context.WithValue(context.Background(), ctxkey.ForcePlatform, PlatformGemini)
	group := int64(20)
	foreign := Account{ID: 1, Platform: PlatformGemini, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, GroupIDs: []int64{10}}
	// 智能路由即使处于默认共享池模式，强制平台也不能越过已选分组。
	for _, tc := range []struct {
		ctx     context.Context
		isolate bool
		session string
	}{
		{ctx, true, ""},
		{ctx, true, "old-session"},
		{WithSmartRoutingScope(ctx), false, ""},
		{WithSmartRoutingScope(ctx), false, "old-session"},
	} {
		cache := &mockGatewayCacheForGemini{sessionBindings: map[string]int64{"gemini:old-session": foreign.ID}}
		// 强制平台仍要读取目标分组，随后才能判断空组及历史粘性绑定的隔离行为。
		queriedGroup := false
		svc := &GeminiMessagesCompatService{
			cfg:   &config.Config{RunMode: config.RunModeSimple, SimpleMode: config.SimpleModeConfig{GroupIsolation: tc.isolate}},
			cache: cache,
			groupRepo: &mockGroupRepoForGemini{groups: map[int64]*Group{
				group: {ID: group, Platform: PlatformGemini, Status: StatusActive, Hydrated: true},
			}},
			accountRepo: &mockAccountRepoForGemini{
				accountsByID: map[int64]*Account{foreign.ID: &foreign},
				listByGroupFunc: func(_ context.Context, groupID int64, platforms []string) ([]Account, error) {
					require.Equal(t, group, groupID)
					require.Equal(t, []string{PlatformGemini}, platforms)
					queriedGroup = true
					return nil, nil
				},
				listByPlatformFunc: func(context.Context, []string) ([]Account, error) {
					t.Fatal("an empty group must not fall back to the platform pool")
					return nil, nil
				},
			},
		}
		account, err := svc.SelectAccountForModel(tc.ctx, &group, tc.session, "gemini-2.5-flash")
		require.Error(t, err)
		require.Nil(t, account)
		require.True(t, queriedGroup)
	}
}

func TestSimpleModeGroupIsolationPreviousResponse(t *testing.T) {
	ctx := context.Background()
	group := int64(20)
	foreign := Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true}
	store := NewOpenAIWSStateStore(&schedulerTestGatewayCache{})
	svc := &OpenAIGatewayService{
		cfg:                &config.Config{RunMode: config.RunModeSimple, SimpleMode: config.SimpleModeConfig{GroupIsolation: true}},
		accountRepo:        schedulerTestOpenAIAccountRepo{accounts: []Account{foreign}},
		openaiWSStateStore: store,
	}
	const responseID = "resp_pre_isolation"
	require.NoError(t, store.BindResponseAccount(ctx, group, responseID, foreign.ID, time.Hour))
	selection, err := svc.SelectAccountByPreviousResponseID(ctx, &group, responseID, "gpt-5.1", nil, false)
	require.NoError(t, err)
	require.Nil(t, selection)
	// 同时清除本地与共享缓存中的旧绑定，后续续接不能再次选中该账号。
	bound, err := store.GetResponseAccount(ctx, group, responseID)
	require.NoError(t, err)
	require.Zero(t, bound)
}

func TestSimpleModeGroupIsolationRechecksHydratedAccount(t *testing.T) {
	group := int64(20)
	candidate := &Account{ID: 1, GroupIDs: []int64{group}}
	cache := &snapshotHydrationCache{accounts: map[int64]*Account{1: {ID: 1, GroupIDs: []int64{10}}}}
	cfg := &config.Config{RunMode: config.RunModeSimple, SimpleMode: config.SimpleModeConfig{GroupIsolation: true}}
	svc := &GatewayService{cfg: cfg, schedulerSnapshot: NewSchedulerSnapshotService(cache, nil, nil, nil, cfg)}
	released := 0
	selection, err := svc.newSelectionResult(context.Background(), &group, candidate, true, func() { released++ }, nil)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	require.Nil(t, selection)
	require.Equal(t, 1, released)
}
