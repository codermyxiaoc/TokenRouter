//go:build unit

package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var beijingTestZone = time.FixedZone("UTC+8", 8*60*60)

// zhipuQuotaResetBody 构造智谱 1310 周/月额度耗尽的实测文案（#9277），
// 重置时刻按北京时间、不带时区写出。
func zhipuQuotaResetBody(resetAt time.Time) string {
	return `{"error":{"code":"1310","message":"您已达到每周/每月使用上限，您的限额将在 ` +
		resetAt.In(beijingTestZone).Format("2006-01-02 15:04:05") + ` 重置。"}}`
}

func statedResetIn(d time.Duration) time.Time {
	return time.Now().Add(d).Truncate(time.Second)
}

// #9277：周额度耗尽但 5h 窗口仍有余量时，必须冷却到文案声明的重置时刻，
// 而不是快照里更早的 5h 窗口重置点。
func TestHandleUpstreamError_ZhipuQuota429CoolsUntilStatedReset(t *testing.T) {

	account := cnFrequencyAccount(PlatformZhipu, 12, 100)
	resetAt := statedResetIn(30 * time.Hour)

	repo := runCNFrequency429(t, account, zhipuQuotaResetBody(resetAt))

	require.Equal(t, 0, repo.setErrorCalls)
	require.Equal(t, 1, repo.rateLimitedCalls)

	require.True(t, repo.lastRateLimitedAt.Equal(resetAt),
		"want %s, got %s", resetAt.UTC(), repo.lastRateLimitedAt.UTC())
}

// 1308（5 小时上限）实测文案与纯文本响应体同样生效。
func TestHandleUpstreamError_ZhipuQuota429PlainTextAnd1308(t *testing.T) {
	resetAt := statedResetIn(3 * time.Hour)
	stamp := resetAt.In(beijingTestZone).Format("2006-01-02 15:04:05")
	bodies := map[string]string{
		"1308 json":  `{"error":{"code":"1308","message":"已达到 5 小时的使用上限。您的限额将在 ` + stamp + ` 重置。"},"request_id":"x"}`,
		"plain text": `您已达到每周/每月使用上限，您的限额将在 ` + stamp + ` 重置。`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {

			account := cnFrequencyAccount(PlatformZhipu, 100, 40)

			repo := runCNFrequency429(t, account, body)

			require.Equal(t, 1, repo.rateLimitedCalls)
			require.True(t, repo.lastRateLimitedAt.Equal(resetAt),
				"want %s, got %s", resetAt.UTC(), repo.lastRateLimitedAt.UTC())
		})
	}
}

// 文案时间不可用（已过去、超出合理上限、格式不符）时回退到快照最早窗口重置点。
func TestHandleUpstreamError_ZhipuQuota429InvalidStatedResetFallsBackToSnapshot(t *testing.T) {
	cases := map[string]string{
		"past":        zhipuQuotaResetBody(time.Now().Add(-time.Hour)),
		"far future":  zhipuQuotaResetBody(time.Now().Add(40 * 24 * time.Hour)),
		"unparsable":  `{"error":{"code":"1310","message":"您已达到每周/每月使用上限，您的限额将在 2026-13-45 99:00:00 重置。"}}`,
		"no reset at": `{"error":{"code":"1310","message":"您已达到每周/每月使用上限"}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {

			account := cnFrequencyAccount(PlatformZhipu, 100, 40)

			repo := runCNFrequency429(t, account, body)

			require.Equal(t, 1, repo.rateLimitedCalls)
			require.WithinDuration(t, time.Now().Add(2*time.Hour), repo.lastRateLimitedAt, time.Minute,
				"invalid stated reset must fall back to the snapshot window reset")
		})
	}
}

// 非智谱账号（Kimi Coding Plan）即使文案相同也保持原有快照冷却。
func TestHandleUpstreamError_NonZhipuIgnoresStatedReset(t *testing.T) {
	repo := runCNFrequency429(t, cnFrequencyAccount(PlatformKimi, 100, 40), zhipuQuotaResetBody(statedResetIn(30*time.Hour)))
	require.WithinDuration(t, time.Now().Add(2*time.Hour), repo.lastRateLimitedAt, time.Minute)
}

// 文案时间按北京时间（+08:00）解释，不依赖运行环境时区。
func TestParseZhipuQuotaResetTime_UsesBeijingTime(t *testing.T) {
	now := time.Date(2026, 12, 6, 6, 1, 52, 0, time.UTC)
	body := []byte(`{"error":{"code":"1310","message":"您已达到每周/每月使用上限，您的限额将在 2026-12-07 18:05:04 重置。"}}`)

	got := parseZhipuQuotaResetTime(body, now)

	require.NotNil(t, got)
	require.True(t, got.Equal(time.Date(2026, 12, 7, 10, 5, 4, 0, time.UTC)), "got %s", got.UTC())
}

func TestKimiEngineOverloadHonorsQuotaGuard(t *testing.T) {
	body := `{"error":{"type":"engine_overloaded_error","message":"The engine is currently overloaded, please try again later"}}`
	short := runCNFrequency429(t, cnFrequencyAccount(PlatformKimi, 20), body)
	require.WithinDuration(t, time.Now(), short.lastRateLimitedAt, time.Minute)
	full := runCNFrequency429(t, cnFrequencyAccount(PlatformKimi, 100), body)
	require.WithinDuration(t, time.Now().Add(2*time.Hour), full.lastRateLimitedAt, time.Minute)
}
