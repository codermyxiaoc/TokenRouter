package service

import (
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
)

var ccVersionInBillingRe = regexp.MustCompile(`cc_version=\d+\.\d+\.\d+`)

var ccThirdPartyEntrypointInBillingRe = regexp.MustCompile(`(?i)\bcc_entrypoint=claude-(?:[a-z0-9]+-)+3p([;\s]|$)`)

var ccVersionWithFingerprintInBillingRe = regexp.MustCompile(`cc_version=\d+\.\d+\.\d+\.[0-9a-fA-F]{3}\b`)

// @project-doc docs/interfaces/anthropic_upstream.md#claude_billing_fingerprint
func effectiveBillingUserAgent(mimicUserAgent, tokenType string, mimicClaudeCode bool, fingerprint *Fingerprint) string {
	if tokenType == "oauth" && mimicClaudeCode {
		return mimicUserAgent
	}
	if fingerprint == nil {
		return ""
	}
	return fingerprint.UserAgent
}

// 同步 OAuth 实际出站版本与入口信息，不处理客户端正文。
func syncOAuthBillingHeader(body []byte, mimicUserAgent, tokenType string, mimicClaudeCode bool, fingerprint *Fingerprint, clientUA string) []byte {
	billingUA := effectiveBillingUserAgent(mimicUserAgent, tokenType, mimicClaudeCode, fingerprint)
	if billingUA == "" && tokenType == "oauth" && hasClaudeCLIThirdPartyMarker(clientUA) {
		if sanitized, usedFallback := sanitizeClaudeOAuthUserAgentWithFallback(clientUA, mimicUserAgent); usedFallback {
			billingUA = sanitized
		}
	}
	return rewriteBillingHeaderBlocks(body, ExtractCLIVersion(billingUA), tokenType == "oauth")
}

func syncBillingHeaderVersion(body []byte, userAgent string) []byte {
	return rewriteBillingHeaderBlocks(body, ExtractCLIVersion(userAgent), false)
}

func rewriteBillingHeaderBlocks(body []byte, version string, sanitizeThirdPartyEntrypoint bool) []byte {
	if len(body) == 0 || (version == "" && !sanitizeThirdPartyEntrypoint) {
		return body
	}

	systemResult := parseRawJSONView(body).Get("system")
	if !systemResult.IsArray() {
		return body
	}

	replacement := ""
	if version != "" {
		replacement = "cc_version=" + version
	}
	fingerprintedReplacement := ""
	var edits []jsonSpanEdit
	systemResult.ForEach(func(_, item gjson.Result) bool {
		text := item.Get("text")
		if !text.Exists() || text.Type != gjson.String {
			return true
		}
		rawText := text.String()
		if !strings.HasPrefix(rawText, "x-anthropic-billing-header") {
			return true
		}
		newText := rawText
		if version != "" {
			if fingerprintedReplacement == "" {
				fingerprintedReplacement = replacement + "." + computeClaudeCodeFingerprint(body, version)
			}
			newText = ccVersionWithFingerprintInBillingRe.ReplaceAllString(newText, fingerprintedReplacement)
			newText = ccVersionInBillingRe.ReplaceAllString(newText, replacement)
		}
		if sanitizeThirdPartyEntrypoint {
			newText = ccThirdPartyEntrypointInBillingRe.ReplaceAllString(newText, "cc_entrypoint=cli$1")
		}
		if newText != rawText {
			if edit, ok := newJSONSpanEdit(text, string(appendSJSONString(nil, newText))); ok {
				edits = append(edits, edit)
			}
		}
		return true
	})
	if out, ok := applyJSONSpanEdits(body, edits); ok {
		return out
	}
	return body
}
