//go:build unit

package handler

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/stretchr/testify/require"
)

// 模拟首账号的真实传输行为，备用账号只返回一条成功结果。
type interactionRecoveryUpstream struct {
	service.HTTPUpstream
	accounts            []int64
	first               string
	stream, interrupted bool
}

func (u *interactionRecoveryUpstream) Do(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.accounts = append(u.accounts, accountID)
	payload := u.first
	if accountID == 902 {
		payload = `{"id":"recovered","status":"completed","outputs":[{"type":"text","text":"healthy"}],"usage":{"total_input_tokens":40,"total_output_tokens":30}}`
		if u.stream {
			payload = "data: " + payload + "\n\n"
		}
	}
	kind := "application/json"
	if u.stream {
		kind = "text/event-stream"
	}
	var r io.Reader = strings.NewReader(payload)
	if accountID == 901 && u.interrupted {
		r = io.MultiReader(r, iotest.ErrReader(io.ErrUnexpectedEOF))
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{kind}}, Body: io.NopCloser(r)}, nil
}

func runGeminiInteractionRecovery(t *testing.T, up *interactionRecoveryUpstream, request string) (*cachedBillingEnv, string) {
	t.Helper()
	env := newCachedBillingEnv(t, 500, 901, 902)
	env.group.AllowImageGeneration = true
	env.accounts[901].Priority = 1
	env.accounts[902].Priority = 2
	env.h.maxAccountSwitchesGemini = 2
	env.h.geminiCompatService = service.NewGeminiMessagesCompatService(&cachedBillingAccountRepo{accounts: env.accounts}, nil, nil, nil, nil, nil, up, nil, &config.Config{})
	rec := env.serve(http.MethodPost, "/v1beta/interactions", request, nil, env.h.GeminiV1BetaInteractions)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	return env, rec.Body.String()
}

// JSON 错误与 SSE 仅有创建元数据后的首个错误，都能安全切换同组账号。
func TestGeminiV1BetaInteractionsFirstFailureUsesBackup(t *testing.T) {
	const failure = `{"error":{"code":503,"status":"UNAVAILABLE","message":"service unavailable"}}`
	for _, stream := range []bool{false, true} {
		up := &interactionRecoveryUpstream{first: failure, stream: stream}
		req := `{"model":"gemini-2.5-pro","input":"hi"}`
		if stream {
			up.first = "event: interaction.created\ndata: " + `{"event_type":"interaction.created","interaction":{"id":"discarded","status":"in_progress"}}` + "\n\nevent: error\ndata: " + failure + "\n\n"
			req = `{"model":"gemini-2.5-pro","input":"hi","stream":true}`
		}
		env, body := runGeminiInteractionRecovery(t, up, req)
		require.Equal(t, []int64{901, 902}, up.accounts)
		require.NotContains(t, body, "discarded")
		require.NotContains(t, body, "UNAVAILABLE")
		require.Contains(t, body, "healthy")
		require.Len(t, env.waitForUsage(t, 1), 1)
	}
}

// 一张图片与计量均已返回，终帧后的传输异常不能撤销用量、触发换号或重复结算。
func TestGeminiV1BetaInteractionsBillsDeliveredImageOnReadError(t *testing.T) {
	const frame = `{"event_type":"interaction.completed","interaction":{"id":"done","status":"completed","outputs":[{"type":"image","mime_type":"image/png","data":"iVBORw0KGgo="}],"usage":{"total_input_tokens":40,"total_output_tokens":2500}}}`
	up := &interactionRecoveryUpstream{stream: true, interrupted: true, first: "event: interaction.completed\ndata: " + frame + "\n\n"}
	env, body := runGeminiInteractionRecovery(t, up, `{"model":"gemini-nano-banana-3","stream":true,"input":"logo","response_format":{"type":"image","image_size":"8K"}}`)
	require.Equal(t, up.first, body)
	require.Equal(t, []int64{901}, up.accounts)
	totals := env.waitForUsage(t, 1)
	require.Len(t, totals, 1)
	require.InDelta(t, 0.3402, totals[0], 1e-6)
	require.Equal(t, 1, env.usage.first().ImageCount)
}
