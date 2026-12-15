package service

import (
	"net/url"
	"strconv"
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
	if !targetsGeminiAIStudio(account) {
		return body
	}
	messages := gjson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return body
	}
	updated := body
	for i, msg := range messages.Array() {
		if msg.Get("role").String() != "assistant" {
			continue
		}
		calls := msg.Get("tool_calls")
		if !calls.IsArray() {
			continue
		}
		for j, call := range calls.Array() {
			if call.Get("extra_content.google.thought_signature").String() != "" {
				continue
			}
			path := "messages." + strconv.Itoa(i) + ".tool_calls." + strconv.Itoa(j) + ".extra_content.google.thought_signature"
			next, err := sjson.SetBytes(updated, path, geminiDummyThoughtSignature)
			if err != nil {
				return body
			}
			updated = next
		}
	}
	return updated
}
