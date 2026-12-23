package service

import (
	"regexp"
	"strings"
)

// 继续整条清理 URL，避免路径和自定义查询参数泄露。补齐 JSON 凭据、云服务和第三方令牌。
var contentModerationSecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bhttps?://[^\s"'<>，。；、]+`),
	regexp.MustCompile(`(?i)\b(Bearer\s+)[A-Za-z0-9._~+/=-]{12,}`),
	regexp.MustCompile(`(?i)\b((?:api[_-]?key|x-api-key|apikey|access[_-]?token|refresh[_-]?token|id[_-]?token|session[_-]?token|security[_-]?token|fallback[_-]?credit[_-]?token|token|session|cookie|set[_-]?cookie|authorization|bearer|password|passwd|pwd|secret|client[_-]?secret|private[_-]?key)\b["']?\s*[:=]\s*["']?)([^"'\s,;&}\]\n\r，。；、]{6,})`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`),
	regexp.MustCompile(`(?i)\b(?:sk|sk-proj|sk-ant|sess|rk|pk|ak|api|key|token|secret)[_-][A-Za-z0-9._~+/=-]{12,}\b`),
	regexp.MustCompile(`\b[0-9a-fA-F]{32,}\b`),
	regexp.MustCompile(`\b[A-Za-z0-9_-]{48,}\b`),
	regexp.MustCompile(`\b[A-Za-z0-9+/]{48,}={0,2}\b`),
	regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`),
	regexp.MustCompile(`\bxai-[A-Za-z0-9_-]{12,}\b`),
	regexp.MustCompile(`\bAIza[A-Za-z0-9_-]{30,}\b`),
	regexp.MustCompile(`\bAQ\.Ab[A-Za-z0-9_-]{30,}\b`),
	regexp.MustCompile(`\btk_ref_[A-Za-z0-9_-]{8,}\b`),
	regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
}

func redactContentModerationSecrets(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	out := text
	for idx, pattern := range contentModerationSecretPatterns {
		switch idx {
		case 1, 2:
			out = pattern.ReplaceAllString(out, `${1}[已脱敏]`)
		default:
			out = pattern.ReplaceAllString(out, `[已脱敏]`)
		}
	}
	return out
}
