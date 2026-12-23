package service

import (
	"context"
	"sync"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/pkg/logger"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

const (
	imageTaskLeaseDuration     = 90 * time.Second
	imageTaskHeartbeatInterval = 15 * time.Second
)

// imageTaskRuntime 只维护执行租约与结果补偿，不保存请求正文，也不重新发送生图请求。
type imageTaskRuntime struct {
	// 同一实例的重复结束回调不能同时覆盖对象或结算。不同实例由任务记录的执行标识隔离。
	finishing   sync.Map
	executionID string
	ctx         context.Context
	cancel      context.CancelFunc
	mu          sync.Mutex
	started     bool
	stopped     bool
	wg          sync.WaitGroup
}

func newImageTaskRuntime() *imageTaskRuntime {
	ctx, cancel := context.WithCancel(context.Background())
	return &imageTaskRuntime{executionID: uuid.NewString(), ctx: ctx, cancel: cancel}
}

// Start 在应用装配后启动补偿，数据库关闭前必须调用 Stop。
func (s *ImageTaskService) Start() {
	store, ok := s.store.(ImageTaskDurableStore)
	if !ok || s.runtime == nil {
		return
	}
	r := s.runtime
	r.mu.Lock()
	if r.started || r.stopped {
		r.mu.Unlock()
		return
	}
	r.started = true
	r.wg.Add(1)
	if s.objectRetention != nil {
		// 在解锁前登记工作，确保 Stop 不会漏等刚启动的清理循环。
		r.wg.Add(1)
	}
	r.mu.Unlock()
	if s.objectRetention != nil {
		go func() {
			defer r.wg.Done()
			ticker := time.NewTicker(imageTaskHeartbeatInterval)
			defer ticker.Stop()
			for {
				if err := s.objectRetention.Sweep(r.ctx, time.Now().UTC()); err != nil && r.ctx.Err() == nil {
					// 仓储错误可能含连接信息，此处仅记录固定事件名称。
					logger.L().Warn("image_object.cleanup_sweep_failed")
				}
				select {
				case <-r.ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
	go func() {
		defer r.wg.Done()
		ticker := time.NewTicker(imageTaskHeartbeatInterval)
		defer ticker.Stop()
		for {
			ctx, cancel := context.WithTimeout(r.ctx, 10*time.Second)
			if err := store.Maintain(ctx, time.Now().UTC()); err != nil && r.ctx.Err() == nil {
				logger.L().Warn("image_task.reconcile_failed", zap.Error(err))
			}
			cancel()
			// 资金账本不随图片结果过期清理；遗留预占仅标记待核对，不猜测上游结果退款。
			if s.imageBilling != nil && r.ctx.Err() == nil {
				billingCtx, stop := context.WithTimeout(r.ctx, 10*time.Second)
				if _, err := s.imageBilling.ReconcileExpiredImageBilling(billingCtx, time.Now().UTC(), 100); err != nil && r.ctx.Err() == nil {
					logger.L().Warn("image_task.billing_reconcile_failed", zap.Error(err))
				}
				stop()
			}
			if s.billingRecovery != nil && r.ctx.Err() == nil {
				billingCtx, stop := context.WithTimeout(r.ctx, 10*time.Second)
				if err := s.billingRecovery(billingCtx); err != nil && r.ctx.Err() == nil {
					logger.L().Warn("image_task.billing_capture_recovery_failed", zap.Error(err))
				}
				stop()
			}
			select {
			case <-r.ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// KeepAlive 为已受理任务续租，返回的停止函数应在上传和终态保存结束后调用。
func (s *ImageTaskService) KeepAlive(id string) func() {
	store, ok := s.store.(ImageTaskDurableStore)
	if !ok || s.runtime == nil {
		return func() {}
	}
	r := s.runtime
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return func() {}
	}
	ctx, cancel := context.WithCancel(r.ctx)
	r.wg.Add(1)
	r.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer r.wg.Done()
		defer close(done)
		ticker := time.NewTicker(imageTaskHeartbeatInterval)
		defer ticker.Stop()
		for {
			beatCtx, stop := context.WithTimeout(ctx, 5*time.Second)
			err := store.Heartbeat(beatCtx, id, r.executionID, time.Now().Add(imageTaskLeaseDuration).Unix())
			stop()
			if err != nil && ctx.Err() == nil {
				logger.L().Warn("image_task.heartbeat_failed", zap.String("task_id", id), zap.Error(err))
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() { cancel(); <-done }
}

// Stop 可重复调用，并在底层存储关闭前等待续租和补偿循环退出。
func (s *ImageTaskService) Stop() {
	if s == nil || s.runtime == nil {
		return
	}
	r := s.runtime
	r.mu.Lock()
	r.stopped = true
	r.cancel()
	r.mu.Unlock()
	r.wg.Wait()
}
