package service

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"

	"github.com/gin-gonic/gin"
)

// 只允许已建立连接被中断，拒绝重试拨号、超时和客户端主动取消。
var openAIUpstreamConnectionResetMarkers = []string{
	"connection reset by peer",
	"connection was forcibly closed",
	"unexpected eof",
	"broken pipe",
	"http2: client connection lost",
	"server sent goaway",
	"stream error: stream id",
}

var openAIUpstreamNonResetMarkers = []string{
	"connection refused",
	"no route to host",
	"network is unreachable",
	"no such host",
	"dial tcp",
	"proxyconnect",
	"timeout",
	"deadline exceeded",
	"context canceled",
}

func isOpenAIUpstreamConnectionResetError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return false
	}

	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return false
	}
	if errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.EOF) {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(err.Error()))
	for _, marker := range openAIUpstreamNonResetMarkers {
		if strings.Contains(lower, marker) {
			return false
		}
	}
	for _, marker := range openAIUpstreamConnectionResetMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// 已可能产生副作用或计费的请求不能重发。
func openAIUpstreamRequestMayHaveReachedUpstreamViaPlugin(err error) bool {
	var pluginErr *PluginTransportError
	return errors.As(err, &pluginErr) && pluginErr != nil && pluginErr.RequestSent
}

// 必须能重建请求且尚未向客户端写入业务响应。
func openAIUpstreamResetRetryAllowed(
	c *gin.Context,
	req *http.Request,
	clientCtx context.Context,
	outputSizeBefore int,
	connectionReset bool,
) bool {
	if !connectionReset {
		return false
	}
	if c == nil || c.Writer == nil || req == nil || req.GetBody == nil {
		return false
	}
	if clientCtx != nil && clientCtx.Err() != nil {
		return false
	}
	if IsResponseCommitted(c) {
		return false
	}
	return OpenAICompactKeepaliveAdjustedWrittenSize(c) == outputSizeBefore
}
