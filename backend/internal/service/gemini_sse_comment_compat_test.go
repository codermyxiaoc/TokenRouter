package service

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestGeminiClientRejectsSSEComments(t *testing.T) {
	cases := []struct {
		name string
		hint string
		want bool
	}{
		{"go-genai (Antigravity CLI)", "google-genai-sdk/1.71.0 gl-go/go1.28-20260721-RC03 cl/951519500 +3ebc191975 X:fieldtrack,boringcrypto", true},
		{"python-genai", "google-genai-sdk/1.20.0 gl-python/3.12.4", true},
		{"js-genai 1.9.0 stalls on comments", "google-genai-sdk/1.9.0 gl-node/22.3.0", true},
		{"js-genai 1.30.0 (Gemini CLI 0.68)", "google-genai-sdk/1.30.0 gl-node/v24.22.3", true},
		{"js-genai 1.31.0", "google-genai-sdk/1.31.0 gl-node/v24.22.3", true},
		{"js-genai 1.32.0 tolerates comments", "google-genai-sdk/1.32.0 gl-node/v24.22.3", false},
		{"js-genai 1.52.0", "google-genai-sdk/1.52.0 gl-node/v22.3.0", false},
		{"js-genai 3.6.0", "google-genai-sdk/3.6.0 gl-node/v24.22.3", false},
		{"js-genai unparsable version", "google-genai-sdk/dev gl-node/v24.22.3", false},
		{"gemini-cli user agent alone", "GeminiCLI/0.60.0 (darwin; arm64)", false},
		{"curl", "curl/8.7.1", false},
		{"empty", "", false},
		{"case-insensitive", "Google-GenAI-SDK/1.0.0 GL-Go/go1.27", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, geminiClientRejectsSSEComments(tc.hint))
		})
	}
}

func TestDownstreamRejectsSSECommentsReadsBothHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := newAntigravityCompatContext(http.MethodPost, "/v1beta/models/gemini-3.8-flash:streamGenerateContent", nil)
	require.False(t, downstreamRejectsSSEComments(c))

	c.Request.Header.Set("X-Goog-Api-Client", "google-genai-sdk/1.71.0 gl-go/go1.28")
	require.True(t, downstreamRejectsSSEComments(c))

	c.Request.Header.Del("X-Goog-Api-Client")
	c.Request.Header.Set("User-Agent", "google-genai-sdk/1.71.0 gl-go/go1.28")
	require.True(t, downstreamRejectsSSEComments(c))

	// Gemini CLI 只在 X-Goog-Api-Client 中携带 SDK 版本。
	c.Request.Header.Set("User-Agent", "GeminiCLI-tui/0.68.0/gemini-4-argon-high (linux; x64; terminal)")
	c.Request.Header.Set("X-Goog-Api-Client", "google-genai-sdk/1.30.0 gl-node/v24.22.3")
	require.True(t, downstreamRejectsSSEComments(c))

	require.False(t, downstreamRejectsSSEComments(nil))
}

// runAntigravityGeminiStreamWithIdle 起一条上游流：先发一个 data 事件，然后空闲 idle 时长再关闭，
// 返回写给下游的全部字节。用来观察空闲期间网关是否发了 ":\n\n" 心跳。
func runAntigravityGeminiStreamWithIdle(t *testing.T, userAgent string, idle time.Duration) string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	svc := newAntigravityCompatService(
		config.GatewayConfig{MaxLineSize: defaultMaxLineSize, StreamKeepaliveInterval: 1},
		nil,
	)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1beta/models/gemini-3.8-flash:streamGenerateContent", nil)
	if userAgent != "" {
		c.Request.Header.Set("User-Agent", userAgent)
	}
	reader, writer := io.Pipe()
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: reader}
	done := make(chan error, 1)
	go func() {
		_, err := svc.handleGeminiStreamingResponse(c, resp, time.Now())
		done <- err
	}()
	_, err := io.WriteString(
		writer,
		`data: {"response":{"responseId":"resp_1","candidates":[{"content":{"parts":[{"text":"partial"}]}}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":1}}}`+"\n\n",
	)
	require.NoError(t, err)
	time.Sleep(idle)
	require.NoError(t, writer.Close())
	require.NoError(t, <-done)
	require.NoError(t, reader.Close())
	return recorder.Body.String()
}

func TestAntigravityGeminiStreamKeepsCommentKeepaliveForOrdinaryClients(t *testing.T) {
	// 首次 tick 可能紧邻上游数据而被忽略，用虚拟时间覆盖第二次 tick，避免调度抖动。
	synctest.Test(t, func(t *testing.T) {
		out := runAntigravityGeminiStreamWithIdle(t, "curl/8.7.1", 2100*time.Millisecond)
		require.Contains(t, out, ":\n\n", "ordinary clients should still get the idle keepalive")
		require.Contains(t, out, `"text":"partial"`)
	})
}

func TestAntigravityGeminiStreamSkipsCommentKeepaliveForGoGenai(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := runAntigravityGeminiStreamWithIdle(t, "google-genai-sdk/1.71.0 gl-go/go1.28-20260721-RC03", 2100*time.Millisecond)
		require.Contains(t, out, `"text":"partial"`)
		for _, event := range strings.Split(out, "\n\n") {
			require.False(t, strings.HasPrefix(event, ":"), "go-genai must never receive an SSE comment event, got %q", event)
		}
	})
}

// 上游独立注释帧和 data 帧中的注释都必须过滤，且不能留下空事件；
// 普通客户端继续收到原有注释和帧分隔，不受 SDK 兼容逻辑影响。
func TestAntigravityGeminiStreamFiltersUpstreamCommentsForSDKs(t *testing.T) {
	const dataFrame = "data: {\"candidates\":[]}\n\n"
	cases := []struct {
		name       string
		header     string
		clientHint string
		want       string
	}{
		{"go user agent", "User-Agent", "google-genai-sdk/1.71.0 gl-go/go1.28", dataFrame},
		{"python api client", "X-Goog-Api-Client", "google-genai-sdk/1.20.0 gl-python/3.12.4", dataFrame},
		{"ordinary client", "User-Agent", "curl/8.7.1", ": before\n\n" + dataFrame + ": mixed\n\n: after\n\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, newline := range []string{"\n", "\r\n"} {
				svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, nil)
				c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1beta/models/gemini-3.8-flash:streamGenerateContent", nil)
				c.Request.Header.Set(tc.header, tc.clientHint)
				stream := strings.Join([]string{
					": before", "", `data: {"response":{"candidates":[]}}`, ": mixed", "", ": after", "", "",
				}, newline)
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(stream))}
				_, err := svc.handleGeminiStreamingResponse(c, resp, time.Now())
				require.NoError(t, err)
				require.Equal(t, tc.want, recorder.Body.String(), "newline %q must not leave empty frames", newline)
			}
		})
	}
}

func TestAntigravityGeminiStreamSkipsCommentKeepaliveForOldJSGenai(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := runAntigravityGeminiStreamWithIdle(t, "google-genai-sdk/1.30.0 gl-node/v24.22.3", 1200*time.Millisecond)
		require.Contains(t, out, `"text":"partial"`)
		for _, event := range strings.Split(out, "\n\n") {
			require.False(t, strings.HasPrefix(event, ":"), "js-genai < 1.32 must never receive an SSE comment event, got %q", event)
		}
	})
}
