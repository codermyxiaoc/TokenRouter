package websearch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

const maxResponseSize = 1 << 20

// 状态错误只保留固定供应商名和状态码。上游错误正文可能回显凭据，即使截断也不能展示。
type providerStatusError struct {
	provider string
	status   int
}

func (e *providerStatusError) Error() string {
	msg := fmt.Sprintf("%s: status %d", e.provider, e.status)
	if e.status == http.StatusUnauthorized {
		return msg + " (missing or invalid API key)"
	}
	return msg
}

var errInvalidProxyURL = errors.New("invalid proxy URL")

// 管理员测试和日志只展示本地生成的诊断。网络与解析错误可能包含代理地址、查询词或响应片段。
func safeSearchFailure(provider string, err error) error {
	var status *providerStatusError
	if errors.As(err, &status) {
		return status
	}
	switch provider {
	case ProviderTypeBrave, ProviderTypeTavily, ProviderTypeExa, ProviderTypeSearchAPI:
	default:
		provider = "websearch"
	}
	switch {
	case errors.Is(err, errInvalidProxyURL):
		return fmt.Errorf("%s: %w", provider, errInvalidProxyURL)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s: request timed out", provider)
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%s: request canceled", provider)
	case isProxyError(err):
		return fmt.Errorf("%s: network or proxy error", provider)
	default:
		return fmt.Errorf("%s: search failed", provider)
	}
}
