//go:build unit

package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/pkg/claude"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// newBedrockRoutingTestAccount 使用虚构凭据构造可调度账号，测试不会访问真实 AWS。
func newBedrockRoutingTestAccount(id int64, region string, forceGlobal bool) Account {
	account := Account{
		ID: id, Platform: PlatformAnthropic, Type: AccountTypeBedrock,
		Status: StatusActive, Schedulable: true, Concurrency: 5, Priority: int(id),
		Credentials: map[string]any{
			"aws_region": region, "auth_mode": "sigv4",
			"aws_access_key_id": "test-akid", "aws_secret_access_key": "test-secret",
		},
	}
	if forceGlobal {
		account.Credentials["aws_force_global"] = "true"
	}
	return account
}

func newBedrockRoutingTestContext() *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	return c
}

func newBedrockRoutingTestUpstream() *httpUpstreamRecorder {
	return &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"test-message","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)),
	}}
}

// 正式转发与管理员测试必须使用相同 ID；全局推理不改变来源端点和 SigV4 签名范围。
func TestBedrockRegionRouting_ForwardAndAccountTestUseSameRoute(t *testing.T) {
	for _, tc := range []struct {
		name, model, region, wantID string
		global                      bool
	}{
		{name: "5.6 印度地域", model: "claude-sonnet-5-6", region: "ap-south-2", wantID: "in.anthropic.claude-sonnet-5-6"},
		{name: "5.6 欧洲全局", model: "claude-opus-5-6", region: "eu-central-1", global: true, wantID: "global.anthropic.claude-opus-5-6"},
		{name: "5.6 显式全局", model: "global.anthropic.claude-sonnet-5-6", region: "us-east-1", wantID: "global.anthropic.claude-sonnet-5-6"},
		{name: "大阪地域", model: "claude-opus-4-7", region: "ap-northeast-3", wantID: "jp.anthropic.claude-opus-4-7"},
		{name: "墨尔本地域", model: "claude-opus-4-7", region: "ap-southeast-4", wantID: "au.anthropic.claude-opus-4-7"},
		{name: "东京全局", model: "claude-sonnet-5", region: " ap-northeast-1 ", global: true, wantID: "global.anthropic.claude-sonnet-5"},
	} {
		for _, authMode := range []string{"sigv4", "apikey"} {
			t.Run(tc.name+"/"+authMode, func(t *testing.T) {
				account := newBedrockRoutingTestAccount(1, tc.region, tc.global)
				account.Credentials["auth_mode"] = authMode
				account.Credentials["api_key"] = "test-api-key"
				before, err := json.Marshal(account.Credentials)
				require.NoError(t, err)
				parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(`{"model":"`+tc.model+`","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`)), PlatformAnthropic)
				require.NoError(t, err)
				forwardUpstream := newBedrockRoutingTestUpstream()
				gateway := &GatewayService{httpUpstream: forwardUpstream, cfg: testConfig()}
				result, err := gateway.forwardBedrock(context.Background(), newBedrockRoutingTestContext(), &account, parsed, time.Now())
				require.NoError(t, err)
				require.Equal(t, tc.wantID, result.UpstreamModel)
				require.Equal(t, tc.model, result.Model)

				testUpstream := newBedrockRoutingTestUpstream()
				accountTester := &AccountTestService{httpUpstream: testUpstream, cfg: testConfig()}
				err = accountTester.testBedrockAccountConnection(newBedrockRoutingTestContext(), context.Background(), &account, tc.model, "hello")
				require.NoError(t, err)
				// 普通与 Bedrock 连接测试须遵循所选模型的采样能力。
				claudeProbe, err := createTestPayloadWithPrompt(tc.model, "hello")
				require.NoError(t, err)
				_, hasTemperature := claudeProbe["temperature"]
				require.Equal(t, !claude.RejectsTemperature(tc.model), hasTemperature)
				var bedrockProbe map[string]any
				require.NoError(t, json.Unmarshal(testUpstream.lastBody, &bedrockProbe))
				_, hasTemperature = bedrockProbe["temperature"]
				require.Equal(t, !claude.RejectsTemperature(tc.wantID), hasTemperature)
				for _, upstream := range []*httpUpstreamRecorder{forwardUpstream, testUpstream} {
					require.Len(t, upstream.requests, 1)
					require.Equal(t, "bedrock-runtime."+strings.TrimSpace(tc.region)+".amazonaws.com", upstream.lastReq.URL.Host)
					require.Equal(t, "/model/"+tc.wantID+"/invoke", upstream.lastReq.URL.Path)
					if authMode == "apikey" {
						require.Equal(t, "Bearer test-api-key", upstream.lastReq.Header.Get("Authorization"))
					} else {
						require.Contains(t, upstream.lastReq.Header.Get("Authorization"), "/"+strings.TrimSpace(tc.region)+"/bedrock/aws4_request")
					}
				}
				after, err := json.Marshal(account.Credentials)
				require.NoError(t, err)
				require.Equal(t, before, after)
			})
		}
	}
}

// 无有效路由时不调用上游或写账号状态，管理员仅在确有全局能力时收到开启提示。
func TestBedrockRegionRouting_InvalidRouteStopsBeforeUpstream(t *testing.T) {
	for _, tc := range []struct {
		name, model, region string
		global, hint        bool
	}{
		{name: "5.6 欧洲无地域", model: "claude-opus-5-6", region: "eu-central-1", hint: true},
		{name: "5.6 GovCloud 不可全球", model: "claude-sonnet-5-6", region: "us-gov-east-1", global: true},
		{name: "可启用全局", model: "claude-sonnet-5", region: "ap-northeast-1", hint: true},
		{name: "型号不支持全局", model: "claude-opus-4-1", region: "us-east-1", global: true},
		{name: "区域未核实", model: "claude-opus-5", region: "ap-northeast-99"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := newBedrockRoutingTestAccount(1, tc.region, tc.global)
			upstream := &httpUpstreamRecorder{}
			gateway := &GatewayService{httpUpstream: upstream}
			parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(`{"model":"`+tc.model+`","messages":[{"role":"user","content":"hello"}]}`)), PlatformAnthropic)
			require.NoError(t, err)
			_, err = gateway.forwardBedrock(context.Background(), newBedrockRoutingTestContext(), &account, parsed, time.Now())
			require.Error(t, err)
			require.NotContains(t, err.Error(), tc.region)
			accountTester := &AccountTestService{httpUpstream: upstream}
			err = accountTester.testBedrockAccountConnection(newBedrockRoutingTestContext(), context.Background(), &account, tc.model, "")
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.region)
			if tc.hint {
				require.Contains(t, err.Error(), "可开启“强制全局”")
			} else {
				require.NotContains(t, err.Error(), "可开启")
			}
			require.Empty(t, upstream.requests)
			require.Equal(t, StatusActive, account.Status)
			require.True(t, account.Schedulable)
		})
	}
}

// 区域本身支持两款模型时，目录、粘性选号及正式转发仍须执行账号白名单。
func TestBedrockRegionRouting_WhitelistAtEveryStage(t *testing.T) {
	const allowed, denied = "claude-sonnet-5-6", "claude-opus-5-6"
	groupID := int64(5220)
	restricted := newBedrockRoutingTestAccount(1, "us-east-1", false)
	restricted.Credentials["model_whitelist"] = []any{allowed}
	restricted.Credentials["model_mapping"] = map[string]any{"write": allowed, "analyze": denied}
	restricted.GroupIDs = []int64{groupID}
	restricted.AccountGroups = []AccountGroup{{AccountID: restricted.ID, GroupID: groupID}}
	catalog := &GatewayService{accountRepo: &modelsListAccountRepoStub{byGroup: map[int64][]Account{groupID: {restricted}}}}
	models := catalog.ResolveRequestableModels(t.Context(), &groupID, PlatformAnthropic)
	require.ElementsMatch(t, []string{allowed, "write"}, RequestableModelIDs(models.Models))

	// 已绑定账号不再允许目标时，应选择同组仍允许该型号的账号。
	other := newBedrockRoutingTestAccount(2, "us-east-1", false)
	other.Credentials["model_whitelist"] = []any{denied}
	other.GroupIDs = []int64{groupID}
	other.AccountGroups = []AccountGroup{{AccountID: other.ID, GroupID: groupID}}
	repo := &mockAccountRepoForPlatform{accounts: []Account{restricted, other}, accountsByID: map[int64]*Account{1: &restricted, 2: &other}}
	group := &Group{ID: groupID, Platform: PlatformAnthropic, Status: StatusActive, Hydrated: true}
	gateway := &GatewayService{accountRepo: repo, groupRepo: &mockGroupRepoForGateway{groups: map[int64]*Group{groupID: group}},
		cache: &mockGatewayCacheForPlatform{sessionBindings: map[string]int64{"sticky": 1}},
		cfg:   testConfig(), concurrencyService: NewConcurrencyService(&mockConcurrencyCache{})}
	selected, err := gateway.SelectAccountWithLoadAwareness(t.Context(), &groupID, "sticky", denied, nil, "", 0)
	require.NoError(t, err)
	require.NotNil(t, selected)
	if selected.ReleaseFunc != nil {
		defer selected.ReleaseFunc()
	}
	require.Equal(t, other.ID, selected.Account.ID)

	// 正式转发入口复查已获取的账号，拒绝时不发请求，也不记录上游故障。
	upstream := newBedrockRoutingTestUpstream()
	gateway.httpUpstream = upstream
	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(`{"model":"analyze","messages":[{"role":"user","content":"hello"}]}`)), PlatformAnthropic)
	require.NoError(t, err)
	_, err = gateway.forwardBedrock(t.Context(), newBedrockRoutingTestContext(), &restricted, parsed, time.Now())
	var failure *bedrockModelRoutingError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, bedrockRoutingModelRestricted, failure.Reason)
	require.NotContains(t, err.Error(), denied)
	tester := &AccountTestService{httpUpstream: upstream}
	err = tester.testBedrockAccountConnection(newBedrockRoutingTestContext(), t.Context(), &restricted, denied, "")
	require.ErrorContains(t, err, "白名单")
	require.Empty(t, upstream.requests)
	require.True(t, restricted.Schedulable)
}

// 地域不支持的粘性账号必须被跳过，账号筛选和错误诊断应使用相同的区域规则。
func TestBedrockRegionRouting_SchedulerAndDiagnosisAgree(t *testing.T) {
	groupID := int64(5200)
	invalid := newBedrockRoutingTestAccount(1, "ap-northeast-1", false)
	valid := newBedrockRoutingTestAccount(2, "us-east-1", false)
	for _, loadBatchEnabled := range []bool{false, true} {
		for _, withValid := range []bool{false, true} {
			name := "全部无效"
			if withValid {
				name = "存在有效账号"
			}
			if loadBatchEnabled {
				name += "批量负载"
			}
			t.Run(name, func(t *testing.T) {
				accounts := []Account{invalid}
				if withValid {
					accounts = append(accounts, valid)
				}
				repo := &mockAccountRepoForPlatform{accounts: accounts, accountsByID: map[int64]*Account{}}
				for i := range repo.accounts {
					repo.accounts[i].AccountGroups = []AccountGroup{{AccountID: repo.accounts[i].ID, GroupID: groupID}}
					repo.accountsByID[repo.accounts[i].ID] = &repo.accounts[i]
				}
				group := &Group{ID: groupID, Platform: PlatformAnthropic, Status: StatusActive, Hydrated: true}
				cfg := testConfig()
				cfg.Gateway.Scheduling.LoadBatchEnabled = loadBatchEnabled
				gateway := &GatewayService{
					accountRepo: repo, groupRepo: &mockGroupRepoForGateway{groups: map[int64]*Group{groupID: group}},
					cache: &mockGatewayCacheForPlatform{sessionBindings: map[string]int64{"sticky": 1}},
					cfg:   cfg, concurrencyService: NewConcurrencyService(&mockConcurrencyCache{}),
				}
				diagnosis := gateway.DiagnoseModelAvailabilityForPlatform(context.Background(), &groupID, "claude-sonnet-5", PlatformAnthropic)
				require.True(t, diagnosis.HasAccountsInPool)
				require.Equal(t, withValid, diagnosis.HasModelSupport)
				selected, err := gateway.SelectAccountWithLoadAwareness(context.Background(), &groupID, "sticky", "claude-sonnet-5", nil, "", 0)
				if withValid {
					require.NoError(t, err)
					require.Equal(t, valid.ID, selected.Account.ID)
					if selected.ReleaseFunc != nil {
						selected.ReleaseFunc()
					}
				} else {
					require.Error(t, err)
					require.Nil(t, selected)
				}
			})
		}
	}
}

// 模型广场通过公共模型解析器获得相同的区域可用性，不自行回退到默认目录。
func TestBedrockRegionRouting_MarketplaceUsesSharedResolution(t *testing.T) {
	groupID := int64(5201)
	for _, forceGlobal := range []bool{false, true} {
		name := "地域不可用"
		if forceGlobal {
			name = "全局可用"
		}
		t.Run(name, func(t *testing.T) {
			account := newBedrockRoutingTestAccount(1, "ap-northeast-1", forceGlobal)
			account.GroupIDs = []int64{groupID}
			account.AccountGroups = []AccountGroup{{AccountID: 1, GroupID: groupID}}
			// 同时映射一个本地区可用的型号：分组仍有可请求模型才会出现在广场，用来核对只移除不可用型号。
			account.Credentials["model_mapping"] = map[string]any{"client-alias": "claude-sonnet-5", "client-56": "claude-sonnet-5-6", "regional-alias": "claude-sonnet-4-20250514"}
			repo := &modelsListAccountRepoStub{all: []Account{account}, byGroup: map[int64][]Account{groupID: {account}}}
			gateway := &GatewayService{accountRepo: repo}
			models := gateway.ResolveRequestableModels(context.Background(), &groupID, PlatformAnthropic)
			if forceGlobal {
				require.Contains(t, RequestableModelIDs(models.Models), "client-alias")
			} else {
				require.NotContains(t, RequestableModelIDs(models.Models), "client-alias")
			}
			marketplace := NewModelMarketplaceService(
				&marketplaceGroupRepoStub{groups: []Group{{ID: groupID, Name: "Bedrock", Platform: PlatformAnthropic, Status: StatusActive, RateMultiplier: 1, ActiveAccountCount: 1}}},
				nil, gateway, NewBillingService(nil, nil), nil, nil, nil,
			)
			groups, err := marketplace.ListPublic(context.Background())
			require.NoError(t, err)
			require.Len(t, groups, 1)
			var publicModels []string
			for _, model := range groups[0].Models {
				publicModels = append(publicModels, model.ID)
			}
			// 其它可请求型号仍正常展示；只移除本地区不可用的型号及其别名。
			require.Contains(t, RequestableModelIDs(models.Models), "regional-alias")
			require.ElementsMatch(t, RequestableModelIDs(models.Models), publicModels)
			if forceGlobal {
				require.Contains(t, publicModels, "client-56")
			} else {
				require.NotContains(t, publicModels, "client-56")
			}
			if forceGlobal {
				require.Contains(t, publicModels, "client-alias")
			} else {
				require.NotContains(t, publicModels, "client-alias")
				require.NotContains(t, publicModels, "claude-sonnet-5")
			}
		})
	}
}
