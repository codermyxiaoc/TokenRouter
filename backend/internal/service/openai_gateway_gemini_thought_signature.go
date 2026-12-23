package service

import (
	"net/url"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const geminiAIStudioHost = "generativelanguage.googleapis.com"

// 只对目标为 Gemini AI Studio 的账号补充签名。
func targetsGeminiAIStudio(account *Account) bool {
	if account == nil {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(account.GetOpenAIBaseURL()))
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Hostname(), geminiAIStudioHost)
}

// 回放 Gemini 工具调用时补齐缺失的思考签名。
//
// 优先保留上游已经返回的原始签名。
func ensureGeminiChatThoughtSignatures(account *Account, body []byte) []byte {
	if !targetsGeminiAIStudio(account) || len(body) == 0 {
		return body
	}
	messages := parseRawJSONView(body).Get("messages")
	if !messages.IsArray() {
		return body
	}
	var edits []jsonSpanEdit
	failed := false
	messages.ForEach(func(_, msg gjson.Result) bool {
		if msg.Get("role").String() != "assistant" {
			return true
		}
		calls := msg.Get("tool_calls")
		if !calls.IsArray() {
			return true
		}
		calls.ForEach(func(_, call gjson.Result) bool {
			if call.Get("extra_content.google.thought_signature").String() != "" {
				return true
			}
			rewritten, err := sjson.Set(call.Raw, "extra_content.google.thought_signature", geminiDummyThoughtSignature)
			if err != nil {
				failed = true
				return false
			}
			edit, ok := newJSONSpanEdit(call, rewritten)
			if !ok {
				failed = true
				return false
			}
			edits = append(edits, edit)
			return true
		})
		return !failed
	})
	if failed || len(edits) == 0 {
		return body
	}
	if out, ok := applyJSONSpanEdits(body, edits); ok {
		return out
	}
	return body
}
