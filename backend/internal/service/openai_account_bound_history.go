package service

import (
	"fmt"
	"net/http"
	"strings"
)

// 部分第三方上游用固定文案拒绝来自其他账号的历史，不含错误码。
const openAIAccountBoundHistoryMessage = "this request contains account-bound history or file references"

// 只匹配开头，避免客户文本中引用相同文案而误触发。
func isOpenAIAccountBoundHistoryError(statusCode int, body []byte) bool {
	if statusCode != http.StatusBadRequest {
		return false
	}
	message := strings.ToLower(strings.TrimSpace(extractUpstreamErrorMessage(body)))
	return strings.HasPrefix(message, openAIAccountBoundHistoryMessage)
}

// 只去除加密历史和失效的服务端条目标识，不丢弃用户输入、工具调用关联和文件引用。
// 仍需依赖原账号时不得重试。
// 原密文在创建它的账号下仍可能有效，不纳入失效摘要。
func buildOpenAISelfContainedRetryBody(body []byte) ([]byte, bool, error) {
	var reqBody map[string]any
	if err := decodeOpenAIJSONUseNumber(body, &reqBody); err != nil {
		return nil, false, fmt.Errorf("decode account-bound history retry body: %w", err)
	}
	input, ok := reqBody["input"].([]any)
	if !ok {
		return nil, false, nil
	}

	kept := make([]any, 0, len(input))
	removedCiphertext := false
	for _, rawItem := range input {
		item, ok := rawItem.(map[string]any)
		if !ok {
			kept = append(kept, rawItem)
			continue
		}
		_, encrypted := item["encrypted_content"]
		itemType, _ := item["type"].(string)
		switch strings.TrimSpace(itemType) {
		case "reasoning":
			removedCiphertext = removedCiphertext || encrypted
			continue
		case "compaction", "compaction_summary":
			if encrypted {
				removedCiphertext = true
				continue
			}
		case "", "message", "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output":
			delete(item, "id")
		}
		kept = append(kept, item)
	}
	if !removedCiphertext || len(kept) == 0 {
		return nil, false, nil
	}
	reqBody["input"] = kept
	if openAIRequestNeedsOriginalAccount(reqBody) {
		return nil, false, nil
	}
	retryBody, err := marshalOpenAIUpstreamJSON(reqBody)
	if err != nil {
		return nil, false, fmt.Errorf("serialize account-bound history retry body: %w", err)
	}
	return retryBody, true, nil
}

func openAIRequestNeedsOriginalAccount(reqBody map[string]any) bool {
	for _, key := range []string{"previous_response_id", "conversation"} {
		if isNonEmptyOpenAIReference(reqBody[key]) {
			return true
		}
	}
	return hasOpenAIAccountBoundReference(reqBody["input"]) || hasOpenAIAccountBoundReference(reqBody["tools"])
}

// 无法确认时保留上游原始错误，避免静默删除用户内容。
func hasOpenAIAccountBoundReference(value any) bool {
	switch typed := value.(type) {
	case []any:
		for _, item := range typed {
			if hasOpenAIAccountBoundReference(item) {
				return true
			}
		}
	case map[string]any:
		if typed["type"] == "item_reference" {
			return true
		}
		for key, nested := range typed {
			switch key {
			case "encrypted_content", "file_id", "file_ids", "vector_store_ids", "container_id":
				if isNonEmptyOpenAIReference(nested) {
					return true
				}
			case "container":
				if id, ok := nested.(string); ok && id != "" {
					return true
				}
			case "parameters":
				// 工具参数声明可能定义 file_id 字段，不属于真实文件引用。
				continue
			}
			if hasOpenAIAccountBoundReference(nested) {
				return true
			}
		}
	}
	return false
}

func isNonEmptyOpenAIReference(value any) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(typed) != ""
	case []any:
		return len(typed) > 0
	default:
		return true
	}
}
