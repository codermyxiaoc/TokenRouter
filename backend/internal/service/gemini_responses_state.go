package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/pkg/apicompat"
	"github.com/TokenFlux/TokenRouter/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"
)

const (
	geminiResponsesStateDefaultTTL      = 24 * time.Hour
	geminiResponsesStateWriteTimeout    = 5 * time.Second
	geminiResponsesStateMaxPayloadBytes = 4 * 1024 * 1024 // 4 MiB
	geminiResponsesStateMaxIDBytes      = 256
)

// ErrGeminiResponsesStateNotFound 表示历史缺失或当前调用方无权使用。
var ErrGeminiResponsesStateNotFound = errors.New("gemini responses state not found")

// GeminiResponsesStateCache 是可选的 Redis 会话缓存，支持无状态 Gemini 上游的历史回放。
type GeminiResponsesStateCache interface {
	SetGeminiResponsesState(ctx context.Context, responseID string, payload []byte, ttl time.Duration) error
	GetGeminiResponsesState(ctx context.Context, responseID string) ([]byte, error)
}

type geminiResponsesStoredState struct {
	GroupID  int64             `json:"group_id"`
	UserID   int64             `json:"user_id,omitempty"`
	APIKeyID int64             `json:"api_key_id,omitempty"`
	Items    []json.RawMessage `json:"items"`
}

// geminiResponsesTurn 仅在用户明确要求保存时存在，记录还原给客户端的内容。
type geminiResponsesTurn struct {
	ctx   context.Context
	items []json.RawMessage
}

func (s *GeminiMessagesCompatService) storeGeminiResponsesPayload(c *gin.Context, turn *geminiResponsesTurn, payload []byte) {
	if turn == nil {
		return
	}
	var response apicompat.ResponsesResponse
	if json.Unmarshal(payload, &response) == nil && response.ID != "" {
		s.saveGeminiResponsesState(turn.ctx, c, response.ID, turn.items, response.Output)
	}
}

// 分组归属取自中间件完成智能或复合 Key 解析后的实际分组。
func geminiResponsesGroupID(c *gin.Context) int64 {
	if c != nil {
		if raw, ok := c.Get("api_key"); ok {
			if key, ok := raw.(*APIKey); ok && key != nil {
				return derefGroupID(key.GroupID)
			}
		}
	}
	return 0
}

func geminiResponsesOwnerFromContext(c *gin.Context) openAIHTTPResponseOwner {
	if c == nil {
		return openAIHTTPResponseOwner{}
	}
	if raw, ok := c.Get(openAIHTTPResponseOwnerContextKey); ok {
		if owner, ok := raw.(openAIHTTPResponseOwner); ok && (owner.userID > 0 || owner.apiKeyID > 0) {
			return owner
		}
	}
	if raw, ok := c.Get("api_key"); ok {
		if key, ok := raw.(*APIKey); ok && key != nil {
			return openAIHTTPResponseOwner{userID: key.UserID, apiKeyID: key.ID}
		}
	}
	return openAIHTTPResponseOwner{}
}

func (s *GeminiMessagesCompatService) loadGeminiResponsesState(
	ctx context.Context,
	c *gin.Context,
	responseID string,
) (*geminiResponsesStoredState, error) {
	responseID = strings.TrimSpace(responseID)
	if responseID == "" || len(responseID) > geminiResponsesStateMaxIDBytes {
		return nil, ErrGeminiResponsesStateNotFound
	}

	var payload []byte
	if stateCache, ok := s.cache.(GeminiResponsesStateCache); ok && stateCache != nil {
		var err error
		payload, err = stateCache.GetGeminiResponsesState(ctx, responseID)
		if err != nil {
			if errors.Is(err, ErrGeminiResponsesStateNotFound) {
				return nil, ErrGeminiResponsesStateNotFound
			}
			logger.L().Warn("gemini_responses: failed to read state cache",
				zap.Error(err),
			)
			return nil, err
		}
	}

	if len(payload) == 0 || len(payload) > geminiResponsesStateMaxPayloadBytes {
		return nil, ErrGeminiResponsesStateNotFound
	}

	var stored geminiResponsesStoredState
	if err := json.Unmarshal(payload, &stored); err != nil {
		return nil, ErrGeminiResponsesStateNotFound
	}

	caller := geminiResponsesOwnerFromContext(c)
	// 缺少授权、同用户更换密钥或切换分组，均不得读取另一会话的正文。
	if caller.userID <= 0 || caller.apiKeyID <= 0 || stored.UserID != caller.userID || stored.APIKeyID != caller.apiKeyID || stored.GroupID != geminiResponsesGroupID(c) {
		return nil, ErrGeminiResponsesStateNotFound
	}
	return &stored, nil
}

func (s *GeminiMessagesCompatService) saveGeminiResponsesState(
	ctx context.Context,
	c *gin.Context,
	responseID string,
	resolvedInputItems []json.RawMessage,
	outputs []apicompat.ResponsesOutput,
) {
	responseID = strings.TrimSpace(responseID)
	if responseID == "" || len(responseID) > geminiResponsesStateMaxIDBytes {
		return
	}

	outputItems := responsesOutputToInputItems(outputs)
	combined := make([]json.RawMessage, 0, len(resolvedInputItems)+len(outputItems))
	combined = append(combined, resolvedInputItems...)
	combined = append(combined, outputItems...)
	if len(combined) == 0 {
		return
	}

	owner := geminiResponsesOwnerFromContext(c)
	if owner.userID <= 0 || owner.apiKeyID <= 0 {
		return
	}
	payload, err := json.Marshal(geminiResponsesStoredState{
		GroupID:  geminiResponsesGroupID(c),
		UserID:   owner.userID,
		APIKeyID: owner.apiKeyID,
		Items:    combined,
	})
	if err != nil {
		return
	}
	if len(payload) > geminiResponsesStateMaxPayloadBytes {
		logger.L().Debug("gemini_responses: skipping state cache write because payload exceeds limit",
			zap.Int("payload_bytes", len(payload)),
		)
		return
	}

	if stateCache, ok := s.cache.(GeminiResponsesStateCache); ok && stateCache != nil {
		// 客户端收到终止帧后可能立即断开，限时写入独立于请求取消。
		writeBaseCtx := context.Background()
		if ctx != nil {
			writeBaseCtx = context.WithoutCancel(ctx)
		}
		writeCtx, cancel := context.WithTimeout(writeBaseCtx, geminiResponsesStateWriteTimeout)
		defer cancel()
		if err := stateCache.SetGeminiResponsesState(writeCtx, responseID, payload, geminiResponsesStateDefaultTTL); err != nil {
			logger.L().Warn("gemini_responses: failed to write state cache",
				zap.Error(err),
			)
		}
		return
	}
}

func (s *GeminiMessagesCompatService) resolveGeminiResponsesPreviousHistory(
	ctx context.Context,
	c *gin.Context,
	body []byte,
) (rewrittenBody []byte, resolvedInputItems []json.RawMessage, shouldStore bool, prevID string, err error) {
	// 本项目默认不保存网关请求正文。明确开启存储后才写入限时的会话缓存。
	shouldStore = gjson.GetBytes(body, "store").Type == gjson.True
	prevID = strings.TrimSpace(gjson.GetBytes(body, "previous_response_id").String())
	if !shouldStore && prevID == "" {
		return body, nil, false, "", nil
	}

	var currentInputRaw json.RawMessage
	if inputVal := gjson.GetBytes(body, "input"); inputVal.Exists() {
		currentInputRaw = json.RawMessage(inputVal.Raw)
	}
	currentItems, err := normalizeResponsesInputToItems(currentInputRaw)
	if err != nil {
		return nil, nil, shouldStore, "", err
	}

	if prevID == "" {
		return body, currentItems, shouldStore, "", nil
	}

	stored, err := s.loadGeminiResponsesState(ctx, c, prevID)
	if err != nil {
		return nil, nil, shouldStore, prevID, err
	}

	combined := make([]json.RawMessage, 0, len(stored.Items)+len(currentItems))
	combined = append(combined, stored.Items...)
	combined = append(combined, currentItems...)

	combinedJSON, err := json.Marshal(combined)
	if err != nil {
		return nil, nil, shouldStore, prevID, err
	}

	updated, err := sjson.SetRawBytes(body, "input", combinedJSON)
	if err != nil {
		return nil, nil, shouldStore, prevID, err
	}
	updated, err = sjson.DeleteBytes(updated, "previous_response_id")
	if err != nil {
		return nil, nil, shouldStore, prevID, err
	}

	return updated, combined, shouldStore, prevID, nil
}

func normalizeResponsesInputToItems(inputRaw json.RawMessage) ([]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(inputRaw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil, err
		}
		itemBytes, err := json.Marshal(map[string]any{
			"type":    "message",
			"role":    "user",
			"content": text,
		})
		if err != nil {
			return nil, err
		}
		return []json.RawMessage{itemBytes}, nil
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, err
		}
		return items, nil
	case '{':
		return []json.RawMessage{append([]byte(nil), trimmed...)}, nil
	default:
		return nil, errors.New("invalid responses input format")
	}
}

func responsesOutputToInputItems(outputs []apicompat.ResponsesOutput) []json.RawMessage {
	if len(outputs) == 0 {
		return nil
	}
	items := make([]json.RawMessage, 0, len(outputs))
	for _, out := range outputs {
		switch out.Type {
		case "message":
			role := out.Role
			if role == "" {
				role = "assistant"
			}
			parts := make([]map[string]any, 0, len(out.Content))
			for _, part := range out.Content {
				switch part.Type {
				case "output_text", "":
					if part.Text != "" {
						parts = append(parts, map[string]any{
							"type": "output_text",
							"text": part.Text,
						})
					}
				case "refusal":
					if part.Refusal != "" {
						parts = append(parts, map[string]any{
							"type":    "refusal",
							"refusal": part.Refusal,
						})
					}
				}
			}
			if len(parts) == 0 {
				continue
			}
			raw, err := json.Marshal(map[string]any{
				"type":    "message",
				"role":    role,
				"content": parts,
			})
			if err == nil {
				items = append(items, raw)
			}
		case "function_call":
			item := map[string]any{
				"type":      "function_call",
				"id":        out.ID,
				"call_id":   out.CallID,
				"name":      out.Name,
				"arguments": out.Arguments,
			}
			if out.Namespace != "" {
				item["namespace"] = out.Namespace
			}
			raw, err := json.Marshal(item)
			if err == nil {
				items = append(items, raw)
			}
		case "custom_tool_call":
			raw, err := json.Marshal(map[string]any{
				"type":    "custom_tool_call",
				"id":      out.ID,
				"call_id": out.CallID,
				"name":    out.Name,
				"input":   out.Input,
			})
			if err == nil {
				items = append(items, raw)
			}
		case "tool_search_call":
			var args any = json.RawMessage("{}")
			if trimmed := strings.TrimSpace(out.Arguments); trimmed != "" {
				if gjson.Valid(trimmed) {
					args = json.RawMessage(trimmed)
				} else {
					args = trimmed
				}
			}
			raw, err := json.Marshal(map[string]any{
				"type":      "tool_search_call",
				"id":        out.ID,
				"call_id":   out.CallID,
				"execution": "client",
				"arguments": args,
			})
			if err == nil {
				items = append(items, raw)
			}
		}
	}
	return items
}
