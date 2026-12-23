package service

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/TokenFlux/TokenRouter/internal/pkg/openai"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 旧账号、错误类型和非 Codex 账号都不能隐式切换模板。
func TestCodexLatestInstructionsAccount(t *testing.T) {
	for _, tc := range []struct {
		platform, kind string
		value          any
		enabled        bool
	}{
		{PlatformOpenAI, AccountTypeOAuth, true, true},
		{PlatformOpenAI, AccountTypeSetupToken, true, true},
		{PlatformOpenAI, AccountTypeOAuth, false, false},
		{PlatformOpenAI, AccountTypeOAuth, "true", false},
		{PlatformOpenAI, AccountTypeAPIKey, true, false},
		{PlatformAnthropic, AccountTypeOAuth, true, false},
	} {
		a := &Account{Platform: tc.platform, Type: tc.kind, Extra: map[string]any{"codex_latest_instructions_enabled": tc.value}}
		require.Equal(t, tc.enabled, a.IsCodexLatestInstructionsEnabled())
	}
	require.False(t, (&Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}).IsCodexLatestInstructionsEnabled())
	require.False(t, (*Account)(nil).IsCodexLatestInstructionsEnabled())
}

// 解析模型拼写仅用于选模板，不能影响默认关闭时的旧版回退。
func TestCodexLatestInstructionsAliases(t *testing.T) {
	for model, target := range map[string]string{
		"openai/GPT_6.3_ASTRA_2026_12_10": "gpt-6.3-astra",
		"gpt-6.2-sol-openai-compact":      "gpt-6.2-sol",
		"gpt-6.1-terra-high":              "gpt-6.1-terra",
		"OPENAI/GPT-6_ASTRA":              "gpt-6-astra",
		"gpt-6-astra-2026-09-01":          "gpt-6-astra",
		"gpt-6-luna-xhigh":                "gpt-6-luna",
		"openai/gpt-5.6-sol":              "gpt-5.6",
		"gpt-5.1":                         "gpt-5.1",
		"gpt-6.2-sol-preview":             "gpt-5.5",
	} {
		require.Equal(t, strings.TrimSpace(openai.LatestCodexBaseInstructionsForModel(target)), codexSynthInstructions(model, model, true), model)
		require.Equal(t, strings.TrimSpace(openai.CodexBaseInstructionsForModel(model)), codexSynthInstructions(model, model, false), model)
	}
}

// 捕获实际出站正文，确认仅在原本会补入默认指令的入口切换模板。
func TestCodexLatestInstructionsForward(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const responses = `{"model":"gpt-6.3-astra","input":[{"role":"user","content":"hi"}]}`
	const mapped = `{"model":"gpt-5.2","input":[{"role":"user","content":"hi"}]}`
	const passthrough = `{"model":"gpt-5.3-codex","input":[{"role":"user","content":"hi"}]}`
	legacy := strings.TrimSpace(openai.CodexBaseInstructionsForModel("gpt-6.3-astra"))
	latest := strings.TrimSpace(openai.LatestCodexBaseInstructionsForModel("gpt-6.3-astra"))
	compact := strings.TrimSpace(openai.LatestCodexBaseInstructionsForModel("gpt-6.1-sol"))
	require.NotEqual(t, legacy, latest)
	for _, tc := range []struct {
		name, path, body string
		enabled          bool
		want             string
	}{
		{"旧版", "/v1/responses", responses, false, legacy},
		{"新版", "/v1/responses", responses, true, latest},
		{"旧版保留映射前指令", "/v1/responses", mapped, false, defaultCodexSynthInstructions("gpt-5.2")},
		{"按账号映射选模板", "/v1/responses", mapped, true, latest},
		{"按二次映射选模板", "/v1/responses/compact", mapped, true, compact},
		{"透传旧版", "/v1/responses/compact", passthrough, false, defaultCodexSynthInstructions("gpt-5.3-codex")},
		{"透传新版", "/v1/responses/compact", passthrough, true, compact},
		{"显式指令", "/v1/responses", `{"model":"gpt-6.3-astra","instructions":"custom","input":"hi"}`, true, "custom"},
		{"兼容请求", "/v1/chat/completions", responses, true, latest},
		{"普通聊天", "/v1/chat/completions", `{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}]}`, true, ""},
		{"管理员模板", "/v1/messages", `{"model":"gpt-5.4","max_tokens":16,"system":"custom","messages":[{"role":"user","content":"hi"}]}`, true, "prefix custom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			upstream := &httpUpstreamRecorder{err: errors.New("已捕获请求")}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			account := &Account{
				ID: 123, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
				Credentials: map[string]any{
					"access_token":          "oauth-token",
					"chatgpt_account_id":    "chatgpt-acc",
					"model_mapping":         map[string]any{"gpt-5.2": "gpt-6.3-astra"},
					"compact_model_mapping": map[string]any{"gpt-6.3-astra": "gpt-6.1-sol", "gpt-5.3-codex": "gpt-6.1-sol"},
				},
				Extra: map[string]any{"codex_latest_instructions_enabled": tc.enabled, "openai_passthrough": tc.body == passthrough},
			}
			var err error
			switch tc.path {
			case "/v1/chat/completions":
				_, err = svc.ForwardAsChatCompletions(context.Background(), c, account, body, "", "")
			case "/v1/messages":
				svc.cfg.Gateway.ForcedCodexInstructionsTemplate = "prefix {{ .ExistingInstructions }}"
				_, err = svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "")
			default:
				_, err = svc.Forward(context.Background(), c, account, body)
			}
			require.Error(t, err)
			require.NotEmpty(t, upstream.lastBody)
			if tc.enabled && tc.want == latest {
				// 新模板注入 developer 前缀，仍按最终映射后的目标选模板。
				require.Equal(t, "developer", gjson.GetBytes(upstream.lastBody, "input.0.role").String())
				require.Equal(t, tc.want, gjson.GetBytes(upstream.lastBody, "input.0.content.0.text").String())
				require.Empty(t, gjson.GetBytes(upstream.lastBody, "instructions").String())
			} else {
				require.Equal(t, tc.want, gjson.GetBytes(upstream.lastBody, "instructions").String())
			}
		})
	}
}

// WS 转 HTTP 桥只清理传输字段，不开启新的基础指令注入入口。
func TestCodexLatestInstructionsWSHTTPBridge(t *testing.T) {
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{"codex_latest_instructions_enabled": true}}
	body, err := prepareOpenAIWSHTTPBridgeBody(account, []byte(`{"type":"response.create","model":"gpt-6.3-astra","input":"hi"}`))
	require.NoError(t, err)
	require.False(t, gjson.GetBytes(body, "instructions").Exists())
}

// 新版 6.2 与 6.3 保留开发者前缀，系统文本不再复制到顶层，显式指令不被覆盖。
func TestCodexLatestInstructionsDeveloperPrefix(t *testing.T) {
	for _, model := range []string{"gpt-6.2-sol", "gpt-6.3-astra"} {
		req := map[string]any{
			"model": model, "instructions": "client instructions",
			"input": []any{
				map[string]any{"type": "message", "role": "system", "content": "client system"},
				map[string]any{"type": "message", "role": "user", "content": "hello"},
			},
		}
		result := applyCodexOAuthTransformWithOptions(req, codexOAuthTransformOptions{UseLatestInstructions: true})
		require.NoError(t, result.Error)
		require.Equal(t, "client instructions", req["instructions"])
		items := req["input"].([]any)
		require.Len(t, items, 2)
		first := items[0].(map[string]any)
		require.Equal(t, "developer", first["role"])
		require.Equal(t, "client system", first["content"])
	}
}
