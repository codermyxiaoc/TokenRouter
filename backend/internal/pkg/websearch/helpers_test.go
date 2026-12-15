package websearch

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// 无论错误在哪里包装，诊断都只保留可信的本地分类。
func TestSafeSearchFailure(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&providerStatusError{provider: ProviderTypeBrave, status: 429}, "brave: status 429"},
		{errInvalidProxyURL, "brave: invalid proxy URL"},
		{context.DeadlineExceeded, "brave: request timed out"},
		{context.Canceled, "brave: request canceled"},
		{errors.New("connection refused"), "brave: network or proxy error"},
		{errors.New("invalid response"), "brave: search failed"},
	} {
		err := fmt.Errorf("private details: %w", tc.err)
		require.EqualError(t, safeSearchFailure(ProviderTypeBrave, err), tc.want)
	}
}
