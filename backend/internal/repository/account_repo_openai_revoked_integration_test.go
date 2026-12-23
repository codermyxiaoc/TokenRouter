//go:build integration

package repository

import (
	"testing"

	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/stretchr/testify/require"
)

// 迟到的吊销响应不能停用重新授权或换过代理的账号，正常停用时同步移出调度。
func TestOpenAIQuotaRevocationSnapshot(t *testing.T) {
	ctx := t.Context()
	tx := testEntTx(t)
	repo := newAccountRepositoryWithSQL(tx.Client(), tx, nil)
	a := mustCreateAccount(t, tx.Client(), &service.Account{
		Name: "oauth-quota-revoked", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "current"}, Status: service.StatusActive, Schedulable: true,
	})
	proxy := int64(37)
	for _, tc := range []struct {
		token   string
		proxy   *int64
		applied bool
	}{
		{"previous", nil, false}, {"current", &proxy, false}, {"current", nil, true}, {"current", nil, false},
	} {
		ok, err := repo.SetOpenAIOAuthErrorIfCredentialsUnchanged(ctx, a.ID, map[string]any{"access_token": tc.token}, tc.proxy, "revoked")
		require.NoError(t, err)
		require.Equal(t, tc.applied, ok)
	}
	after, err := repo.GetByID(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, service.StatusError, after.Status)
	require.False(t, after.Schedulable)
}
