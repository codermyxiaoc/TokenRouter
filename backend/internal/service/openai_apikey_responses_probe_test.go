package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/TokenFlux/TokenRouter/internal/pkg/openai"
	"github.com/TokenFlux/TokenRouter/internal/pkg/openai_compat"
	"github.com/stretchr/testify/require"
)

// 官方站点的探测不模拟 Codex 身份，兼容站点仍沿用现有身份头。
func TestProbeOpenAIAPIKeyResponsesSupportCodexProbeHeaders(t *testing.T) {
	for _, tt := range []struct {
		name, baseURL, wantURL string
		wantCodex              bool
	}{
		{"official endpoint omits Codex identity", "https://api.openai.com", "https://api.openai.com/v1/responses", false},
		{"cascaded relay keeps Codex identity", "https://compat-upstream.example/v1", "https://compat-upstream.example/v1/responses", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testProbeCodexHeaders(t, tt.baseURL, tt.wantURL, tt.wantCodex)
		})
	}
}

func testProbeCodexHeaders(t *testing.T, baseURL, wantURL string, wantCodex bool) {
	t.Helper()
	updateCalls := make(chan map[string]any, 1)
	account := Account{
		ID:          96,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Concurrency: 1,
		Credentials: map[string]any{
			"api_key":  "sk-test",
			"base_url": baseURL,
		},
	}
	repo := &snapshotUpdateAccountRepo{
		stubOpenAIAccountRepo: stubOpenAIAccountRepo{accounts: []Account{account}},
		updateExtraCalls:      updateCalls,
	}
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(`{"output":[{"type":"function_call","name":"probe_ping"}]}`)),
	}}
	svc := &AccountTestService{
		accountRepo:  repo,
		httpUpstream: upstream,
		cfg:          &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false}}},
	}

	svc.ProbeOpenAIAPIKeyResponsesSupport(context.Background(), account.ID)

	require.NotNil(t, upstream.lastReq)
	require.Equal(t, wantURL, upstream.lastReq.URL.String())
	if wantCodex {
		require.Equal(t, codexCLIUserAgent, upstream.lastReq.Header.Get("User-Agent"))
		require.Equal(t, openai.CodexDefaultOriginator, upstream.lastReq.Header.Get("Originator"))
		require.Equal(t, codexCLIVersion, upstream.lastReq.Header.Get("Version"))
		require.Equal(t, "responses=experimental", upstream.lastReq.Header.Get("OpenAI-Beta"))
		require.NotEmpty(t, upstream.lastReq.Header.Get("X-Codex-Window-ID"))
	} else {
		for _, name := range []string{"User-Agent", "Originator", "Version", "OpenAI-Beta", "X-Codex-Window-ID"} {
			require.Empty(t, upstream.lastReq.Header.Get(name))
		}
	}
	updates := <-updateCalls
	require.Equal(t, string(openai_compat.ResponsesProbeStatusSupported), updates[openai_compat.ExtraKeyResponsesProbeStatus])
}

func TestProbeOpenAIAPIKeyResponsesSupportCNProviders(t *testing.T) {
	tests := []struct {
		name       string
		id         int64
		platform   string
		protocol   string
		wantStatus string
		wantMode   string
	}{
		{name: "deepseek adaptive supports responses", id: 201, platform: PlatformDeepseek, protocol: APIProtocolAdaptive, wantStatus: string(openai_compat.ResponsesProbeStatusSupported), wantMode: string(openai_compat.TextRouteModeForceResponses)},
		{name: "deepseek chat clears forced responses", id: 202, platform: PlatformDeepseek, protocol: APIProtocolChatCompletions, wantStatus: string(openai_compat.ResponsesProbeStatusUnsupported), wantMode: string(openai_compat.TextRouteModePreserveClientProtocol)},
		{name: "kimi adaptive supports responses", id: 203, platform: PlatformKimi, protocol: APIProtocolAdaptive, wantStatus: string(openai_compat.ResponsesProbeStatusSupported), wantMode: string(openai_compat.TextRouteModeForceResponses)},
		{name: "kimi responses protocol supports responses", id: 205, platform: PlatformKimi, protocol: APIProtocolResponses, wantStatus: string(openai_compat.ResponsesProbeStatusSupported), wantMode: string(openai_compat.TextRouteModeForceResponses)},
		{name: "zhipu adaptive falls back to chat", id: 204, platform: PlatformZhipu, protocol: APIProtocolAdaptive, wantStatus: string(openai_compat.ResponsesProbeStatusUnsupported), wantMode: string(openai_compat.TextRouteModePreserveClientProtocol)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			updateCalls := make(chan map[string]any, 1)
			account := Account{
				ID: tc.id, Platform: tc.platform, Type: AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": "sk-test", "api_protocol": tc.protocol},
				Extra:       map[string]any{openai_compat.ExtraKeyTextRouteMode: string(openai_compat.TextRouteModeForceResponses)},
			}
			repo := &snapshotUpdateAccountRepo{
				stubOpenAIAccountRepo: stubOpenAIAccountRepo{accounts: []Account{account}},
				updateExtraCalls:      updateCalls,
			}
			svc := &AccountTestService{accountRepo: repo}

			svc.ProbeOpenAIAPIKeyResponsesSupport(context.Background(), account.ID)

			updates := <-updateCalls
			require.Equal(t, tc.wantStatus, updates[openai_compat.ExtraKeyResponsesProbeStatus])
			require.Equal(t, tc.wantMode, updates[openai_compat.ExtraKeyTextRouteMode])
		})
	}
}

func TestDecideResponsesProbeSupport(t *testing.T) {
	fnCall := []byte(`{"output":[{"type":"reasoning"},{"type":"function_call","name":"probe_ping"}]}`)
	reasoningOnly := []byte(`{"output":[{"type":"reasoning"}]}`)

	cases := []struct {
		name   string
		status int
		body   []byte
		want   bool
	}{
		// 第三方 OpenAI 兼容上游会用 404/405 表示端点不存在。
		{"404 endpoint absent", 404, fnCall, false},
		{"405 method not allowed", 405, fnCall, false},
		// 2xx 必须通过 function_call 输出项确认工具能力。
		{"200 with function_call", 200, fnCall, true},
		// 仅返回 reasoning 说明基础端点存在，但 Responses 工具调用能力不可用。
		{"200 reasoning only", 200, reasoningOnly, false},
		{"200 invalid json", 200, []byte("not-json"), false},
		{"200 no output field", 200, []byte(`{"status":"completed"}`), false},
		// 非 2xx（除 404/405）只能确认端点存在，工具能力不可判定，沿用保守 true。
		{"400 conservative true", 400, reasoningOnly, true},
		{"401 conservative true", 401, nil, true},
		{"500 conservative true", 500, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, decideResponsesProbeSupport(tc.status, tc.body))
		})
	}
}

func TestResponsesProbeBodyHasFunctionCall(t *testing.T) {
	require.True(t, responsesProbeBodyHasFunctionCall([]byte(`{"output":[{"type":"function_call"}]}`)))
	require.True(t, responsesProbeBodyHasFunctionCall([]byte(`{"output":[{"type":"reasoning"},{"type":"function_call"}]}`)))
	require.False(t, responsesProbeBodyHasFunctionCall([]byte(`{"output":[{"type":"reasoning"}]}`)))
	require.False(t, responsesProbeBodyHasFunctionCall([]byte(`{"output":[]}`)))
	require.False(t, responsesProbeBodyHasFunctionCall([]byte(`{}`)))
	require.False(t, responsesProbeBodyHasFunctionCall([]byte(`garbage`)))
}

func TestSelectResponsesProbeModel(t *testing.T) {
	// 未配置 model_mapping 时回退 DefaultTestModel，适配 OpenAI 官方 APIKey。
	require.Equal(t, openai.DefaultTestModel, selectResponsesProbeModel(&Account{}))

	// model_mapping 的值才是上游模型，排序后取第一个，保证探测请求可复现。
	acct := &Account{Credentials: map[string]any{
		"model_mapping": map[string]any{
			"client-b": "zeta-model",
			"client-a": "alpha-model",
		},
	}}
	require.Equal(t, "alpha-model", selectResponsesProbeModel(acct))

	// 跳过通配符和空白上游模型。
	acctWild := &Account{Credentials: map[string]any{
		"model_mapping": map[string]any{
			"a": "*",
			"b": "  ",
			"c": "real-model",
		},
	}}
	require.Equal(t, "real-model", selectResponsesProbeModel(acctWild))

	// 只有通配符映射时继续回退默认探测模型。
	acctAllWild := &Account{Credentials: map[string]any{
		"model_mapping": map[string]any{"a": "gpt-*"},
	}}
	require.Equal(t, openai.DefaultTestModel, selectResponsesProbeModel(acctAllWild))
}

// TestProbeOpenAIAPIKeyResponsesSupportSkipsForcedModes 验证强制文本路由模式下跳过 Responses 探测，
// 跟随客户端（含缺省、非法值）时照常探测。
func TestProbeOpenAIAPIKeyResponsesSupportSkipsForcedModes(t *testing.T) {
	cases := []struct {
		name      string
		mode      any
		wantProbe bool
	}{
		{name: "force_responses 跳过探测", mode: string(openai_compat.TextRouteModeForceResponses), wantProbe: false},
		{name: "force_chat_completions 跳过探测", mode: string(openai_compat.TextRouteModeForceChatCompletions), wantProbe: false},
		{name: "跟随客户端照常探测", mode: string(openai_compat.TextRouteModePreserveClientProtocol), wantProbe: true},
		{name: "非法值回退跟随客户端并探测", mode: "bogus", wantProbe: true},
		{name: "非字符串值回退跟随客户端并探测", mode: nil, wantProbe: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			updateCalls := make(chan map[string]any, 1)
			account := Account{
				ID:          301,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeAPIKey,
				Concurrency: 1,
				Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://compat-upstream.example/v1"},
				Extra:       map[string]any{openai_compat.ExtraKeyTextRouteMode: tc.mode},
			}
			repo := &snapshotUpdateAccountRepo{
				stubOpenAIAccountRepo: stubOpenAIAccountRepo{accounts: []Account{account}},
				updateExtraCalls:      updateCalls,
			}
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"output":[{"type":"function_call","name":"probe_ping"}]}`)),
			}}
			svc := &AccountTestService{
				accountRepo:  repo,
				httpUpstream: upstream,
				cfg:          &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false}}},
			}

			svc.ProbeOpenAIAPIKeyResponsesSupport(context.Background(), account.ID)

			if !tc.wantProbe {
				require.Nil(t, upstream.lastReq)
				require.Empty(t, updateCalls)
				return
			}
			require.NotNil(t, upstream.lastReq)
			require.Equal(t, string(openai_compat.ResponsesProbeStatusSupported), (<-updateCalls)[openai_compat.ExtraKeyResponsesProbeStatus])
		})
	}
}
