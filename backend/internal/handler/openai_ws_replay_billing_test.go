//go:build unit

package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/TokenFlux/TokenRouter/internal/pkg/tlsfingerprint"
	"github.com/TokenFlux/TokenRouter/internal/server/middleware"
	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/TokenFlux/TokenRouter/internal/testutil"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 使用真实网关和本地 WS 连接。上游只在进程内模拟，第二次发送给 A 时返回无用量的 429。
type wsReplayBillingUpstream struct {
	service.HTTPUpstream
	mu      sync.Mutex
	calls   []string
	onLimit func()
}

func (u *wsReplayBillingUpstream) trace() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.calls...)
}
func (u *wsReplayBillingUpstream) Do(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	model := gjson.GetBytes(raw, "model").String()
	u.mu.Lock()
	u.calls = append(u.calls, fmt.Sprintf("%d/%s", id, model))
	n := len(u.calls)
	u.mu.Unlock()
	if n > 1 && id == 9901 {
		u.onLimit()
		return &http.Response{StatusCode: 429, Header: http.Header{"Content-Type": {"application/json"}, "Retry-After": {"60"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`))}, nil
	}
	data := fmt.Sprintf("data: "+`{"type":"response.completed","response":{"id":"resp_recheck_%d","model":%q,"output":[{"id":"msg_%d","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":100,"output_tokens":100}}}`+"\n\n", n, model, n)
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(data))}, nil
}
func (u *wsReplayBillingUpstream) DoWithTLS(req *http.Request, p string, id int64, n int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, p, id, n)
}

// 同一连接切换到 Key 别名并调价，第二轮故障转移必须按当轮型号选号，按发送前冻结的价格结算。
func TestOpenAIWSHTTPBridgeReplayPreservesTurnModelAndBilling(t *testing.T) {
	runWSReplayBilling(t, "")
}

// 首轮结束后更新权限或额度。第二轮应在发送上游之前结束，不能换号或再提交结算。
func TestOpenAIWSTurnBillingRecheck(t *testing.T) {
	for _, scenario := range []string{"密钥禁用", "密钥删除", "密钥过期", "密钥总额耗尽", "用户禁用", "分组停用", "取消专属权限", "余额耗尽", "指定订阅耗尽", "用户分钟限额"} {
		t.Run(scenario, func(t *testing.T) { runWSReplayBilling(t, scenario) })
	}
}

// 计数只反映首轮与新一轮准入，重放不会额外占用用户分钟额度。
type wsTurnRPM struct {
	service.UserRPMCache
	count atomic.Int32
}

func (r *wsTurnRPM) IncrementUserRPM(context.Context, int64) (int, error) {
	return int(r.count.Add(1)), nil
}

type wsTurnSubscriptionRepo struct {
	service.UserSubscriptionRepository
	current service.UserSubscription
}

func (s *wsTurnSubscriptionRepo) GetByID(context.Context, int64) (*service.UserSubscription, error) {
	sub := s.current
	return &sub, nil
}

func runWSReplayBilling(t *testing.T, scenario string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{RunMode: config.RunModeStandard}
	cfg.Default.RateMultiplier = 1
	cfg.Gateway.OpenAIWS.Enabled = true
	cfg.Gateway.OpenAIWS.APIKeyEnabled = true
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	cfg.Gateway.OpenAIWS.HTTPBridgeEnabled = true
	cfg.Gateway.MaxAccountSwitches = 3

	group := &service.Group{ID: 4201, Platform: service.PlatformOpenAI, Status: service.StatusActive, Hydrated: true, RateMultiplier: 3}
	key := &service.APIKey{
		ID: 1801, Key: "ws-replay-billing", UserID: 1701, Status: service.StatusActive, GroupID: &group.ID, Group: group,
		User: &service.User{ID: 1701, Status: service.StatusActive, RPMLimit: 2}, BillingMode: service.APIKeyBillingModeBalance,
		ModelMapping: map[string]string{"second-alias": "gpt-5.4"},
	}
	keys := &wsTurnMutableKeyRepo{key: key}
	subs := &wsTurnSubscriptionRepo{}
	var initialSub *service.UserSubscription
	if scenario == "指定订阅耗尽" {
		now, limit := time.Now(), 1.0
		initialSub = &service.UserSubscription{
			ID: 1501, UserID: key.User.ID, Status: service.SubscriptionStatusActive,
			StartsAt: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour), DailyWindowStart: &now, DailyLimitUSD: &limit,
			Plan: &service.SubscriptionPlan{GroupIDs: []int64{group.ID}},
		}
		key.BillingMode, key.PreferredSubscriptionID = service.APIKeyBillingModeSubscription, &initialSub.ID
		subs.current = *initialSub
	}
	setRate := func(rate float64) {
		nextKey, nextGroup := *key, *group
		nextGroup.RateMultiplier = rate
		nextKey.Group = &nextGroup
		keys.set(&nextKey)
	}
	account := func(id int64, priority int, models ...any) service.Account {
		return service.Account{
			ID: id, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
			Concurrency: 1, Priority: priority, GroupIDs: []int64{group.ID},
			Credentials: map[string]any{"api_key": "local-test", "model_whitelist": models},
			Extra:       map[string]any{"openai_apikey_responses_websockets_v2_enabled": true, "openai_apikey_responses_websockets_v2_mode": service.OpenAIWSIngressModeHTTPBridge},
		}
	}
	accounts := &openAIWSFailoverHandlerAccountRepoStub{accounts: []service.Account{
		account(9901, 1, "gpt-5.2", "gpt-5.4"),
		account(9902, 2, "gpt-5.4"),
	}}
	logs := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 4)}
	charges := &routingFocusBillingSink{}
	users := &cachedBillingUserRepo{balance: 100}
	rpm := &wsTurnRPM{}
	billing := service.NewBillingCacheService(nil, users, nil, nil, rpm, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	// 429 到达时再次调价，重放不得重新读取这个更晚的价格。
	upstream := &wsReplayBillingUpstream{onLimit: func() { setRate(8) }}
	gateway := service.NewOpenAIGatewayService(accounts, logs, charges, nil, nil, nil, testutil.NewRedisGatewayCache(t), cfg, nil, nil,
		service.NewBillingService(cfg, nil), service.NewRateLimitService(accounts, nil, cfg, nil, nil), billing, upstream, nil, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
	cache := &concurrencyCacheMock{
		acquireUserSlotFn:    func(context.Context, int64, int, string) (bool, error) { return true, nil },
		acquireAccountSlotFn: func(context.Context, int64, int, string) (bool, error) { return true, nil },
	}
	h := &OpenAIGatewayHandler{
		cfg: cfg, gatewayService: gateway, billingCacheService: billing, apiKeyService: service.NewAPIKeyService(keys, nil, nil, subs, nil, nil, cfg),
		concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatNone, time.Second), maxAccountSwitches: 3,
	}
	router := gin.New()
	router.GET("/v1/responses", func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyAPIKey), key)
		if initialSub != nil {
			c.Set(string(middleware.ContextKeySubscription), initialSub)
		}
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: key.UserID, Concurrency: 1})
		h.ResponsesWebSocket(c)
	})
	server := httptest.NewServer(router)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	require.NoError(t, err)
	defer client.CloseNow()
	for i, model := range []string{"gpt-5.2", "second-alias"} {
		if i == 1 {
			next, user, nextGroup := *key, *key.User, *group
			next.User, next.Group = &user, &nextGroup
			switch scenario {
			case "密钥禁用":
				next.Status = service.StatusDisabled
			case "用户分钟限额":
				user.RPMLimit = 1
			case "密钥过期":
				expired := time.Now().Add(-time.Minute)
				next.ExpiresAt = &expired
			case "密钥总额耗尽":
				next.Quota, next.QuotaUsed = 1, 1
			case "用户禁用":
				user.Status = service.StatusDisabled
			case "分组停用":
				nextGroup.Status = service.StatusDisabled
			case "取消专属权限":
				nextGroup.IsExclusive = true
			case "余额耗尽":
				users.balance = 0
			case "指定订阅耗尽":
				subs.current.DailyUsageUSD = 1
			default:
				nextGroup.RateMultiplier = 0.3
			}
			if scenario == "密钥删除" {
				keys.set(nil)
			} else {
				keys.set(&next)
			}
		}
		msg := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"role":"user","content":"round-%d"}]}`, model, i+1)
		require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(msg)))
		_, event, err := client.Read(ctx)
		if i == 1 && scenario != "" {
			require.Equal(t, coderws.StatusPolicyViolation, coderws.CloseStatus(err), "%s", event)
			require.Equal(t, []string{"9901/gpt-5.2"}, upstream.trace())
			require.Empty(t, logs.created)
			charges.mu.Lock()
			defer charges.mu.Unlock()
			require.Len(t, charges.commands, 1)
			return
		}
		require.NoError(t, err)
		require.Equal(t, "response.completed", gjson.GetBytes(event, "type").String())
		select {
		case row := <-logs.created:
			require.Equal(t, group.ID, *row.GroupID)
			require.Equal(t, int64(9901+i), row.AccountID)
			require.InDelta(t, []float64{3, 0.3}[i], row.RateMultiplier, 1e-9)
		case <-ctx.Done():
			t.Fatal("未记录本轮用量")
		}
	}
	require.Equal(t, []string{"9901/gpt-5.2", "9901/gpt-5.4", "9902/gpt-5.4"}, upstream.trace())
	require.EqualValues(t, 2, rpm.count.Load())
	charges.mu.Lock()
	defer charges.mu.Unlock()
	require.Len(t, charges.commands, 2)
	require.InDelta(t, 0.3, charges.commands[1].BalanceRateMultiplier, 1e-9)
	require.Positive(t, charges.commands[1].BillableAmountUSD)
}
