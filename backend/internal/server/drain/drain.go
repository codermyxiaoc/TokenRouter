// Package drain 跟踪停机状态和仍在使用的 WebSocket 连接。
//
// HTTP 服务关闭会等待普通请求和 SSE，需要单独等待已接管的 WebSocket 连接。
package drain

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
)

var (
	draining          atomic.Bool
	webSocketSessions atomic.Int64
)

const waitPollInterval = 50 * time.Millisecond

// Begin 开始停止接收流量，健康检查随即返回 503。
func Begin() {
	draining.Store(true)
}

// Draining 返回当前是否处于停机阶段。
func Draining() bool {
	return draining.Load()
}

// TrackWebSocketSessions 跟踪网关长连接，排除可自动重连的管理后台。
func TrackWebSocketSessions() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !isWebSocketUpgrade(c.Request) || strings.HasPrefix(c.Request.URL.Path, "/api/v1/admin/") {
			c.Next()
			return
		}
		webSocketSessions.Add(1)
		defer webSocketSessions.Add(-1)
		c.Next()
	}
}

// OpenWebSocketSessions 返回仍在处理的网关连接数。
func OpenWebSocketSessions() int64 {
	return webSocketSessions.Load()
}

// WaitWebSocketSessions 等待连接结束或上下文到期，返回剩余连接数。
func WaitWebSocketSessions(ctx context.Context) int64 {
	if open := webSocketSessions.Load(); open <= 0 {
		return 0
	}
	ticker := time.NewTicker(waitPollInterval)
	defer ticker.Stop()
	for {
		open := webSocketSessions.Load()
		if open <= 0 {
			return 0
		}
		select {
		case <-ctx.Done():
			return open
		case <-ticker.C:
		}
	}
}

func isWebSocketUpgrade(r *http.Request) bool {
	if r == nil || r.Method != http.MethodGet {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return false
	}
	for _, raw := range r.Header.Values("Connection") {
		for _, token := range strings.Split(raw, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}
