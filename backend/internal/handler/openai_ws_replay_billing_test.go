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
		User: &service.User{ID: 1701, Status: service.StatusActive}, BillingMode: service.APIKeyBillingModeBalance,
		ModelMapping: map[string]string{"second-alias": "gpt-5.4"},
	}
	keys := &wsTurnMutableKeyRepo{key: key}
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
	billing := service.NewBillingCacheService(nil, &cachedBillingUserRepo{balance: 100}, nil, nil, nil, nil, cfg, nil)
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
		cfg: cfg, gatewayService: gateway, billingCacheService: billing, apiKeyService: service.NewAPIKeyService(keys, nil, nil, nil, nil, nil, cfg),
		concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatNone, time.Second), maxAccountSwitches: 3,
	}
	router := gin.New()
	router.GET("/v1/responses", func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyAPIKey), key)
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
			setRate(0.3)
		}
		msg := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"role":"user","content":"round-%d"}]}`, model, i+1)
		require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(msg)))
		_, event, err := client.Read(ctx)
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
	charges.mu.Lock()
	defer charges.mu.Unlock()
	require.Len(t, charges.commands, 2)
	require.InDelta(t, 0.3, charges.commands[1].BalanceRateMultiplier, 1e-9)
	require.Positive(t, charges.commands[1].BillableAmountUSD)
}
