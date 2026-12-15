package service

import (
	"encoding/json"
	"strings"

	"github.com/TokenFlux/TokenRouter/internal/pkg/apicompat"
	"github.com/tidwall/gjson"
)

// isClaudeAnthropicModel 判断最终模型是否支持 Anthropic 自动缓存。
func isClaudeAnthropicModel(model string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(model)), "claude")
}

// applyChatCompletionsAnthropicAutoCache 只对 Claude API Key 的 Chat 转 Messages 请求补充顶层自动缓存。
//
// OAuth、Setup Token、Vertex、Bedrock 和其他模型维持原有策略。客户端显式关闭时不注入，已有临时缓存对象和有效期保持不变。
func applyChatCompletionsAnthropicAutoCache(
	account *Account,
	mappedModel string,
	chatBody []byte,
	anthropicReq *apicompat.AnthropicRequest,
) {
	if account == nil || anthropicReq == nil || anthropicReq.CacheControl != nil {
		return
	}
	if account.Type != AccountTypeAPIKey || !isClaudeAnthropicModel(mappedModel) {
		return
	}

	if rawCC := gjson.GetBytes(chatBody, "cache_control"); rawCC.Exists() {
		if rawCC.Type == gjson.Null || rawCC.Type == gjson.False {
			return
		}
		if rawCC.IsObject() {
			var cc apicompat.AnthropicCacheControl
			if err := json.Unmarshal([]byte(rawCC.Raw), &cc); err == nil {
				cc.Type = strings.TrimSpace(cc.Type)
				cc.TTL = strings.TrimSpace(cc.TTL)
				if cc.Type == "ephemeral" {
					anthropicReq.CacheControl = &cc
					return
				}
			}
		}
	}

	anthropicReq.CacheControl = &apicompat.AnthropicCacheControl{
		Type: "ephemeral",
	}
}
