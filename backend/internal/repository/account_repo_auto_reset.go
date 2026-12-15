package repository

import (
	"context"

	"github.com/TokenFlux/TokenRouter/internal/service"
)

// ListOpenAIAutoResetCreditIDs 使用游标扫描明确开启的主账号，包括已因额度限流而暂时停调的账号。
func (r *accountRepository) ListOpenAIAutoResetCreditIDs(ctx context.Context, after int64, limit int) ([]int64, error) {
	rows, err := r.sql.QueryContext(ctx, `SELECT id FROM accounts
		WHERE deleted_at IS NULL AND parent_account_id IS NULL AND id > $1
		AND platform=$2 AND type=$3 AND status=$4 AND schedulable
		AND extra -> $5::text = 'true'::jsonb ORDER BY id LIMIT $6`,
		after, service.PlatformOpenAI, service.AccountTypeOAuth, service.StatusActive, service.OpenAIAutoResetCreditEnabledExtraKey, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
