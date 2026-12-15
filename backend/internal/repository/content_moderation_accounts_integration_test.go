//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"

	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// 验证管理页的账号检索遵守分组、通配符字面量和软删除范围。
func TestContentModerationAccountSelection(t *testing.T) {
	ctx := context.Background()
	repo := &contentModerationRepository{db: integrationDB}
	prefix := uuid.NewString()
	group := mustCreateGroup(t, integrationEntClient, &service.Group{Name: prefix, Platform: service.PlatformOpenAI})
	t.Cleanup(func() { _, _ = integrationDB.Exec("DELETE FROM groups WHERE id=$1", group.ID) })
	add := func(suffix string, bind bool) int64 {
		acc := mustCreateAccount(t, integrationEntClient, &service.Account{Name: prefix + suffix, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth})
		t.Cleanup(func() {
			_, _ = integrationDB.Exec("DELETE FROM account_groups WHERE account_id=$1", acc.ID)
			_, _ = integrationDB.Exec("DELETE FROM accounts WHERE id=$1", acc.ID)
		})
		if bind {
			mustBindAccountToGroup(t, integrationEntClient, acc.ID, group.ID)
		}
		return acc.ID
	}
	id := add("%_甲", true)
	add("AB甲", true)
	other := add("%_乙", false)
	filter := service.ContentModerationAccountSearchFilter{GroupIDs: []int64{group.ID}, Search: prefix + "%_"}
	found, err := repo.SearchModerationAccounts(ctx, filter)
	require.NoError(t, err)
	require.Len(t, found, 1)
	require.Equal(t, id, found[0].ID)
	filter.Search = fmt.Sprintf("#%d", other)
	found, err = repo.SearchModerationAccounts(ctx, filter)
	require.NoError(t, err)
	require.Empty(t, found)
	filter.AllGroups = true
	found, err = repo.SearchModerationAccounts(ctx, filter)
	require.NoError(t, err)
	require.Len(t, found, 1)
	require.Equal(t, other, found[0].ID)
	_, err = integrationDB.Exec("UPDATE accounts SET deleted_at=NOW() WHERE id=$1", other)
	require.NoError(t, err)
	found, err = repo.ListModerationAccountsByIDs(ctx, []int64{id, other})
	require.NoError(t, err)
	require.Len(t, found, 1)
	require.Equal(t, id, found[0].ID)
}
