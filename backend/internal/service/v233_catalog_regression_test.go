package service

import (
	"context"
	"testing"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/config"
	gocache "github.com/patrickmn/go-cache"
	"github.com/stretchr/testify/require"
)

type scopedCatalogAccountRepo struct{ *modelsListAccountRepoStub }

func (r *scopedCatalogAccountRepo) ListSchedulableByGroupIDAndPlatform(ctx context.Context, id int64, platform string) ([]Account, error) {
	rows, err := r.ListSchedulableByGroupID(ctx, id)
	return filterRequestableModelAccounts(rows, platform), err
}

// 先用普通 Key 命中共享池，再用复合和智能 Key 读取同一目录，检查数据库、快照和粘性选择是否一致。
func TestV233SharedPoolCatalogMatchesScheduling(t *testing.T) {
	ctx := context.Background()
	groupID := int64(19)
	makeAccount := func(id int64, model string) Account {
		return Account{ID: id, GroupIDs: []int64{id}, Status: StatusActive, Schedulable: true, Platform: PlatformOpenCodeGo, Type: AccountTypeAPIKey,
			Credentials: map[string]any{"model_mapping": map[string]any{model: model}}}
	}
	a, b := makeAccount(groupID, "local"), makeAccount(20, "other")
	repo := &scopedCatalogAccountRepo{&modelsListAccountRepoStub{byGroup: map[int64][]Account{groupID: {a}}, all: []Account{a, b}}}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	gateway := &GatewayService{cfg: cfg, accountRepo: repo, modelsListCache: gocache.New(time.Minute, 0), modelsListCacheTTL: time.Minute}
	openAI := &OpenAIGatewayService{cfg: cfg, accountRepo: repo}
	gemini := &GeminiMessagesCompatService{cfg: cfg}
	snapshot := &SchedulerSnapshotService{cfg: cfg}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want []string
	}{
		{"normal", ctx, []string{"local", "other"}},
		{"composite", WithCompositeAccountScope(ctx), []string{"local"}},
		{"smart", WithSmartRoutingScope(ctx), []string{"local"}},
		{"normal_again", ctx, []string{"local", "other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			models := gateway.GetAvailableModels(tc.ctx, &groupID, PlatformOpenCodeGo)
			require.ElementsMatch(t, tc.want, models)
			selected, err := openAI.listSchedulableAccounts(tc.ctx, &groupID, PlatformOpenCodeGo)
			require.NoError(t, err)
			require.Len(t, selected, len(tc.want))
			require.Equal(t, a.ID, selected[0].ID)
			require.Equal(t, len(tc.want) == 2, openAI.openAIAccountMatchesSchedulingGroup(tc.ctx, &b, &groupID))
			require.Len(t, snapshot.filterScheduleScope(tc.ctx, repo.all, &groupID), len(tc.want))
			require.Len(t, repo.all, 2)
		})
	}
	// 即使旧会话传入另一个组的账号，也要按最终归属复查。
	scoped := WithCompositeAccountScope(ctx)
	for _, hydrate := range []func(context.Context, *int64, *Account) (*Account, error){gateway.hydrateSelectedAccount, openAI.hydrateSelectedAccount, gemini.hydrateSelectedAccount} {
		_, err := hydrate(scoped, &groupID, &b)
		require.ErrorIs(t, err, ErrNoAvailableAccounts)
		_, err = hydrate(scoped, &groupID, &a)
		require.NoError(t, err)
	}
}

// 复合 Key 仍允许经过用户授权的显式回退，但回退后仅能使用目标分组的账号。
func TestV233CompositeAuthorizedFallbackScope(t *testing.T) {
	id := int64(7)
	key := &APIKey{IsComposite: true, User: &User{ID: 3, Status: StatusActive}, Group: &Group{ID: 5, ClaudeCodeOnly: true, FallbackGroupID: &id}}
	target := &Group{ID: id, Status: StatusActive}
	ctx := WithGatewayFallbackAccess(WithCompositeAccountScope(context.Background()), key, nil, func(context.Context, int64) (*Group, error) { return target, nil })
	chain, err := GatewayFallbackChain(ctx, &key.Group.ID)
	require.NoError(t, err)
	require.Equal(t, []*Group{target}, chain)
	s := &SchedulerSnapshotService{cfg: &config.Config{RunMode: config.RunModeSimple}}
	accounts := []Account{{ID: 1, GroupIDs: []int64{5}}, {ID: 2, GroupIDs: []int64{7}}}
	require.Equal(t, accounts[1:], s.filterScheduleScope(ctx, accounts, &chain[0].ID))
	_, err = GatewayFallbackChain(WithSmartRoutingScope(ctx), &key.Group.ID)
	require.ErrorIs(t, err, ErrClaudeCodeOnly)
}
