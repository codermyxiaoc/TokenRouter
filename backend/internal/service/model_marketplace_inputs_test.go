package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 管理员模型同步沿用当前配置版本，保留合法账号客户端信息，不让旧版本与查询参数分离。
func TestMarketplaceOAuthCatalogIdentity(t *testing.T) {
	SetCodexCanonicalUserAgentResolver(func() string { return "codex_cli_rs/0.200.1 (Linux; x86_64) terminal" })
	t.Cleanup(func() { SetCodexCanonicalUserAgentResolver(nil) })
	svc := &AccountTestService{cfg: upstreamModelSyncTestConfig()}
	req, err := svc.buildUpstreamModelsRequest(context.Background(), &Account{
		Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "access", "user_agent": "codex_cli_rs/0.158.0 (Mac OS X 14.0; arm64) iTerm"},
	})
	require.NoError(t, err)
	require.Equal(t, "0.200.1", req.URL.Query().Get("client_version"))
	require.Equal(t, req.URL.Query().Get("client_version"), req.Header.Get("Version"))
	require.Contains(t, req.Header.Get("User-Agent"), "codex_cli_rs/0.200.1 (Mac OS X 14.0; arm64)")
}

// 公开别名、渠道型号和实际部署不同，能力必须读取最后一层，且不扩展任何准入范围。
func TestMarketplaceDeclaredImageInputUsesEligibleTargets(t *testing.T) {
	group := &Group{ID: 101, Platform: PlatformOpenAI}
	channel := Channel{ID: 1, Status: StatusActive, BillingModelSource: BillingModelSourceChannelMapped,
		ModelMapping: map[string]map[string]string{PlatformOpenAI: {"public": "route"}}}
	gateway := &GatewayService{channelService: newRequestableModelsChannelService(group.ID, group.Platform, channel)}
	service := &ModelMarketplaceService{gatewayService: gateway}
	account := Account{ID: 1, Platform: group.Platform, Type: AccountTypeAPIKey, Credentials: map[string]any{
		"base_url": "https://relay.example", "model_mapping": map[string]any{"route": "private-deploy"},
	}, Extra: map[string]any{ImageInputModelsExtraKey: []any{" Private-Deploy ", "not-exposed", nil, 42}}}
	other := Account{ID: 2, Platform: group.Platform, Type: AccountTypeAPIKey, Credentials: map[string]any{
		"model_mapping": map[string]any{"route": "other-target"},
	}, Extra: map[string]any{ImageInputModelsExtraKey: []string{"public", "route"}}}
	check := func(accounts []Account, inputs ...string) {
		t.Helper()
		models := service.listPublicModelsForGroupWithAccounts(context.Background(), group, accounts)
		found := false
		for _, model := range models {
			require.NotContains(t, []string{"not-exposed", "private-deploy", "other-target"}, model.ID)
			if model.ID == "public" {
				found = true
				require.Equal(t, inputs, model.InputModalities)
				require.Equal(t, []string{"text"}, model.OutputModalities)
			}
		}
		require.True(t, found)
	}
	check([]Account{account}, "text", "image")
	check([]Account{other, account}, "text")
	check([]Account{account, other}, "text")
	other.Extra[ImageInputModelsExtraKey] = []string{"other-target"}
	check([]Account{other, account}, "text", "image")
	other.Credentials["model_whitelist"] = []any{"unrelated"}
	other.Extra = nil
	check([]Account{account, other}, "text", "image")
}

// 仅在官方端点和已知型号上推断缺失的模态，保留已有输出类型。
func TestMarketplaceAccountInputFallbacks(t *testing.T) {
	for _, tc := range []struct {
		platform, kind, target, base, responses string
		want                                    []string
	}{
		{PlatformCommandCode, AccountTypeAPIKey, "deepseek/deepseek-v4.1-flash", "", "", []string{"text", "image"}},
		{PlatformCommandCode, AccountTypeAPIKey, "deepseek-v4.1-flash", DefaultCommandCodeBaseURL + "/", "", []string{"text", "image"}},
		{PlatformCommandCode, AccountTypeAPIKey, "deepseek-v4.1-flash", "", "https://relay.example", []string{"text"}},
		{PlatformCommandCode, AccountTypeAPIKey, "deepseek-v4.1-flash", "https://relay.example", "", []string{"text"}},
		{PlatformCommandCode, AccountTypeAPIKey, "unknown", "", "", nil},
		{PlatformOpenAI, AccountTypeAPIKey, "gpt-6.3-astra", "", "", []string{"text", "image", "audio"}},
		{PlatformOpenAI, AccountTypeOAuth, "gpt-6.3-astra-2026-12-11", "", "", []string{"text", "image", "audio"}},
		{PlatformOpenAI, AccountTypeAPIKey, "gpt-6.3-astra", "https://relay.example", "", []string{"text", "image"}},
	} {
		t.Run(tc.target+tc.base+tc.responses, func(t *testing.T) {
			account := &Account{Platform: tc.platform, Type: tc.kind, Credentials: map[string]any{
				"base_url": tc.base, "api_base_urls": map[string]any{APIProtocolResponses: tc.responses},
			}}
			inputs := newMarketplaceInputCatalog()
			inputs.observe("public", account, tc.target)
			in, _ := inputs.models["public"].apply(nil, nil)
			require.Equal(t, tc.want, in)
			if tc.target == "gpt-6.3-astra" && tc.base != "" {
				in, out := inputs.models["public"].apply([]string{"text", "image", "audio"}, []string{"text"})
				require.Equal(t, tc.want, in)
				require.Equal(t, []string{"text"}, out)
			}
		})
	}
}

// 官方模型被强制走 Chat 时，不能再用通用价卡声称支持原生音频。
func TestMarketplaceAstraAudioRequiresResponses(t *testing.T) {
	const target = "gpt-6.3-astra"
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Extra: map[string]any{"openai_text_route_mode": "force_chat_completions"}}
	inputs := newMarketplaceInputCatalog()
	inputs.observe("public", account, target)
	in, _ := inputs.models["public"].apply([]string{"text", "image", "audio"}, []string{"text"})
	require.Equal(t, []string{"text", "image"}, in)
}

// 管理员同步复用原始列表，不因缺失、非法模态而丢失型号，不把响应中的私有字段写入快照。
func TestMarketplaceSyncedInputCatalog(t *testing.T) {
	const target = "deepseek-v4.1-flash"
	a := &Account{ID: 1, Platform: PlatformCommandCode, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "key"}}
	repo := &accountServiceTestRepo{accounts: map[int64]*Account{a.ID: a}}
	upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader(`{"data":[
			{"id":"deepseek-v4.1-flash","input_modalities":["TEXT"],"secret":"never-store"},
			{"id":"other","modalities":{"input":["Image","text","image","bad"]}},
			{"id":"bad","input_modalities":"wrong"}
		]}`))}}
	svc := &AccountTestService{cfg: upstreamModelSyncTestConfig(), httpUpstream: upstream, accountRepo: repo}
	catalog, err := svc.SyncUpstreamModelCatalog(context.Background(), a)
	require.NoError(t, err)
	require.Len(t, upstream.requests, 1)
	require.ElementsMatch(t, []string{target, "other", "bad"}, catalog.Models)
	require.Equal(t, []string{"text", "image"}, catalog.Metadata["other"].InputModalities)
	require.NotContains(t, catalog.Metadata, "bad")
	require.Len(t, repo.updates[a.ID], 1)
	require.Contains(t, repo.updates[a.ID][0], UpstreamModelMetadataExtraKey)
	require.NotContains(t, repo.updates[a.ID][0][UpstreamModelMetadataExtraKey].(map[string]any)["models"].(map[string]any)[target], "secret")
	check := func(want ...string) {
		t.Helper()
		inputs := newMarketplaceInputCatalog()
		inputs.observe("public", a, target)
		in, _ := inputs.models["public"].apply([]string{"text", "image"}, []string{"text"})
		require.Equal(t, want, in)
	}
	check("text")
	a.Extra[ImageInputModelsExtraKey] = []any{target}
	check("text", "image")
	delete(a.Extra, ImageInputModelsExtraKey)
	a.Credentials["api_key"] = "new-key"
	require.Empty(t, loadAccountInputs(a).synced)
	check("text", "image")
}

// 管理员只能写图片声明，创建、批量和增量更新均不能把自带快照混入模型同步结果。
func TestMarketplaceInputAdminExtraBoundary(t *testing.T) {
	ctx := context.Background()
	repo := &accountServiceTestRepo{}
	admin := &adminServiceImpl{accountRepo: &accountServiceAdminTestRepo{repo}}
	extra := func(name string) map[string]any {
		return map[string]any{
			ImageInputModelsExtraKey:      []any{name},
			UpstreamModelMetadataExtraKey: map[string]any{"source": "forged"},
		}
	}
	a, err := admin.CreateAccount(ctx, &CreateAccountInput{
		Name: "test", Platform: PlatformOpenAI, Type: AccountTypeAPIKey, SkipDefaultGroupBind: true,
		Credentials: map[string]any{"api_key": "key"}, Extra: extra("created"),
	})
	require.NoError(t, err)
	require.True(t, loadAccountInputs(a).declared["created"])
	require.NotContains(t, a.Extra, UpstreamModelMetadataExtraKey)
	_, err = admin.BulkUpdateAccounts(ctx, &BulkUpdateAccountsInput{AccountIDs: []int64{a.ID}, Extra: extra("bulk")})
	require.NoError(t, err)
	require.Len(t, repo.bulkUpdates, 1)
	require.Equal(t, []any{"bulk"}, repo.bulkUpdates[0].Extra[ImageInputModelsExtraKey])
	require.NotContains(t, repo.bulkUpdates[0].Extra, UpstreamModelMetadataExtraKey)
	require.NoError(t, admin.UpdateAccountExtra(ctx, a.ID, extra("merged")))
	require.True(t, loadAccountInputs(a).declared["merged"])
	require.NotContains(t, a.Extra, UpstreamModelMetadataExtraKey)
	actual := map[string]any{"source": "upstream"}
	a.Extra[UpstreamModelMetadataExtraKey] = actual
	updated, err := admin.UpdateAccount(ctx, a.ID, &UpdateAccountInput{Extra: extra("edited")})
	require.NoError(t, err)
	require.True(t, loadAccountInputs(updated).declared["edited"])
	require.Equal(t, actual, updated.Extra[UpstreamModelMetadataExtraKey])
	_, replace := NormalizeDeprecatedAccountExtraUpdate(map[string]any{UpstreamModelMetadataExtraKey: actual})
	require.False(t, replace)
}
