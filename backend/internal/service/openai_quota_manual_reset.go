package service

import (
	"strings"
	"time"
)

// earliestOpenAIResetCreditID 只在清单完整且所有到期时间有效时指定最早到期的卡。
// 明细缺失或时间不可解析时保留原有的上游自选行为。
func earliestOpenAIResetCreditID(details *openAIRateLimitResetCreditDetails) string {
	if details == nil || len(details.AutoResetCandidates) == 0 {
		return ""
	}
	candidates := details.AutoResetCandidates
	if len(candidates) < details.AvailableCreditCount {
		return ""
	}
	if details.AvailableCount != nil && len(candidates) < *details.AvailableCount {
		return ""
	}
	earliest := -1
	var earliestAt time.Time
	for i, candidate := range candidates {
		expiresAt, err := time.Parse(time.RFC3339, candidate.ExpiresAt)
		if err != nil {
			return ""
		}
		if earliest < 0 || expiresAt.Before(earliestAt) {
			earliest, earliestAt = i, expiresAt
		}
	}
	return strings.TrimSpace(candidates[earliest].ID)
}
