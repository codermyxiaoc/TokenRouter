package service

import (
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// OpenAIChatReasoningContentExtraKey 允许兼容上游显式补齐 Chat 的推理字段。
const OpenAIChatReasoningContentExtraKey = "openai_chat_reasoning_content"

// 自动兼容只看本次 Chat 的真实地址和映射后模型，历史管理会话快照不能决定出站协议。
func rawChatCompletionsReasoningCompatEnabled(account *Account, upstreamModel string) bool {
	if account == nil || account.Type != AccountTypeAPIKey {
		return false
	}
	return account.IsOpenAIApiKey() && account.getExtraBool(OpenAIChatReasoningContentExtraKey) ||
		isDeepSeekModel(upstreamModel) && isOllamaCloudOutboundBaseURL(account.GetOpenAIBaseURL())
}

// Chat 原生和两条回退路径均在完成模型映射后调用。限额与推理兼容独立判断。
func applyRawChatCompletionsReasoningCompatRequest(account *Account, body []byte) []byte {
	if account == nil || account.Type != AccountTypeAPIKey || len(body) == 0 {
		return body
	}
	official := isOllamaCloudOutboundBaseURL(account.GetOpenAIBaseURL())
	if account.IsOpenAIApiKey() && account.getExtraBool(OpenAIChatReasoningContentExtraKey) ||
		official && isDeepSeekModel(gjson.GetBytes(body, "model").String()) {
		body = normalizeOllamaCloudChatCompletionsRequest(body)
	}
	if official {
		body = clampOllamaCloudMaxTokens(account, body)
	}
	return body
}

func applyRawChatCompletionsReasoningCompatResponse(account *Account, upstreamModel string, body []byte) []byte {
	if !rawChatCompletionsReasoningCompatEnabled(account, upstreamModel) || len(body) == 0 {
		return body
	}
	return normalizeOllamaCloudChatCompletionsResponseJSON(body)
}

func normalizeOllamaCloudChatCompletionsRequest(body []byte) []byte {
	if !gjson.ValidBytes(body) {
		return body
	}
	messages := gjson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return body
	}
	var edits []jsonObjectStringFieldEdit
	var indexes []int
	for i, msg := range messages.Array() {
		if msg.Get("role").String() != "assistant" {
			continue
		}
		reasoningContent, ok := jsonNonEmptyString(msg.Get("reasoning_content"))
		if !ok {
			continue
		}
		if _, has := jsonNonEmptyString(msg.Get("reasoning")); has {
			continue
		}
		if _, has := jsonNonEmptyString(msg.Get("thinking")); has {
			continue
		}
		edits = append(edits, jsonObjectStringFieldEdit{object: msg, value: reasoningContent})
		indexes = append(indexes, i)
	}
	if len(edits) == 0 {
		return body
	}
	if updated, ok := setStringFieldInJSONObjects(body, "reasoning", edits); ok {
		return updated
	}
	// 无法可靠定位时逐条改写（输出相同，只是每条都复制一次请求体）。
	updated := body
	for k, i := range indexes {
		next, err := sjson.SetBytes(updated, "messages."+strconv.Itoa(i)+".reasoning", edits[k].value)
		if err != nil {
			return body
		}
		updated = next
	}
	return updated
}

func normalizeOllamaCloudChatCompletionsResponseJSON(body []byte) []byte {
	if !gjson.ValidBytes(body) {
		return body
	}
	choices := gjson.GetBytes(body, "choices")
	if !choices.IsArray() {
		return body
	}
	updated := body
	changed := false
	for i, choice := range choices.Array() {
		for _, container := range []string{"message", "delta"} {
			obj := choice.Get(container)
			if !obj.Exists() || !obj.IsObject() {
				continue
			}
			if obj.Get("reasoning_content").Exists() {
				continue
			}
			src, ok := jsonNonEmptyString(obj.Get("reasoning"))
			if !ok {
				src, ok = jsonNonEmptyString(obj.Get("thinking"))
			}
			if !ok {
				continue
			}
			next, err := sjson.SetBytes(updated, "choices."+strconv.Itoa(i)+"."+container+".reasoning_content", src)
			if err != nil {
				return body
			}
			updated = next
			changed = true
		}
	}
	if !changed {
		return body
	}
	return updated
}

func normalizeOllamaCloudChatCompletionsSSELine(line string) string {
	payload, ok := extractOpenAISSEDataLine(line)
	if !ok {
		return line
	}
	trimmed := strings.TrimSpace(payload)
	if trimmed == "" || trimmed == "[DONE]" {
		return line
	}
	rewritten := normalizeOllamaCloudChatCompletionsResponseJSON([]byte(payload))
	if string(rewritten) == payload {
		return line
	}
	prefixLen := len(line) - len(payload)
	if prefixLen < 0 {
		return line
	}
	return line[:prefixLen] + string(rewritten)
}

func jsonNonEmptyString(v gjson.Result) (string, bool) {
	if v.Type != gjson.String || v.Str == "" {
		return "", false
	}
	return v.Str, true
}
