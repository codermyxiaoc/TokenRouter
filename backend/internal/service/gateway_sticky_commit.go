package service

import (
	"context"
	"time"
)

// Gateway 消息入口只在真实上游成功后写粘性。调度期间仍读既有绑定，仍可清理失效账号。
// 其他直接调用调度器的内部任务维持原有写入时机。
// @project-doc docs/architecture/gateway_request_lifecycle.md#account_selection_and_failover
type successStickyBinding struct{ groupID int64 }

func WithGatewayStickyOnSuccess(ctx context.Context) context.Context {
	return context.WithValue(ctx, successStickyBinding{}, true)
}

func deferStickyUntilSuccess(ctx context.Context) bool {
	deferred, _ := ctx.Value(successStickyBinding{}).(bool)
	return deferred
}

// CommitSuccessfulSticky 在原有原子比较写入路径中完成创建或续期，不能抢回其他请求已建立的绑定。
func (s *GatewayService) CommitSuccessfulSticky(ctx context.Context, selection *AccountSelectionResult, session string) error {
	if s == nil || s.cache == nil || session == "" || selection == nil || selection.Account == nil || selection.commitSticky == nil {
		return nil
	}
	bindCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	id := selection.commitSticky.groupID
	account := selection.Account.ID
	if _, ok := s.cache.(GatewayStickySessionCompareCache); !ok {
		// 老缓存适配器不支持比较写，已有不同绑定时保留原值。
		current, err := s.cache.GetSessionAccountID(bindCtx, id, session)
		if err != nil || current > 0 && current != account {
			return err
		}
	}
	return s.BindStickySessionUnlessRebound(bindCtx, &id, session, account)
}
