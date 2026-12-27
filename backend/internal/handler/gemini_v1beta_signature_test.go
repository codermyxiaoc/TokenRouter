//go:build unit

package handler

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/TokenFlux/TokenRouter/internal/pkg/antigravity"
	"github.com/TokenFlux/TokenRouter/internal/pkg/ctxkey"
	middleware "github.com/TokenFlux/TokenRouter/internal/server/middleware"
	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type geminiSignatureCaptureUpstream struct {
	service.HTTPUpstream
	mu         sync.Mutex
	responses  []*http.Response
	accountIDs []int64
	bodies     []string
}

func (u *geminiSignatureCaptureUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	raw, _ := io.ReadAll(req.Body)
	if strings.EqualFold(req.Header.Get("Content-Encoding"), "gzip") && len(raw) > 0 {
		if gz, err := gzip.NewReader(bytes.NewReader(raw)); err == nil {
			if decoded, err := io.ReadAll(gz); err == nil {
				raw = decoded
			}
			_ = gz.Close()
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.accountIDs = append(u.accountIDs, accountID)
	u.bodies = append(u.bodies, string(raw))
	if idx := len(u.bodies) - 1; idx < len(u.responses) {
		return u.responses[idx], nil
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader("data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":2,\"candidatesTokenCount\":1}}}\n\n")),
	}, nil
}

type geminiSignatureSettingRepoStub struct {
	service.SettingRepository
}

func (s *geminiSignatureSettingRepoStub) GetValue(_ context.Context, _ string) (string, error) {
	return "", service.ErrSettingNotFound
}

func (s *geminiSignatureSettingRepoStub) GetMultiple(_ context.Context, _ []string) (map[string]string, error) {
	return map[string]string{}, nil
}

func newAntigravityTestAccount(id int64, priority int, mapping map[string]any) *service.Account {
	creds := map[string]any{"access_token": "tok", "project_id": "proj-test"}
	if mapping != nil {
		creds["model_mapping"] = mapping
	}
	return &service.Account{
		ID: id, Name: "agy", Platform: service.PlatformAntigravity, Type: service.AccountTypeOAuth,
		Status: service.StatusActive, Schedulable: true, Concurrency: 5, Priority: priority,
		Credentials: creds,
	}
}

func serveAntigravityGeminiModels(t *testing.T, accounts []*service.Account, upstream service.HTTPUpstream, model, body string) *httptest.ResponseRecorder {
	t.Helper()
	cfg := &config.Config{}
	cfg.Gateway.MaxLineSize = 1024 * 1024
	groupID := int64(88)
	group := &service.Group{ID: groupID, Hydrated: true, Platform: service.PlatformAntigravity, Status: service.StatusActive, RateMultiplier: 1}
	byID := make(map[int64]*service.Account, len(accounts))
	for _, acc := range accounts {
		acc.AccountGroups = []service.AccountGroup{{AccountID: acc.ID, GroupID: groupID}}
		byID[acc.ID] = acc
	}
	userRepo := &cachedBillingUserRepo{balance: 100}
	bcs := service.NewBillingCacheService(nil, userRepo, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(bcs.Stop)
	snapshot := service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: accounts}, nil, nil, nil, nil)
	accountRepo := &cachedBillingAccountRepo{accounts: byID}
	gw := service.NewGatewayService(accountRepo, &fakeGroupRepo{group: group}, &cachedBillingUsageRepo{}, nil, userRepo, nil, nil, nil, cfg, snapshot, nil,
		service.NewBillingService(cfg, nil), nil, bcs, nil, nil, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	agySvc := service.NewAntigravityGatewayService(accountRepo, nil, snapshot, service.NewAntigravityTokenProvider(accountRepo, nil, nil), nil, upstream, service.NewSettingService(&geminiSignatureSettingRepoStub{}, cfg), nil)
	h := &GatewayHandler{
		gatewayService:            gw,
		antigravityGatewayService: agySvc,
		billingCacheService:       bcs,
		concurrencyHelper:         NewConcurrencyHelper(service.NewConcurrencyService(&fakeConcurrencyCache{}), SSEPingFormatNone, 0),
		maxAccountSwitchesGemini:  3,
	}
	apiKey := &service.APIKey{ID: 7, UserID: 3, GroupID: &groupID, Group: group, Status: service.StatusActive, User: &service.User{ID: 3, Concurrency: 10, Balance: 100}}

	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodPost, "/antigravity/v1beta/models/"+model+":streamGenerateContent", strings.NewReader(body))
	c.Request = req.WithContext(context.WithValue(req.Context(), ctxkey.Group, group))
	c.Params = gin.Params{{Key: "modelAction", Value: "/" + model + ":streamGenerateContent"}}
	c.Set(string(middleware.ContextKeyAPIKey), apiKey)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.UserID, Concurrency: 10})
	c.Set(string(middleware.ContextKeyForcePlatform), service.PlatformAntigravity)
	h.GeminiV1BetaModels(c)
	return rec
}

const geminiToolSignatureBody = `{"contents":[
	{"role":"user","parts":[{"text":"hi"}]},
	{"role":"model","parts":[
		{"text":"reasoning","thought":true,"thoughtSignature":"real-sig-abc"},
		{"functionCall":{"id":"toolu_1","name":"read_file","args":{"path":"a.go"}}}
	]},
	{"role":"user","parts":[{"functionResponse":{"id":"toolu_1","name":"read_file","response":{"ok":true}}}]}
]}`

func TestGeminiV1BetaModels_BindingMissingThoughtSignature(t *testing.T) {
	t.Run("claude alias blocked by native model gate", func(t *testing.T) {
		upstream := &geminiSignatureCaptureUpstream{}
		acc := newAntigravityTestAccount(201, 1, map[string]any{"my-opus": "claude-opus-4-6-thinking"})
		rec := serveAntigravityGeminiModels(t, []*service.Account{acc}, upstream, "my-opus", geminiToolSignatureBody)
		// 本项目的 Gemini 入口不向 Antigravity Claude 账号派发请求。
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		require.Empty(t, upstream.bodies)
	})

	t.Run("native gemini cleans signature", func(t *testing.T) {
		upstream := &geminiSignatureCaptureUpstream{}
		acc := newAntigravityTestAccount(202, 1, nil)
		rec := serveAntigravityGeminiModels(t, []*service.Account{acc}, upstream, "gemini-3.1-pro-preview", geminiToolSignatureBody)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Len(t, upstream.bodies, 1)
		require.Contains(t, upstream.bodies[0], antigravity.DummyThoughtSignature)
		require.NotContains(t, upstream.bodies[0], `"thoughtSignature":"real-sig-abc"`)
	})
}

func TestGeminiV1BetaModels_FailoverPreservesClaudeSignature(t *testing.T) {
	forbidden := func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"message":"forbidden","status":"PERMISSION_DENIED"}}`)),
		}
	}

	// 本项目按实际目标限制 Gemini 原生协议，即使首个账号失败也不得跨到 Claude。
	t.Run("gemini must not fail over to claude", func(t *testing.T) {
		upstream := &geminiSignatureCaptureUpstream{responses: []*http.Response{forbidden()}}
		acc1 := newAntigravityTestAccount(301, 1, map[string]any{"shared-alias": "gemini-3.1-pro-high"})
		acc2 := newAntigravityTestAccount(302, 2, map[string]any{"shared-alias": "claude-opus-4-6-thinking"})
		rec := serveAntigravityGeminiModels(t, []*service.Account{acc1, acc2}, upstream, "shared-alias", geminiToolSignatureBody)
		require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
		require.Equal(t, []int64{301}, upstream.accountIDs)
		require.Contains(t, upstream.bodies[0], antigravity.DummyThoughtSignature)
	})

	t.Run("gemini failover refreshes signature on both accounts", func(t *testing.T) {
		upstream := &geminiSignatureCaptureUpstream{responses: []*http.Response{forbidden()}}
		acc1 := newAntigravityTestAccount(301, 1, map[string]any{"shared-alias": "gemini-3.1-pro-high"})
		acc2 := newAntigravityTestAccount(302, 2, map[string]any{"shared-alias": "gemini-3.1-pro-low"})
		rec := serveAntigravityGeminiModels(t, []*service.Account{acc1, acc2}, upstream, "shared-alias", geminiToolSignatureBody)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, []int64{301, 302}, upstream.accountIDs)
		for i, sent := range upstream.bodies {
			var envelope struct {
				Model string `json:"model"`
			}
			require.NoError(t, json.Unmarshal([]byte(sent), &envelope))
			require.Equal(t, []string{"gemini-3.1-pro-high", "gemini-3.1-pro-low"}[i], envelope.Model)
			require.Contains(t, sent, antigravity.DummyThoughtSignature)
			require.NotContains(t, sent, "real-sig-abc")
		}
	})

	t.Run("direct claude targets blocked", func(t *testing.T) {
		upstream := &geminiSignatureCaptureUpstream{}
		acc1 := newAntigravityTestAccount(311, 1, nil)
		acc2 := newAntigravityTestAccount(312, 2, nil)
		rec := serveAntigravityGeminiModels(t, []*service.Account{acc1, acc2}, upstream, "claude-opus-4-6-thinking", geminiToolSignatureBody)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		require.Empty(t, upstream.accountIDs)
	})
}
