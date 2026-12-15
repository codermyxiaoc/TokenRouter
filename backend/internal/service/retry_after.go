package service

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// 限制客户端等待提示的默认秒数。
const defaultRetryAfterMaxSeconds = 300

// 外部重试提示最多让模型停调一天，平台明确的周配额等独立窗口仍按各自规则处理。
const maxRetryAfterCooldown = 24 * time.Hour

// 先排除非有限数和非正数，再按原始单位限幅，最后转换成纳秒，避免转换时溢出。
func boundedRetryDuration(raw string, unit, limit time.Duration) time.Duration {
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 {
		return 0
	}
	nanos := value * float64(unit)
	if nanos >= float64(limit) {
		return limit
	}
	if nanos < 1 {
		return time.Nanosecond
	}
	return time.Duration(nanos)
}

func capRetryDeadline(now, deadline time.Time) time.Time {
	if latest := now.Add(maxRetryAfterCooldown); deadline.After(latest) {
		return latest
	}
	return deadline
}

// 配置缺失或非正数时采用默认上限。
func DownstreamRetryAfterMaxSeconds(cfg *config.Config) int {
	if cfg != nil && cfg.Gateway.RetryAfterMaxSeconds > 0 {
		return cfg.Gateway.RetryAfterMaxSeconds
	}
	return defaultRetryAfterMaxSeconds
}

// 仅采信明确限流响应中的有效等待提示。
//
// 容量降载和其他错误不能让客户端按长窗口休眠。
func UpstreamRateLimitRetryAfterSeconds(statusCode int, headers http.Header, body []byte, maxSeconds int) (int, bool) {
	if statusCode != http.StatusTooManyRequests {
		return 0, false
	}
	if isOpenAIRequestScopedCapacityShed(ExtractUpstreamErrorMessage(body), body) {
		return 0, false
	}
	delay, ok := parseUpstreamRetryAfterDelay(headers, body)
	if !ok || delay <= 0 {
		return 0, false
	}
	if maxSeconds <= 0 {
		maxSeconds = defaultRetryAfterMaxSeconds
	}
	return ceilRetryAfterSeconds(delay, maxSeconds), true
}

// 将明确的上游限流时间转换成下游响应头。
func SetUpstreamRateLimitRetryAfter(c *gin.Context, statusCode int, headers http.Header, body []byte, cfg *config.Config) {
	if c == nil {
		return
	}
	if seconds, ok := UpstreamRateLimitRetryAfterSeconds(statusCode, headers, body, DownstreamRetryAfterMaxSeconds(cfg)); ok {
		c.Header("Retry-After", strconv.Itoa(seconds))
	}
}

// 按优先级解析上游响应头和正文中的等待时间。
func parseUpstreamRetryAfterDelay(headers http.Header, body []byte) (time.Duration, bool) {
	type retryAfterValue struct {
		raw          string
		milliseconds bool
	}
	values := make([]retryAfterValue, 0, 6)
	if headers != nil {
		values = append(values,
			retryAfterValue{raw: headers.Get("Retry-After")},
			retryAfterValue{raw: headers.Get("Retry-After-Ms"), milliseconds: true},
		)
	}
	values = append(values,
		retryAfterValue{raw: gjson.GetBytes(body, "error.headers.retry-after").String()},
		retryAfterValue{raw: gjson.GetBytes(body, "response.error.headers.retry-after").String()},
		retryAfterValue{raw: gjson.GetBytes(body, "error.headers.retry-after-ms").String(), milliseconds: true},
		retryAfterValue{raw: gjson.GetBytes(body, "response.error.headers.retry-after-ms").String(), milliseconds: true},
	)
	for _, value := range values {
		raw := strings.TrimSpace(value.raw)
		if raw == "" {
			continue
		}
		unit := time.Second
		if value.milliseconds {
			unit = time.Millisecond
		}
		if delay := boundedRetryDuration(raw, unit, math.MaxInt64); delay > 0 {
			return delay, true
		}
		if value.milliseconds {
			continue
		}
		if resetAt, err := http.ParseTime(raw); err == nil {
			if delay := time.Until(resetAt); delay > 0 {
				return delay, true
			}
		}
	}
	return 0, false
}

// 向上取整并限制最大等待时间。
func ceilRetryAfterSeconds(delay time.Duration, maxSeconds int) int {
	if delay <= 0 {
		return 0
	}
	if maxSeconds <= 0 {
		maxSeconds = defaultRetryAfterMaxSeconds
	}
	return int(min(math.Ceil(delay.Seconds()), float64(maxSeconds)))
}
