package service

import (
	"strconv"
	"strings"

	"github.com/TokenFlux/TokenRouter/internal/pkg/openai_compat"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Ollama Cloud 的 OpenAI 兼容 /v1/chat/completions 把思维放在 reasoning / thinking，
// 而 DeepSeek/OpenAI 客户端只认 reasoning_content。仅在 raw CC 直转路径上做 wire JSON
// 双向补齐，不改 CC↔Responses / Anthropic / Grok 桥。vLLM、SGLang 等自托管上游同样
// 返回 reasoning，其 OpenAI API Key 账号可通过 OpenAIChatReasoningContentExtraKey 启用
// 同一套补齐。

// OpenAIChatReasoningContentExtraKey 是账号 extra 中的可选开关，通过 admin 账号更新 API
// 的 extra 字段设置。为 true 时，OpenAI API Key 账号在 raw CC 直转路径上启用与 Ollama
// Cloud 相同的 reasoning 字段补齐。
const OpenAIChatReasoningContentExtraKey = "openai_chat_reasoning_content"

// OpenAI API Key 可明确启用这一转换，Ollama 仍以实际账号协议判断。
func rawChatCompletionsReasoningCompatEnabled(account *Account) bool {
	return isOllamaCloudRawChatCompletionsAccount(account) || account != nil && account.IsOpenAIApiKey() && account.getExtraBool(OpenAIChatReasoningContentExtraKey)
}

func isOllamaCloudRawChatCompletionsAccount(account *Account) bool {
	if account == nil || account.Platform != PlatformOpenAI || account.Type != AccountTypeAPIKey {
		return false
	}
	// fork 将手动模式与探测状态分开存储；两者合并后的实际协议为 Chat 时才启用桥。
	if openai_compat.ResolveUpstreamTextProtocol(
		account.Extra,
		openai_compat.TextProtocolResponses,
	) != openai_compat.TextProtocolChatCompletions {
		return false
	}
	if accountHasOllamaCloudUsageExtra(account) {
		return true
	}
	if account.Credentials == nil {
		return false
	}
	baseURL, _ := account.Credentials["base_url"].(string)
	return isOllamaCloudBaseURL(baseURL)
}

func accountHasOllamaCloudUsageExtra(account *Account) bool {
	if account == nil || account.Extra == nil {
		return false
	}
	for _, key := range []string{
		OllamaCloudUsageSessionExtraKey,
		OllamaCloudUsageAutoRefreshExtraKey,
		OllamaCloudUsageSnapshotExtraKey,
	} {
		if _, ok := account.Extra[key]; ok {
			return true
		}
	}
	return false
}

func applyRawChatCompletionsReasoningCompatRequest(account *Account, body []byte) []byte {
	if !rawChatCompletionsReasoningCompatEnabled(account) || len(body) == 0 {
		return body
	}
	body = normalizeOllamaCloudChatCompletionsRequest(body)
	return clampOllamaCloudMaxTokens(account, body)
}

func applyRawChatCompletionsReasoningCompatResponse(account *Account, body []byte) []byte {
	if !rawChatCompletionsReasoningCompatEnabled(account) || len(body) == 0 {
		return body
	}
	return normalizeOllamaCloudChatCompletionsResponseJSON(body)
}

func applyRawChatCompletionsReasoningCompatSSELine(account *Account, line string) string {
	if !rawChatCompletionsReasoningCompatEnabled(account) || line == "" {
		return line
	}
	return normalizeOllamaCloudChatCompletionsSSELine(line)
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
