package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/TokenFlux/TokenRouter/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var openAIResponsesNamespaceFieldBytes = []byte(`"namespace"`)

const openAIResponsesNamespaceNamesContextKey = "openai_responses_namespace_names"

// shouldFlattenOpenAIResponsesNamespaces 判定原生 Responses 转发前是否摊平
// Codex namespace 工具。OAuth 普通 Responses 默认保留 namespace，避免破坏模型按
// functions.<namespace>.<tool> 寻址的约定；compact 端点及账号兼容开关保持旧行为。
// WSv2 出口不经过 HTTP 回程还原，因此始终保持 namespace 原样。
func shouldFlattenOpenAIResponsesNamespaces(
	account *Account,
	transport OpenAIUpstreamTransport,
	passthroughEnabled bool,
	compactPath bool,
) bool {
	if account == nil || !account.IsOpenAIOAuthLike() {
		return false
	}
	if !compactPath && !account.IsOpenAIResponsesFlattenNamespacesEnabled() {
		return false
	}
	if transport == OpenAIUpstreamTransportResponsesWebsocketV2 && !passthroughEnabled {
		return false
	}
	return true
}

// shouldStripOpenAIResponsesInputNamespaces removes residual input item
// namespaces for OpenAI OAuth and API Key HTTP forwarding. Native WSv2 keeps
// namespaces because that protocol supports them and does not restore payloads.
func shouldStripOpenAIResponsesInputNamespaces(account *Account, transport OpenAIUpstreamTransport, passthroughEnabled bool) bool {
	if account == nil || (!account.IsOpenAIOAuthLike() && !account.IsOpenAIApiKey()) {
		return false
	}
	if transport == OpenAIUpstreamTransportResponsesWebsocketV2 && !passthroughEnabled {
		return false
	}
	return true
}

// shouldKeepOpenAIResponsesToolCallNamespaces 判定清理 input 残留 namespace 时是否
// 保留工具调用项上的 namespace。
//
// 上游对这个字段有两套互斥要求，先判断出口与端点，API Key 再核对工具声明：
//   - /backend-api/codex/responses 会按 namespace 解析历史调用，缺字段直接 400
//     `Missing namespace for function_call '...'. Round-trip the model's
//     function_call item with its namespace field included.`（issue #4761 回帖），
//     故 OAuth 非 compact 请求必须保留。
//   - compact 端点的 schema 不含该字段，携带即 400 `Unknown parameter:
//     input[N].namespace`（issue #4761 正文），故 compact 一律清理。
//   - API Key 出口默认按标准 Responses API 处理并清理该字段；但当请求本身声明
//     namespace 工具时（含 Lite 的 additional_tools 输入项），必须保留调用项上的
//     namespace，否则声明与历史调用会失配并触发 Missing namespace。
//   - 摊平模式下调用项已被改写成平名，残留 namespace 指向的声明已不存在，一律清理。
func shouldKeepOpenAIResponsesToolCallNamespaces(
	account *Account,
	transport OpenAIUpstreamTransport,
	passthroughEnabled bool,
	compactPath bool,
	body []byte,
) bool {
	if account == nil {
		return false
	}
	if compactPath {
		return false
	}
	if account.IsOpenAIApiKey() {
		return hasOpenAIResponsesNamespaceToolDeclaration(body)
	}
	if !account.IsOpenAIOAuthLike() {
		return false
	}
	return !shouldFlattenOpenAIResponsesNamespaces(account, transport, passthroughEnabled, compactPath)
}

func hasOpenAIResponsesNamespaceToolDeclaration(body []byte) bool {
	hasNamespaceTool := func(tools gjson.Result) bool {
		if !tools.IsArray() {
			return false
		}
		found := false
		tools.ForEach(func(_, tool gjson.Result) bool {
			if strings.EqualFold(strings.TrimSpace(tool.Get("type").String()), "namespace") {
				found = true
				return false
			}
			return true
		})
		return found
	}
	// 零拷贝视图读取 tools 与 input，避免为只读检查复制请求体。
	root := parseRawJSONView(body)
	if hasNamespaceTool(root.Get("tools")) {
		return true
	}
	// Lite 把工具声明放入独立历史项；只检查该载体，不能误认正文内的同名字段。
	input := root.Get("input")
	if !input.IsArray() {
		return false
	}
	found := false
	input.ForEach(func(_, item gjson.Result) bool {
		if strings.EqualFold(strings.TrimSpace(item.Get("type").String()), "additional_tools") && hasNamespaceTool(item.Get("tools")) {
			found = true
			return false
		}
		return true
	})
	return found
}

// openAIResponsesToolCallItemTypes 是携带 namespace 的调用项类型集合。与
// removeOpenAIResponsesRejectedNamespaceAtIndex 的反应式白名单保持一致；codex-rs
// protocol/src/models.rs 中只有 FunctionCall 与 CustomToolCall 序列化 namespace，
// 其余类型带该字段一定是非 Codex 客户端或历史残留，清掉才安全。
var openAIResponsesToolCallItemTypes = map[string]bool{
	"function_call":    true,
	"tool_call":        true,
	"custom_tool_call": true,
	"mcp_tool_call":    true,
}

// shouldKeepOpenAIResponsesExternalMessageNamespaces 判定清理 input 残留 namespace 时
// 是否保留 Codex ExternalMessage（无 call_id、带 name 与 namespace 的 function_call_output）
// 上的 namespace。
//
// Codex 0.167+ 使用此类 standalone function_call_output 传递外部上下文（如 agent.*、
// codex_app.automation_update 等）。非 compact 且未开启摊平的 OAuth / API Key 转发
// 若把该字段剥离，兼容 Codex 协议的上游会将其误判为 "named result without namespace"
// 并直接 400；而标准 Responses API 本身同样会拒绝无 call_id 的 function_call_output，
// 因此在非 compact、非摊平路径上保留该字段不会增加回归风险。
func shouldKeepOpenAIResponsesExternalMessageNamespaces(
	account *Account,
	transport OpenAIUpstreamTransport,
	passthroughEnabled bool,
	compactPath bool,
) bool {
	if account == nil || compactPath {
		return false
	}
	if account.IsOpenAIApiKey() {
		return true
	}
	if !account.IsOpenAIOAuthLike() {
		return false
	}
	return !shouldFlattenOpenAIResponsesNamespaces(account, transport, passthroughEnabled, compactPath)
}

func isOpenAIResponsesToolCallItemType(itemType string) bool {
	return openAIResponsesToolCallItemTypes[strings.ToLower(strings.TrimSpace(itemType))]
}

// isCodexExternalMessageOutputItem 识别 Codex ExternalMessage 形态的 standalone
// function_call_output（缺失或空白 call_id，且同时带有非空字符串 name 与 namespace）。
// 单次遍历 item 同时校验重复键：任意关键字段（type/call_id/name/namespace）重复或类型非字符串
// 一律返回 false，避免 gjson 首键语义与上游尾键语义不一致导致走私。
func isCodexExternalMessageOutputItem(item gjson.Result) bool {
	if !item.IsObject() {
		return false
	}
	var (
		typeCount, callIDCount, nameCount, nsCount int
		validType, validName, validNS              bool
		invalidCallID                              bool
	)
	item.ForEach(func(key, val gjson.Result) bool {
		switch key.String() {
		case "type":
			typeCount++
			if typeCount > 1 || val.Type != gjson.String {
				return false
			}
			validType = strings.EqualFold(strings.TrimSpace(val.String()), "function_call_output")
		case "call_id":
			callIDCount++
			if callIDCount > 1 || val.Type != gjson.String || strings.TrimSpace(val.String()) != "" {
				invalidCallID = true
				return false
			}
		case "name":
			nameCount++
			if nameCount > 1 || val.Type != gjson.String {
				return false
			}
			validName = strings.TrimSpace(val.String()) != ""
		case "namespace":
			nsCount++
			if nsCount > 1 || val.Type != gjson.String {
				return false
			}
			validNS = strings.TrimSpace(val.String()) != ""
		}
		return true
	})
	return typeCount == 1 && validType &&
		callIDCount <= 1 && !invalidCallID &&
		nameCount == 1 && validName &&
		nsCount == 1 && validNS
}

func flattenOpenAIResponsesNamespaces(c *gin.Context, body []byte) ([]byte, error) {
	if !bytes.Contains(body, openAIResponsesNamespaceFieldBytes) {
		return body, nil
	}
	var requestBody map[string]any
	if err := json.Unmarshal(body, &requestBody); err != nil {
		return body, fmt.Errorf("decode OpenAI namespace body: %w", err)
	}
	names, changed, err := apicompat.FlattenResponsesNamespacesExcept(requestBody, map[string]bool{"image_gen": true})
	if err != nil {
		return body, err
	}
	if !changed {
		return body, nil
	}
	rebuilt, err := marshalOpenAIUpstreamJSON(requestBody)
	if err != nil {
		return body, fmt.Errorf("encode OpenAI namespace body: %w", err)
	}
	setOpenAIResponsesNamespaceNames(c, names)
	return rebuilt, nil
}

type openAIResponsesInputNamespaceStripOptions struct {
	keepToolCallNamespaces        bool
	keepExternalMessageNamespaces bool
}

// stripOpenAIResponsesInputNamespaces 仅移除 input 数组直接子项的 namespace，
// 保留工具声明和嵌套内容中的同名字段。keepToolCallNamespaces 为 true 时，调用项
// 保留 namespace。一次性重建 input 数组可让长历史记录保持线性处理。
func stripOpenAIResponsesInputNamespaces(body []byte, keepToolCallNamespaces bool) ([]byte, error) {
	return stripOpenAIResponsesInputNamespacesWithOptions(body, openAIResponsesInputNamespaceStripOptions{
		keepToolCallNamespaces: keepToolCallNamespaces,
	})
}

func stripOpenAIResponsesInputNamespacesWithOptions(body []byte, opts openAIResponsesInputNamespaceStripOptions) ([]byte, error) {
	if !bytes.Contains(body, openAIResponsesNamespaceFieldBytes) {
		return body, nil
	}
	input := parseRawJSONView(body).Get("input")
	if !input.IsArray() {
		return body, nil
	}
	// inputStart/inputEnd 是 input 数组在 body 里的字节区间。
	inputStart := input.Index
	inputEnd := inputStart + len(input.Raw)

	// 输出缓冲只在首次真正改写时分配，容量按整个 body 预留，prefix + 改写后的数组 +
	// suffix 一次写完，不再额外走一遍 sjson.SetRawBytes（那会再拷一份完整 body）。
	var out []byte
	// 下标相对于 input 原始片段。
	copyFrom := 0
	var stripErr error
	input.ForEach(func(_, item gjson.Result) bool {
		if !item.IsObject() || !item.Get("namespace").Exists() ||
			(opts.keepToolCallNamespaces && isOpenAIResponsesToolCallItemType(item.Get("type").String())) ||
			(opts.keepExternalMessageNamespaces && isCodexExternalMessageOutputItem(item)) {
			return true
		}
		itemBody, err := sjson.Delete(item.Raw, "namespace")
		if err != nil {
			stripErr = err
			return false
		}
		if out == nil {
			out = make([]byte, 0, len(body))
			out = append(out, body[:inputStart]...)
		}
		itemStart := item.Index - input.Index
		out = append(out, input.Raw[copyFrom:itemStart]...)
		out = append(out, itemBody...)
		copyFrom = itemStart + len(item.Raw)
		return true
	})
	if stripErr != nil {
		return body, fmt.Errorf("delete OpenAI input namespace: %w", stripErr)
	}
	if out == nil {
		return body, nil
	}
	out = append(out, input.Raw[copyFrom:]...)
	out = append(out, body[inputEnd:]...)
	return out, nil
}

func setOpenAIResponsesNamespaceNames(c *gin.Context, names map[string]apicompat.ResponsesNamespaceName) {
	if c != nil && len(names) > 0 {
		c.Set(openAIResponsesNamespaceNamesContextKey, names)
	}
}

// clearOpenAIResponsesNamespaceNames 清除上一次 failover 尝试登记的摊平名映射，
// 避免后续保留 namespace 的账号误用旧映射还原响应。
func clearOpenAIResponsesNamespaceNames(c *gin.Context) {
	if c == nil {
		return
	}
	if _, exists := c.Get(openAIResponsesNamespaceNamesContextKey); exists {
		c.Set(openAIResponsesNamespaceNamesContextKey, map[string]apicompat.ResponsesNamespaceName(nil))
	}
}

func openAIResponsesNamespaceNames(c *gin.Context) map[string]apicompat.ResponsesNamespaceName {
	if c == nil {
		return nil
	}
	value, ok := c.Get(openAIResponsesNamespaceNamesContextKey)
	if !ok {
		return nil
	}
	names, _ := value.(map[string]apicompat.ResponsesNamespaceName)
	return names
}

func restoreOpenAIResponsesNamespacePayload(c *gin.Context, payload []byte) ([]byte, error) {
	names := openAIResponsesNamespaceNames(c)
	if len(names) == 0 || !json.Valid(payload) {
		return payload, nil
	}
	restored, changed, err := apicompat.RestoreResponsesNamespaceCalls(payload, names)
	if err != nil {
		return payload, err
	}
	if changed {
		return restored, nil
	}
	return payload, nil
}
