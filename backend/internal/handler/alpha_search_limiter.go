package handler

import (
	"context"
	"sync"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"golang.org/x/sync/semaphore"
)

// 按登录用户限流，同一用户的多个密钥共享进程内队列。
type alphaSearchLimiter struct {
	limit int
	wait  time.Duration
	mu    sync.Mutex
	users map[int64]*alphaSearchSlots
}

type alphaSearchSlots struct {
	sem  *semaphore.Weighted
	refs int // 执行中及等待中的请求
}

func newAlphaSearchLimiter(cfg config.AlphaSearchConfig) *alphaSearchLimiter {
	if cfg.MaxConcurrentPerUser <= 0 {
		return nil
	}
	return &alphaSearchLimiter{
		limit: cfg.MaxConcurrentPerUser,
		wait:  time.Duration(cfg.WaitTimeoutSeconds) * time.Second,
		users: make(map[int64]*alphaSearchSlots),
	}
}

// 取消、超时或队列已满时返回空值。
func (l *alphaSearchLimiter) acquire(ctx context.Context, userID int64) func() {
	l.mu.Lock()
	slots := l.users[userID]
	if slots == nil {
		slots = &alphaSearchSlots{sem: semaphore.NewWeighted(int64(l.limit))}
		l.users[userID] = slots
	}
	// 限制保留的请求体数量，最多两倍于执行上限的请求可排队。
	if slots.refs >= 3*l.limit {
		l.mu.Unlock()
		return nil
	}
	slots.refs++
	l.mu.Unlock()

	unref := func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		slots.refs--
		if slots.refs == 0 {
			delete(l.users, userID)
		}
	}

	waitCtx, cancel := context.WithTimeout(ctx, l.wait)
	defer cancel()
	if err := slots.sem.Acquire(waitCtx, 1); err != nil {
		unref()
		return nil
	}
	return sync.OnceFunc(func() {
		slots.sem.Release(1)
		unref()
	})
}
