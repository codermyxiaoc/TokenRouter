package service

import (
	"context"
	"fmt"
	"log/slog"

	infraerrors "github.com/TokenFlux/TokenRouter/internal/pkg/errors"
)

const maxContentModerationExcludedAccounts = 2000

// ContentModerationExcludedAccount 表示内容审计排除的单个上游账户简要视图。
type ContentModerationExcludedAccount struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Platform string `json:"platform"`
	Type     string `json:"type"`
}

// ContentModerationAccountSearchFilter 定义内容审计排除账户候选模糊搜索条件。
type ContentModerationAccountSearchFilter struct {
	Search    string
	AllGroups bool
	GroupIDs  []int64
	Limit     int
}

// 只有管理员搜索与配置回显使用此只读接口。网关审核不访问账号表。
type ContentModerationAccountRepository interface {
	SearchModerationAccounts(context.Context, ContentModerationAccountSearchFilter) ([]ContentModerationExcludedAccount, error)
	ListModerationAccountsByIDs(context.Context, []int64) ([]ContentModerationExcludedAccount, error)
}

func (s *ContentModerationService) SearchAccounts(ctx context.Context, filter ContentModerationAccountSearchFilter) ([]ContentModerationExcludedAccount, error) {
	filter.GroupIDs = normalizeInt64IDs(filter.GroupIDs)
	if !filter.AllGroups && len(filter.GroupIDs) == 0 {
		return []ContentModerationExcludedAccount{}, nil
	}
	repo, ok := s.repo.(ContentModerationAccountRepository)
	if !ok {
		return nil, fmt.Errorf("moderation account search unavailable")
	}
	return repo.SearchModerationAccounts(ctx, filter)
}

// 只允许添加已存在的账号，避免预填尚未分配的 ID 导致未来新增账号意外免审。
// 已删除账号在面板上保留编号，管理员可随时移除，不妨碍保存其他设置。
func (s *ContentModerationService) updateExcludedAccounts(ctx context.Context, cfg *ContentModerationConfig, ids []int64) error {
	normalized := normalizeInt64IDs(ids)
	if len(normalized) > maxContentModerationExcludedAccounts {
		return infraerrors.BadRequest("INVALID_CONTENT_MODERATION_ACCOUNTS", "豁免账号最多可配置 2000 个")
	}
	existing := make(map[int64]bool, len(cfg.ExcludedAccountIDs))
	for _, id := range cfg.ExcludedAccountIDs {
		existing[id] = true
	}
	var added []int64
	for _, id := range normalized {
		if !existing[id] {
			added = append(added, id)
		}
	}
	if len(added) > 0 {
		repo, ok := s.repo.(ContentModerationAccountRepository)
		if !ok {
			return fmt.Errorf("moderation account lookup unavailable")
		}
		accounts, err := repo.ListModerationAccountsByIDs(ctx, added)
		if err != nil {
			return err
		}
		if len(accounts) != len(added) {
			return infraerrors.BadRequest("INVALID_CONTENT_MODERATION_ACCOUNTS", "豁免账号不存在或已删除")
		}
	}
	cfg.ExcludedAccountIDs = normalized
	return nil
}

// 名称查询失败时仍返回真实 ID，避免名称回显故障掩盖已经写入的配置。
func (s *ContentModerationService) accountConfigView(ctx context.Context, cfg *ContentModerationConfig) *ContentModerationConfigView {
	view := s.engineConfigView(cfg)
	view.ExcludedAccountIDs = append([]int64{}, cfg.ExcludedAccountIDs...)
	view.AccountExclusionEnabled = cfg.AccountExclusionEnabled
	view.ExcludedAccounts = make([]ContentModerationExcludedAccount, 0, len(cfg.ExcludedAccountIDs))
	if len(cfg.ExcludedAccountIDs) == 0 {
		return view
	}
	byID := make(map[int64]ContentModerationExcludedAccount, len(cfg.ExcludedAccountIDs))
	if repo, ok := s.repo.(ContentModerationAccountRepository); ok {
		accounts, err := repo.ListModerationAccountsByIDs(ctx, cfg.ExcludedAccountIDs)
		if err != nil {
			slog.Warn("content_moderation.account_names_unavailable", "error", err)
		}
		for _, item := range accounts {
			byID[item.ID] = item
		}
	}
	for _, id := range cfg.ExcludedAccountIDs {
		item, ok := byID[id]
		if !ok {
			item = ContentModerationExcludedAccount{ID: id, Name: fmt.Sprintf("#%d", id)}
		}
		view.ExcludedAccounts = append(view.ExcludedAccounts, item)
	}
	return view
}
