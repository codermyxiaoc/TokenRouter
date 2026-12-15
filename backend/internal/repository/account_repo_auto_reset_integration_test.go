//go:build integration

package repository

import (
	"context"
	"testing"

	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/stretchr/testify/require"
)

// 扫描只选取明确授权的 OAuth 账号，不能把字符串、未启用账号或 API Key 作为授权。
func TestAutoResetCreditScanOptIn(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	repo := newAccountRepositoryWithSQL(tx.Client(), tx, nil)
	create := func(name, kind string, flag any) int64 {
		return mustCreateAccount(t, tx.Client(), &service.Account{
			Platform: service.PlatformOpenAI, Type: kind, Name: name, Status: service.StatusActive, Schedulable: true,
			Extra: map[string]any{service.OpenAIAutoResetCreditEnabledExtraKey: flag},
		}).ID
	}
	start := create("default-off", service.AccountTypeOAuth, nil)
	create("disabled", service.AccountTypeOAuth, false)
	create("untrusted", service.AccountTypeOAuth, "true")
	create("key", service.AccountTypeAPIKey, true)
	first := create("first", service.AccountTypeOAuth, true)
	second := create("second", service.AccountTypeOAuth, true)
	ids, err := repo.ListOpenAIAutoResetCreditIDs(ctx, start, 1)
	require.NoError(t, err)
	require.Equal(t, []int64{first}, ids)
	ids, err = repo.ListOpenAIAutoResetCreditIDs(ctx, first, 10)
	require.NoError(t, err)
	require.Equal(t, []int64{second}, ids)
}
