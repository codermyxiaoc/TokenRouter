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
	seconds := int(math.Ceil(delay.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	if seconds > maxSeconds {
		seconds = maxSeconds
	}
	return seconds, true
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
		if value.milliseconds {
			if millis, err := strconv.ParseFloat(raw, 64); err == nil && millis > 0 {
				return time.Duration(millis * float64(time.Millisecond)), true
			}
			continue
		}
		if seconds, err := strconv.ParseFloat(raw, 64); err == nil && seconds > 0 {
			return time.Duration(seconds * float64(time.Second)), true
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
	seconds := int(math.Ceil(delay.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	if seconds > maxSeconds {
		seconds = maxSeconds
	}
	return seconds
}
