package service

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 使用模拟清单验证同步、凭据绑定和公开别名的完整读取路径。
func TestCodexCatalogSyncAndAccountBinding(t *testing.T) {
	const manifest = `{"models":[
      {"slug":"gpt-6.3-astra","display_name":" GPT 6.3 ","context_window":260000,"max_context_window":1050000,
       "input_modalities":["text/plain","image/png","image/jpeg"],"service_tiers":[{"id":"priority","name":"Fast","private_key":"not-public"},{"id":"priority"}],"instructions":"private-instructions","model_messages":"hidden"},
      {"slug":"test-model","context_window":"800","max_context_window":-1,"display_name":false},
      {"slug":"only-max","context_window":1.5,"max_context_window":32000}]}`
	upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(manifest))}}
	svc := &AccountTestService{cfg: upstreamModelSyncTestConfig(), httpUpstream: upstream}
	account := Account{ID: 112, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		"access_token": "test-token", "chatgpt_account_id": "workspace-a", "model_mapping": map[string]any{"assistant": "gpt-6.3-astra", "draw": "gpt-image-2"},
	}}
	result, err := svc.SyncUpstreamModelCatalog(t.Context(), &account)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"gpt-6.3-astra", "test-model", "only-max"}, result.Models)
	meta := result.Metadata["gpt-6.3-astra"]
	require.Equal(t, "GPT 6.3", meta.DisplayName)
	require.Equal(t, []CodexServiceTier{{ID: "priority", Name: "Fast"}}, meta.ServiceTiers)
	require.EqualValues(t, 260000, meta.ContextWindow)
	require.EqualValues(t, 1050000, meta.MaxContextWindow)
	require.ElementsMatch(t, []string{"text", "image"}, meta.InputModalities)
	require.NotContains(t, result.Metadata, "test-model")
	require.Zero(t, result.Metadata["only-max"].ContextWindow)
	require.EqualValues(t, 32000, result.Metadata["only-max"].MaxContextWindow)
	saved, err := json.Marshal(account.Extra)
	require.NoError(t, err)
	require.NotContains(t, string(saved), "private-instructions")
	require.NotContains(t, string(saved), "model_messages")
	require.NotContains(t, string(saved), "test-token")
	ids, info := OpenAIAccountTestCatalog(t.Context(), &account, []string{"gpt-6.3-astra", "assistant", "gpt-image-1"})
	require.ElementsMatch(t, []string{"gpt-6.3-astra", "assistant", "draw"}, ids)
	require.True(t, info["draw"].Image)
	require.Equal(t, "GPT 6.3", info["gpt-6.3-astra"].DisplayName)
	require.Empty(t, info["assistant"].DisplayName)
	require.Equal(t, meta.ServiceTiers, info["assistant"].ServiceTiers)
	require.EqualValues(t, 260000, info["assistant"].ContextWindow)
	account.Credentials["chatgpt_account_id"] = "workspace-b"
	_, stale := OpenAIAccountTestCatalog(t.Context(), &account, ids)
	require.Zero(t, stale["assistant"].ContextWindow)
	require.Zero(t, stale["assistant"].MaxContextWindow)
}

// 目录别名只继承允许路线的最小窗口，禁图或白名单限制不能由静态目录补回。
func TestCodexCatalogGroupChannelAndKeyScopes(t *testing.T) {
	group := &Group{ID: 441, Platform: PlatformOpenAI, Status: StatusActive, AllowImageGeneration: true}
	mk := func(id, window int64) Account {
		a := Account{ID: id, Status: StatusActive, Schedulable: true, GroupIDs: []int64{group.ID}, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Credentials: map[string]any{"access_token": "token", "model_mapping": map[string]any{"writer": "gpt-6.3-astra", "illustrator": "gpt-image-2", "gpt-image-fake": "gpt-6.3-astra"}}}
		a.Extra = map[string]any{UpstreamModelMetadataExtraKey: UpstreamModelMetadataSnapshot{
			Source: "upstream", Binding: inputCatalogBinding(&a), Models: map[string]UpstreamModelMetadata{
				"gpt-6.3-astra": {DisplayName: "internal", ContextWindow: window, MaxContextWindow: window * 2},
			}}}
		return a
	}
	accounts := []Account{mk(101, 240000), mk(102, 120000)}
	ch := Channel{ID: 9, Status: StatusActive, ModelMapping: map[string]map[string]string{PlatformOpenAI: {"public": "writer", "art": "illustrator"}}}
	gw := &GatewayService{accountRepo: &modelsListAccountRepoStub{byGroup: map[int64][]Account{group.ID: accounts}}, channelService: newRequestableModelsChannelService(group.ID, group.Platform, ch)}
	key := &APIKey{ModelMapping: map[string]string{"my-model": "public"}}
	catalog := make(CodexModelCatalog)
	result := gw.ResolveOpenAIModelCatalog(t.Context(), group, catalog)
	ids := RequestableModelIDs(result.Models)
	require.Contains(t, ids, "public")
	require.NotContains(t, ids, "gpt-6.3-astra")
	require.NotContains(t, ids, "gpt-image-2")
	require.NotContains(t, ids, "gpt-image-fake")
	require.Contains(t, ids, "art")
	require.True(t, catalog["art"].Image)
	require.Equal(t, CodexModelInfo{ContextWindow: 120000, MaxContextWindow: 240000}, catalog.ForKey(key, "my-model"))
	gw.accountRepo = &smartRoutingAccountRepo{accounts: map[int64][]Account{group.ID: accounts}}
	smart := NewSmartRoutingService(gw, nil)
	smartCatalog := make(CodexModelCatalog)
	smartIDs, err := smart.ResolveSmartRoutingCatalog(t.Context(), group, smartCatalog)
	require.NoError(t, err)
	require.Contains(t, smartIDs, "art")
	require.NotContains(t, smartIDs, "gpt-image-fake")
	require.True(t, smartCatalog["art"].Image)
	require.Equal(t, catalog["public"], smartCatalog["public"])
	group.AllowImageGeneration = false
	smartIDs, err = smart.ResolveSmartRoutingCatalog(t.Context(), group, make(CodexModelCatalog))
	require.NoError(t, err)
	require.NotContains(t, smartIDs, "art")
	require.NotContains(t, smartIDs, "illustrator")
	accounts[1].Extra = nil
	gw.accountRepo = &modelsListAccountRepoStub{byGroup: map[int64][]Account{group.ID: accounts}}
	catalog = make(CodexModelCatalog)
	ids = RequestableModelIDs(gw.ResolveOpenAIModelCatalog(t.Context(), group, catalog).Models)
	require.NotContains(t, ids, "art")
	require.NotContains(t, ids, "illustrator")
	require.Zero(t, catalog["public"].ContextWindow)
	require.Zero(t, catalog["public"].MaxContextWindow)
}

// 比较普通与智能 Key 的窗口、别名及实际选组。未满足固定条件的账号不能影响合格账号的窗口。
func TestCodexCatalogIdentityRequirements(t *testing.T) {
	const model = "gpt-6.3-astra"
	account := func(id, window int64, privacy bool) Account {
		a := Account{ID: id, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true,
			Credentials: map[string]any{"access_token": "fixture", "model_whitelist": []any{model}}}
		a.Extra = map[string]any{UpstreamModelMetadataExtraKey: UpstreamModelMetadataSnapshot{
			Source: "upstream", Binding: inputCatalogBinding(&a),
			Models: map[string]UpstreamModelMetadata{model: {ContextWindow: window, MaxContextWindow: window * 2}},
		}}
		if privacy {
			a.Extra["privacy_mode"] = PrivacyModeTrainingOff
		}
		return a
	}
	eligible := account(1, 240000, true)
	unconfirmed := account(2, 64000, false)
	unconfirmed.Credentials["model_mapping"] = map[string]any{"other-alias": model}
	apiKey := Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{"model_whitelist": []any{model}, "model_mapping": map[string]any{"other-alias": model}}}
	paused := account(4, 128000, true)
	paused.Schedulable = false
	for _, tc := range []struct {
		name                        string
		accounts                    []Account
		privacy, oauth, schedulable bool
		window                      int64
	}{
		{"仅未确认隐私账号", []Account{unconfirmed}, true, false, false, 0},
		{"混合隐私设置", []Account{unconfirmed, eligible}, true, false, true, 240000},
		{"仅接受OAuth", []Account{apiKey, eligible}, false, true, true, 240000},
		{"仅有不合格的APIKey", []Account{apiKey}, false, true, false, 0},
		{"临时停调保留已声明能力", []Account{paused}, true, true, false, 128000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := &Group{ID: 42, Platform: PlatformOpenAI, Status: StatusActive, RequirePrivacySet: tc.privacy, RequireOAuthOnly: tc.oauth}
			byGroup := map[int64][]Account{group.ID: tc.accounts}
			ordinary := &GatewayService{accountRepo: &modelsListAccountRepoStub{byGroup: byGroup}}
			ordinaryMeta := make(CodexModelCatalog)
			ordinaryIDs := RequestableModelIDs(ordinary.ResolveOpenAIModelCatalog(t.Context(), group, ordinaryMeta).Models)
			smart := NewSmartRoutingService(&GatewayService{accountRepo: &smartRoutingAccountRepo{accounts: byGroup}}, nil)
			smartMeta := make(CodexModelCatalog)
			smartIDs, err := smart.ResolveSmartRoutingCatalog(t.Context(), group, smartMeta)
			require.NoError(t, err)
			require.ElementsMatch(t, ordinaryIDs, smartIDs)
			require.Equal(t, ordinaryMeta, smartMeta)
			require.NotContains(t, smartIDs, "other-alias")
			if tc.window == 0 {
				require.Empty(t, smartIDs)
			} else {
				require.Contains(t, smartIDs, model)
			}
			require.Equal(t, tc.window, smartMeta[model].ContextWindow)
			require.Equal(t, tc.window*2, smartMeta[model].MaxContextWindow)
			availability, err := smart.EvaluateSmartRoutingGroup(t.Context(), group, model, "/v1/responses")
			require.NoError(t, err)
			require.True(t, availability.HasModel)
			require.Equal(t, tc.schedulable, availability.Schedulable)
		})
	}
}

// 未限制的 OAuth 账号从本地可用清单补图，关闭分组生图或限制白名单后不能补回。
// API Key 列表不得沿用同组历史 OAuth 元数据。
func TestCodexCatalogImageConditions(t *testing.T) {
	group := &Group{ID: 444, Platform: PlatformOpenAI, Status: StatusActive, AllowImageGeneration: true}
	for _, tc := range []struct {
		name, kind                  string
		enabled, limited, wantImage bool
	}{
		{"可用", AccountTypeOAuth, true, false, true},
		{"关闭生图", AccountTypeOAuth, false, false, false},
		{"仅文本白名单", AccountTypeOAuth, true, true, false},
		{"仅 API Key", AccountTypeAPIKey, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group.AllowImageGeneration = tc.enabled
			a := Account{ID: 88, Platform: PlatformOpenAI, Type: tc.kind, Credentials: map[string]any{"access_token": "fixture"}}
			if tc.limited {
				a.Credentials["model_whitelist"] = []any{"gpt-6.3-astra"}
			}
			gw := &GatewayService{accountRepo: &modelsListAccountRepoStub{byGroup: map[int64][]Account{group.ID: {a}}}}
			catalog := make(CodexModelCatalog)
			ids := RequestableModelIDs(gw.ResolveOpenAIModelCatalog(t.Context(), group, catalog).Models)
			require.Contains(t, ids, "gpt-6.3-astra")
			if tc.wantImage {
				require.Contains(t, ids, "gpt-image-2")
			} else {
				require.NotContains(t, ids, "gpt-image-2")
			}
			require.Equal(t, tc.wantImage, catalog["gpt-image-2"].Image)
		})
	}
}

func TestCodexCatalogCommonServiceTiers(t *testing.T) {
	catalog := make(CodexModelCatalog)
	catalog.Merge("model", CodexModelInfo{ServiceTiers: []CodexServiceTier{{ID: "priority", Name: "Fast"}, {ID: "ultrafast"}}})
	catalog.Merge("model", CodexModelInfo{ServiceTiers: []CodexServiceTier{{ID: "priority", Name: "Priority"}}})
	require.Equal(t, []CodexServiceTier{{ID: "priority", Name: "Fast"}}, catalog["model"].ServiceTiers)
	// 未知账号不能继承其他账号声明的优先档。
	catalog.Merge("model", CodexModelInfo{})
	require.NotNil(t, catalog["model"].ServiceTiers)
	require.Empty(t, catalog["model"].ServiceTiers)
}
