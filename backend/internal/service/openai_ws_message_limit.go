package service

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 握手头声明单条 WebSocket 消息的上限。
const openAIWSMaxMessageBytesHeader = "x-codex-websocket-max-message-bytes"

const (
	// 限制上游公布的消息上限的复用时间。
	openAIWSUpstreamMessageLimitTTL = 24 * time.Hour
	// 为转发前的字段补充和编码预留空间。
	openAIWSUpstreamMessageLimitMargin int64 = 1024 * 1024
	// 限制握手提示影响自动桥接的范围，管理员仍可显式设置更小的本地阈值。
	openAIWSUpstreamMessageLimitMin int64 = 64 << 10
	openAIWSUpstreamMessageLimitMax int64 = 1 << 30
)

// 记录切换到 HTTP 桥的阈值来源。
const (
	openAIWSBridgeThresholdSourceDefault  = "default"
	openAIWSBridgeThresholdSourceConfig   = "config"
	openAIWSBridgeThresholdSourceUpstream = "upstream"
)

type openAIWSUpstreamMessageLimit struct {
	bytes      int64
	observedAt time.Time
}

// 按上游身份缓存握手公布的消息上限。
type openAIWSUpstreamMessageLimitRegistry struct {
	mu     sync.RWMutex
	limits map[int64]openAIWSUpstreamMessageLimit
}

var openAIWSUpstreamMessageLimits = &openAIWSUpstreamMessageLimitRegistry{
	limits: make(map[int64]openAIWSUpstreamMessageLimit),
}

// 解析握手头中的有效消息上限。
func parseOpenAIWSMaxMessageBytes(headers http.Header) (int64, bool) {
	if headers == nil {
		return 0, false
	}
	raw := strings.TrimSpace(headers.Get(openAIWSMaxMessageBytesHeader))
	if raw == "" {
		return 0, false
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value < openAIWSUpstreamMessageLimitMin || value > openAIWSUpstreamMessageLimitMax {
		return 0, false
	}
	return value, true
}

// 只保存成功握手提供的有效值。
func (r *openAIWSUpstreamMessageLimitRegistry) record(accountID int64, headers http.Header, now time.Time) {
	if r == nil || accountID <= 0 {
		return
	}
	limit, ok := parseOpenAIWSMaxMessageBytes(headers)
	r.mu.Lock()
	defer r.mu.Unlock()
	if !ok {
		delete(r.limits, accountID)
		return
	}
	r.limits[accountID] = openAIWSUpstreamMessageLimit{bytes: limit, observedAt: now}
}

func (r *openAIWSUpstreamMessageLimitRegistry) lookup(accountID int64, now time.Time) (int64, bool) {
	if r == nil || accountID <= 0 {
		return 0, false
	}
	r.mu.RLock()
	entry, ok := r.limits[accountID]
	r.mu.RUnlock()
	if !ok || now.Sub(entry.observedAt) > openAIWSUpstreamMessageLimitTTL {
		return 0, false
	}
	return entry.bytes, true
}

func recordOpenAIWSUpstreamMessageLimit(accountID int64, headers http.Header) {
	openAIWSUpstreamMessageLimits.record(accountID, headers, time.Now())
}

// 合并进程配置与上游消息限制，得到首帧切换阈值。
func (s *OpenAIGatewayService) openAIWSHTTPBridgeThreshold(account *Account) (int64, string) {
	configured := int64(0)
	if s != nil && s.cfg != nil {
		configured = s.cfg.Gateway.OpenAIWS.HTTPBridgeThresholdBytes
	}

	upstream := int64(0)
	if account != nil {
		if limit, ok := openAIWSUpstreamMessageLimits.lookup(account.ID, time.Now()); ok {
			upstream = limit
			if limit > openAIWSUpstreamMessageLimitMargin {
				// 略高于预留量的声明也不能把桥接阈值压到几个字节。
				upstream = limit - openAIWSUpstreamMessageLimitMargin
				if upstream < openAIWSUpstreamMessageLimitMin {
					upstream = openAIWSUpstreamMessageLimitMin
				}
			}
		}
	}

	switch {
	case upstream > 0 && (configured <= 0 || upstream < configured):
		return upstream, openAIWSBridgeThresholdSourceUpstream
	case configured > 0:
		return configured, openAIWSBridgeThresholdSourceConfig
	default:
		return openAIWSHTTPBridgeThresholdBytesDefault, openAIWSBridgeThresholdSourceDefault
	}
}

// 向下游公布实际接收上限。
func SetOpenAIWSClientMaxMessageBytesHeader(headers http.Header, readLimit int64) {
	if headers == nil || readLimit <= 0 {
		return
	}
	headers.Set(openAIWSMaxMessageBytesHeader, strconv.FormatInt(readLimit, 10))
}
