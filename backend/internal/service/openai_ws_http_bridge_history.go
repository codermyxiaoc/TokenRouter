package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"

	coderws "github.com/coder/websocket"
	"github.com/tidwall/gjson"
)

const (
	ResponsesWSBridgeHistoryLimit        = 64 << 20
	responsesWSBridgeProcessHistoryLimit = 512 << 20

	responsesWSBridgeHistoryItemOverhead = 64
)

var ErrResponsesWSBridgeHistoryLimit = errors.New("responses websocket bridge replay history unavailable")

func NewResponsesWSBridgeHistoryCloseError() error {
	return NewOpenAIWSClientCloseError(coderws.StatusTryAgainLater,
		"bridge replay history unavailable; reconnect and send full input", ErrResponsesWSBridgeHistoryLimit)
}

type responsesWSBridgeProcessHistory struct {
	bytes     atomic.Int64
	overflows atomic.Uint64
}

var sharedResponsesWSBridgeHistory responsesWSBridgeProcessHistory

// 每条连接按串行回合记账，所有连接共用原子进程预算。
type ResponsesWSBridgeHistory struct {
	bytes int
}

func (h *ResponsesWSBridgeHistory) TryReserve(size int) bool {
	if size > ResponsesWSBridgeHistoryLimit-h.bytes {
		return false
	}
	for {
		current := sharedResponsesWSBridgeHistory.bytes.Load()
		if int64(size) > responsesWSBridgeProcessHistoryLimit-current {
			return false
		}
		if sharedResponsesWSBridgeHistory.bytes.CompareAndSwap(current, current+int64(size)) {
			h.bytes += size
			return true
		}
	}
}

func (h *ResponsesWSBridgeHistory) Release(size int) {
	h.bytes -= size
	sharedResponsesWSBridgeHistory.bytes.Add(-int64(size))
}

func (h *ResponsesWSBridgeHistory) LogSize(path string) {
	logOpenAIWSModeDebug("bridge_history_bytes path=%s connection_bytes=%d process_bytes=%d",
		path, h.bytes, sharedResponsesWSBridgeHistory.bytes.Load())
}

func (h *ResponsesWSBridgeHistory) LogReservationFailure(path string, size int) {
	reason := "process"
	if size > ResponsesWSBridgeHistoryLimit-h.bytes {
		reason = "connection"
	}
	h.LogLimit(path, reason)
}

func (h *ResponsesWSBridgeHistory) LogLimit(path, reason string) {
	total := sharedResponsesWSBridgeHistory.overflows.Add(1)
	logOpenAIWSModeWarn("bridge_history_limit path=%s reason=%s connection_bytes=%d process_bytes=%d overflows_total=%d",
		path, reason, h.bytes, sharedResponsesWSBridgeHistory.bytes.Load(), total)
}

func ResponsesWSBridgeReplayInputFits(payload []byte, limit int) bool {
	input := gjson.Get(openAIWSPayloadStringView(payload), "input")
	if !input.IsArray() {
		return !input.Exists() || len(input.Raw)+responsesWSBridgeHistoryItemOverhead <= limit
	}
	remaining := limit - len(input.Raw)
	input.ForEach(func(_, _ gjson.Result) bool {
		remaining -= responsesWSBridgeHistoryItemOverhead
		return remaining >= 0
	})
	return remaining >= 0
}

func ResponsesWSBridgeReplayItemsBytes(items []json.RawMessage) int {
	size := len(items) * responsesWSBridgeHistoryItemOverhead
	for _, item := range items {
		size += len(item)
	}
	return size
}

// 两条历史可共享正文，按底层切片归属统计并保守估算散列等开销。
func ResponsesWSBridgeReplayUnionBytes(a, b []json.RawMessage) int {
	if len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0]) {
		return ResponsesWSBridgeReplayItemsBytes(a)
	}
	size := ResponsesWSBridgeReplayItemsBytes(a) + len(b)*responsesWSBridgeHistoryItemOverhead

	prefix := 0
	for prefix < len(a) && prefix < len(b) && sameResponsesWSBridgeReplayBody(a[prefix], b[prefix]) {
		prefix++
	}
	seen := make(map[*byte]int, len(a)-prefix)
	for _, item := range a[prefix:] {
		if len(item) > 0 {
			seen[&item[0]] = len(item)
		}
	}
	for _, item := range b[prefix:] {
		if len(item) == 0 {
			continue
		}
		if seenLen, shared := seen[&item[0]]; !shared || seenLen != len(item) {
			size += len(item)
		}
	}
	return size
}

func sameResponsesWSBridgeReplayBody(a, b json.RawMessage) bool {
	if len(a) != len(b) {
		return false
	}
	return len(a) == 0 || &a[0] == &b[0]
}

// 回放正文单独持有，避免只用少量条目却保留整个客户端数据帧。
func CloneResponsesWSBridgeReplayItems(items []json.RawMessage) []json.RawMessage {
	if len(items) == 0 {
		return nil
	}
	out := make([]json.RawMessage, len(items))
	for i, item := range items {
		out[i] = bytes.Clone(item)
	}
	return out
}

// 压缩命令只在本轮执行，完成转发才消费，重试时保留。
// 两条回放路径采用相同的压缩窗口，保留压缩项之后的配置更新。
func openAIWSBridgeNextHistory(platform string, input, failover []json.RawMessage, result *OpenAIForwardResult) ([]json.RawMessage, []json.RawMessage) {
	output := result.wsAccountFailoverReplayInput
	if n := len(input); platform == PlatformOpenAI && n > 0 && gjson.GetBytes(input[n-1], "type").Str == openAICompactionTriggerItemType {
		for i := len(output) - 1; i >= 0; i-- {
			item := gjson.Parse(openAIWSPayloadStringView(output[i]))
			if isResponsesCompactionItemType(item.Get("type").Str) && item.Get("encrypted_content").Str != "" {
				window := slices.Clone(output[i:])
				return window, window
			}
		}
		// 无压缩结果时保留原上下文。
		input = input[:n-1]
		if m := len(failover); m > 0 && gjson.GetBytes(failover[m-1], "type").Str == openAICompactionTriggerItemType {
			failover = failover[:m-1]
		}
	}
	return combineOpenAIWSReplayItems(input, result.wsReplayInput), combineOpenAIWSReplayItems(failover, output)
}

const openAIWSLegacyBridgeHistoryPath = "openai_grok"

type openAIWSLegacyBridgeHistory struct {
	budget *ResponsesWSBridgeHistory
	held   int
}

func (h *openAIWSLegacyBridgeHistory) reserve(size int) bool {
	if !h.budget.TryReserve(size) {
		h.budget.LogReservationFailure(openAIWSLegacyBridgeHistoryPath, size)
		return false
	}
	h.held += size
	return true
}

func (h *openAIWSLegacyBridgeHistory) resize(size int) bool {
	if size > h.held {
		return h.reserve(size - h.held)
	}
	h.budget.Release(h.held - size)
	h.held = size
	return true
}

func (h *openAIWSLegacyBridgeHistory) close() {
	h.resize(0)
	h.budget.LogSize(openAIWSLegacyBridgeHistoryPath)
}
