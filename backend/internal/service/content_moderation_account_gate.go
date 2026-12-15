package service

import (
	"context"
	"log/slog"
	"sync"

	infraerrors "github.com/TokenFlux/TokenRouter/internal/pkg/errors"
)

// ContentModerationAccountCheck 仅属于一次请求、分组和当前轮载荷。
// 豁免结果不能写入 once，换到未豁免账号仍需审核，普通换号则不能重复抽样、记录或处罚。
// @project-doc docs/domains/content_moderation.md#account_exclusions
type ContentModerationAccountCheck struct {
	service  *ContentModerationService
	snapshot *contentModerationRuntimeSnapshot
	input    ContentModerationCheckInput
	once     sync.Once
	blocked  *ContentModerationDecision
}

// PrepareAccountModeration 默认在选号前审核。账号豁免和可能切换到受审组的请求保留待审对象。
func (s *ContentModerationService) PrepareAccountModeration(ctx context.Context, input ContentModerationCheckInput) (*ContentModerationAccountCheck, *ContentModerationDecision, error) {
	return s.prepareCheck(ctx, input, true)
}

// 优先维持已命中的原组规则。其余请求按实际使用的降级账号池判断，避免同一轮重复处罚。
func (s *contentModerationRuntimeSnapshot) withGatewayModerationGroup(ctx context.Context, input ContentModerationCheckInput) ContentModerationCheckInput {
	if input.GroupID == nil || s.includesGroup(input.GroupID) {
		return input
	}
	chain, err := GatewayFallbackChain(ctx, input.GroupID)
	if err == nil && len(chain) > 0 {
		group := chain[len(chain)-1]
		if s.includesGroup(&group.ID) {
			input.GroupID, input.GroupName, input.Provider = cloneInt64Ptr(&group.ID), group.Name, group.Platform
		}
	}
	return input
}

func newContentModerationAccountCheck(s *ContentModerationService, snapshot *contentModerationRuntimeSnapshot, input ContentModerationCheckInput) *ContentModerationAccountCheck {
	// 入口后续可能改写模型或复用缓冲区，审核必须固定原始输入和准入时的策略。
	input.Body = append([]byte(nil), input.Body...)
	input.GroupID = cloneInt64Ptr(input.GroupID)
	return &ContentModerationAccountCheck{service: s, snapshot: snapshot, input: input}
}

// ForGroup 用实际回退分组重算审核范围与归属，保留初始载荷和用户白名单快照。
func (p *ContentModerationAccountCheck) ForGroup(group *Group) *ContentModerationAccountCheck {
	if p == nil || group == nil {
		return p
	}
	input := p.input
	input.GroupID, input.GroupName, input.Provider = cloneInt64Ptr(&group.ID), group.Name, group.Platform
	return &ContentModerationAccountCheck{service: p.service, snapshot: p.snapshot, input: input}
}

// Blocked 只返回需要拒绝的决策，缺少可信的账号 ID 时按普通账号处理。
func (p *ContentModerationAccountCheck) Blocked(ctx context.Context, accountID int64) *ContentModerationDecision {
	if p == nil {
		return nil
	}
	if compiled := p.snapshot.compiled; compiled != nil {
		if _, excluded := compiled.excludedAccounts[accountID]; excluded {
			slog.Debug("content_moderation.skip_excluded_account", "request_id", p.input.RequestID, "account_id", accountID)
			return nil
		}
	}
	p.once.Do(func() {
		input := p.snapshot.withGatewayModerationGroup(ctx, p.input)
		input.AccountID = accountID
		decision, err := p.service.checkWithSnapshot(ctx, input, p.snapshot)
		if err != nil {
			slog.Warn("content_moderation.check_failed", "error", err)
		} else if decision != nil {
			slog.Debug("content_moderation.selected_account_check_done", "request_id", input.RequestID, "account_id", accountID, "action", decision.Action)
			if decision.Blocked {
				p.blocked = decision
			}
		}
	})
	return p.blocked
}

// checkAccount 将内部选号入口的本地拒绝传回协议处理器，不交给上游故障分类。
func (p *ContentModerationAccountCheck) checkAccount(ctx context.Context, accountID int64) error {
	if d := p.Blocked(ctx, accountID); d != nil {
		status := d.StatusCode
		if status < 400 || status > 599 {
			status = 403
		}
		return infraerrors.New(status, "content_policy_violation", d.Message)
	}
	return nil
}
