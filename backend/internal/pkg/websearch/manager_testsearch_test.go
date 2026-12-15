package websearch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 按主机返回预设状态码和正文，模拟不同搜索服务。
func hostStatusClient(byHost map[string]struct {
	status int
	body   string
}) *http.Client {
	return &http.Client{Transport: exaRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		reply := byHost[r.URL.Host]
		return &http.Response{
			StatusCode: reply.status,
			Body:       io.NopCloser(strings.NewReader(reply.body)),
			Header:     make(http.Header),
		}, nil
	})}
}

func TestManager_TestSearch_ReportsEveryProviderFailure(t *testing.T) {
	m := NewManager([]ProviderConfig{
		{Type: ProviderTypeBrave, APIKey: "brave-bad"},
		{Type: ProviderTypeTavily, APIKey: "tvly-bad"},
		{Type: ProviderTypeExa, APIKey: "exa-bad"},
	}, nil)
	m.clientCache[""] = hostStatusClient(map[string]struct {
		status int
		body   string
	}{
		"api.search.brave.com": {http.StatusTooManyRequests, `{"diagnostic":"private-brave"}`},
		"api.tavily.com":       {http.StatusUnauthorized, `{"detail":{"error":"private-tavily"}}`},
		"api.exa.ai":           {http.StatusPaymentRequired, `{"error":"credits exhausted"}`},
	})

	_, _, err := m.TestSearch(context.Background(), SearchRequest{Query: "golang"})

	require.Error(t, err)
	msg := err.Error()
	require.Contains(t, msg, "all providers failed")
	require.Contains(t, msg, "brave: status 429")
	require.Contains(t, msg, "tavily: status 401")
	require.Contains(t, msg, "invalid API key")
	require.Contains(t, msg, "exa: status 402")
	// 登录提示由本地状态码生成，三家供应商都不能透出错误原文。
	require.NotContains(t, msg, "private-")
	require.NotContains(t, msg, "credits exhausted")
}

func TestManager_TestSearch_RedactsProxyAndTransport(t *testing.T) {
	m := NewManager([]ProviderConfig{
		{Type: ProviderTypeTavily, APIKey: "local", ProxyURL: "http://user:private@proxy.invalid:%"},
		{Type: ProviderTypeBrave, APIKey: "local"},
	}, nil)
	m.clientCache[""] = &http.Client{Transport: exaRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("private transport diagnostic")
	})}
	_, _, err := m.TestSearch(context.Background(), SearchRequest{Query: "private-query"})
	require.ErrorContains(t, err, "tavily: invalid proxy URL")
	require.ErrorContains(t, err, "brave: network or proxy error")
	require.NotContains(t, err.Error(), "private")
	require.NotContains(t, err.Error(), "proxy.invalid")
}

func TestManager_TestSearch_FallsThroughToWorkingProvider(t *testing.T) {
	m := NewManager([]ProviderConfig{
		{Type: ProviderTypeTavily, APIKey: "tvly-bad"},
		{Type: ProviderTypeExa, APIKey: "exa-good"},
	}, nil)
	m.clientCache[""] = hostStatusClient(map[string]struct {
		status int
		body   string
	}{
		"api.tavily.com": {http.StatusUnauthorized, `{"detail":{"error":"Unauthorized"}}`},
		"api.exa.ai":     {http.StatusOK, `{"results":[{"url":"https://go.dev","title":"Go","highlights":["Go"]}]}`},
	})

	resp, provider, err := m.TestSearch(context.Background(), SearchRequest{Query: "golang"})

	require.NoError(t, err)
	require.Equal(t, ProviderTypeExa, provider)
	require.Len(t, resp.Results, 1)
}

func TestManager_TestSearch_NoUsableProviderKeepsMessage(t *testing.T) {
	m := NewManager([]ProviderConfig{{Type: ProviderTypeTavily, APIKey: ""}}, nil)

	_, _, err := m.TestSearch(context.Background(), SearchRequest{Query: "golang"})

	require.EqualError(t, err, "websearch: no available provider")
}
