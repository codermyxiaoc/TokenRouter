// Package apicompat provides type definitions and conversion utilities for
// translating between Anthropic Messages and OpenAI Responses API formats.
// It enables multi-protocol support so that clients using different API
// formats can be served through a unified gateway.
package apicompat

import (
	"bytes"
	"encoding/json"
)

// ---------------------------------------------------------------------------
// Anthropic Messages API types
// ---------------------------------------------------------------------------

// AnthropicRequest is the request body for POST /v1/messages.
type AnthropicRequest struct {
	Model     string             `json:"model"`
	MaxTokens int                `json:"max_tokens"`
	System    json.RawMessage    `json:"system,omitempty"` // string or []AnthropicContentBlock
	Messages  []AnthropicMessage `json:"messages"`
	Tools     []AnthropicTool    `json:"tools,omitempty"`
	Stream    bool               `json:"stream,omitempty"`
	// Speed 为 Claude Fast 模式字段，目前支持 "fast"。
	Speed       string             `json:"speed,omitempty"`
	Temperature *float64           `json:"temperature,omitempty"`
	TopP        *float64           `json:"top_p,omitempty"`
	StopSeqs    []string           `json:"stop_sequences,omitempty"`
	Thinking    *AnthropicThinking `json:"thinking,omitempty"`
	ToolChoice  json.RawMessage    `json:"tool_choice,omitempty"`
	// Metadata 会被原样透传给上游。OAuth/Claude-Code 路径依赖 metadata.user_id
	// 参与上游的"是否为官方 Claude Code 请求"判定；如果经由本结构体重新序列化
	// 时丢弃该字段，网关侧后续的 metadata 重写(ensureClaudeOAuthMetadataUserID/
	// RewriteUserIDWithMasking) 在 body 里拿不到起点，就无法重建一个合法的
	// user_id，进而导致请求被归类为第三方 app。
	Metadata     json.RawMessage        `json:"metadata,omitempty"`
	OutputConfig *AnthropicOutputConfig `json:"output_config,omitempty"`
	CacheControl *AnthropicCacheControl `json:"cache_control,omitempty"`
}

// AnthropicOutputConfig controls output generation parameters.
type AnthropicOutputConfig struct {
	Effort string `json:"effort,omitempty"` // "low" | "medium" | "high" | "max"
}

// AnthropicThinking configures extended thinking in the Anthropic API.
type AnthropicThinking struct {
	Type         string `json:"type"`                    // "enabled" | "adaptive" | "disabled"
	BudgetTokens int    `json:"budget_tokens,omitempty"` // max thinking tokens
}

// AnthropicMessage is a single message in the Anthropic conversation.
type AnthropicMessage struct {
	Role    string          `json:"role"` // "user" | "assistant"
	Content json.RawMessage `json:"content"`
}

// AnthropicContentBlock is one block inside a message's content array.
type AnthropicContentBlock struct {
	Type string `json:"type"`

	CacheControl *AnthropicCacheControl `json:"cache_control,omitempty"`

	// type=text
	Text string `json:"text,omitempty"`

	// type=thinking
	Thinking string `json:"thinking,omitempty"`
	// Signature 携带提供方的加密推理（例如 xAI encrypted_content），使 Claude 多轮
	// 客户端可以在后续轮次中原样回传。
	Signature string `json:"signature,omitempty"`
	// Data 保留 Claude 隐去思考块，供 Responses 多轮历史完整回传。
	Data string `json:"data,omitempty"`

	// type=image
	Source *AnthropicImageSource `json:"source,omitempty"`

	// type=tool_use
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`

	// type=tool_result
	// 工具搜索结果通过 tool_reference 引用延迟声明的工具。
	ToolName  string          `json:"tool_name,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"` // string or []AnthropicContentBlock
	IsError   bool            `json:"is_error,omitempty"`
}

// MarshalJSON 保留 text/thinking 块里的空字符串字段，避免流式 content_block_start 丢失协议要求的键。
func (b AnthropicContentBlock) MarshalJSON() ([]byte, error) {
	type anthropicContentBlock AnthropicContentBlock

	switch b.Type {
	case "text":
		return json.Marshal(struct {
			Text string `json:"text"`
			anthropicContentBlock
		}{
			Text:                  b.Text,
			anthropicContentBlock: anthropicContentBlock(b),
		})
	case "thinking":
		// 严格客户端要求思考块始终包含 signature，开始帧也必须保留空字符串。
		return json.Marshal(struct {
			Thinking  string `json:"thinking"`
			Signature string `json:"signature"`
			anthropicContentBlock
		}{
			Thinking:              b.Thinking,
			Signature:             b.Signature,
			anthropicContentBlock: anthropicContentBlock(b),
		})
	default:
		return json.Marshal(anthropicContentBlock(b))
	}
}

// AnthropicImageSource describes the source data for an image content block.
type AnthropicImageSource struct {
	Type      string `json:"type"` // "base64" or "url"
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

// AnthropicTool describes a tool available to the model.
type AnthropicTool struct {
	Type         string                 `json:"type,omitempty"` // e.g. "web_search_20250305" for server tools
	Name         string                 `json:"name"`
	Description  string                 `json:"description,omitempty"`
	InputSchema  json.RawMessage        `json:"input_schema,omitempty"` // JSON Schema object
	CacheControl *AnthropicCacheControl `json:"cache_control,omitempty"`
	// Claude 通过工具搜索公开标记为延迟加载的声明。
	DeferLoading bool `json:"defer_loading,omitempty"`
}

// AnthropicCacheControl 对应 Anthropic API 的 cache_control 字段。
// ttl 默认由调用方决定；本项目策略见 claude.DefaultCacheControlTTL。
type AnthropicCacheControl struct {
	Type string `json:"type"`          // "ephemeral"
	TTL  string `json:"ttl,omitempty"` // "5m" / "1h" / 省略=默认 5m（由 Anthropic 判定）
}

// AnthropicResponse 表示 POST /v1/messages 的非流式响应。
//
// StopReason 使用指针，以便流式 message_start 按 Anthropic 官方格式输出 JSON null。
// 普通字符串的零值会序列化为空字符串，严格客户端会将其视为无效的流中状态。
type AnthropicResponse struct {
	ID           string                  `json:"id"`
	Type         string                  `json:"type"` // "message"
	Role         string                  `json:"role"` // "assistant"
	Content      []AnthropicContentBlock `json:"content"`
	Model        string                  `json:"model"`
	StopReason   *string                 `json:"stop_reason"`
	StopSequence *string                 `json:"stop_sequence,omitempty"`
	Usage        AnthropicUsage          `json:"usage"`
}

// AnthropicStopReasonPtr 为最终停止原因返回非空字符串指针。
func AnthropicStopReasonPtr(s string) *string {
	return &s
}

// AnthropicStopReasonString 返回停止原因；未设置或为 null 时返回空字符串。
func AnthropicStopReasonString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// AnthropicPromptTokensDetails 保存兼容 Anthropic 的 provider 偶尔附带的
// OpenAI 风格 prompt token 明细。
type AnthropicPromptTokensDetails struct {
	CachedTokens        int  `json:"cached_tokens,omitempty"`
	CachedTokensPresent bool `json:"-"`
}

func (details *AnthropicPromptTokensDetails) UnmarshalJSON(data []byte) error {
	var decoded struct {
		CachedTokens *int `json:"cached_tokens"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*details = AnthropicPromptTokensDetails{}
	if decoded.CachedTokens != nil {
		details.CachedTokens = *decoded.CachedTokens
		details.CachedTokensPresent = true
	}
	return nil
}

func (details AnthropicPromptTokensDetails) MarshalJSON() ([]byte, error) {
	var cachedTokens *int
	if details.CachedTokensPresent || details.CachedTokens != 0 {
		cachedTokens = &details.CachedTokens
	}
	return json.Marshal(struct {
		CachedTokens *int `json:"cached_tokens,omitempty"`
	}{CachedTokens: cachedTokens})
}

// AnthropicCacheCreation holds Anthropic's cache creation TTL breakdown.
// Pointers preserve the distinction between an omitted field and an explicit
// zero in streaming usage events.
type AnthropicCacheCreation struct {
	Ephemeral5mInputTokens *int `json:"ephemeral_5m_input_tokens,omitempty"`
	Ephemeral1hInputTokens *int `json:"ephemeral_1h_input_tokens,omitempty"`
}

// 记录 Anthropic 输出用量中的分类明细。
type AnthropicOutputTokensDetails struct {
	ThinkingTokens int `json:"thinking_tokens"`
}

// AnthropicUsage holds token counts in Anthropic format.
type AnthropicUsage struct {
	InputTokens              int                     `json:"input_tokens"`
	OutputTokens             int                     `json:"output_tokens"`
	CacheCreationInputTokens int                     `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int                     `json:"cache_read_input_tokens"`
	CacheCreation            *AnthropicCacheCreation `json:"cache_creation,omitempty"`
	// 思考用量已包含在输出总量内。
	OutputTokensDetails *AnthropicOutputTokensDetails `json:"output_tokens_details,omitempty"`
	// Speed 为 Claude 实际处理速度：fast 或 standard。
	Speed string `json:"speed,omitempty"`
	// 兼容 Anthropic 的 provider 可能附带 OpenAI 风格的总量/缓存字段，保留后由
	// 调用方归一化为互斥的计费桶。
	PromptTokens          int                           `json:"prompt_tokens,omitempty"`
	CachedTokens          int                           `json:"cached_tokens,omitempty"`
	PromptTokensDetails   *AnthropicPromptTokensDetails `json:"prompt_tokens_details,omitempty"`
	PromptCacheHitTokens  *int                          `json:"prompt_cache_hit_tokens,omitempty"`
	PromptCacheMissTokens *int                          `json:"prompt_cache_miss_tokens,omitempty"`

	// Presence distinguishes explicit zero from missing/null; TTL details remain raw.
	CacheCreationInputTokensPresent bool `json:"-"`
	CacheReadInputTokensPresent     bool `json:"-"`
	CachedTokensPresent             bool `json:"-"`
}

func (usage *AnthropicUsage) UnmarshalJSON(data []byte) error {
	type usageAlias AnthropicUsage
	var decoded struct {
		usageAlias
		CacheCreationInputTokens *int `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     *int `json:"cache_read_input_tokens"`
		CachedTokens             *int `json:"cached_tokens"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*usage = AnthropicUsage(decoded.usageAlias)
	if decoded.CacheCreationInputTokens != nil {
		usage.CacheCreationInputTokens = *decoded.CacheCreationInputTokens
		usage.CacheCreationInputTokensPresent = true
	}
	if decoded.CacheReadInputTokens != nil {
		usage.CacheReadInputTokens = *decoded.CacheReadInputTokens
		usage.CacheReadInputTokensPresent = true
	}
	if decoded.CachedTokens != nil {
		usage.CachedTokens = *decoded.CachedTokens
		usage.CachedTokensPresent = true
	}
	return nil
}

func (usage AnthropicUsage) HasCacheCreationInputTokens() bool {
	return usage.CacheCreationInputTokensPresent || usage.CacheCreationInputTokens != 0
}

// MarshalJSON preserves aggregate presence and raw TTL details without deriving totals.
func (usage AnthropicUsage) MarshalJSON() ([]byte, error) {
	type usageAlias AnthropicUsage
	var aggregate *int
	if usage.HasCacheCreationInputTokens() {
		aggregate = &usage.CacheCreationInputTokens
	}
	var cacheReadTokens, cachedTokens *int
	if usage.CacheReadInputTokensPresent || usage.CacheReadInputTokens != 0 {
		cacheReadTokens = &usage.CacheReadInputTokens
	}
	if usage.CachedTokensPresent || usage.CachedTokens != 0 {
		cachedTokens = &usage.CachedTokens
	}
	return json.Marshal(struct {
		usageAlias
		CacheCreationInputTokens *int `json:"cache_creation_input_tokens,omitempty"`
		CacheReadInputTokens     *int `json:"cache_read_input_tokens,omitempty"`
		CachedTokens             *int `json:"cached_tokens,omitempty"`
	}{usageAlias: usageAlias(usage), CacheCreationInputTokens: aggregate, CacheReadInputTokens: cacheReadTokens, CachedTokens: cachedTokens})
}

// ---------------------------------------------------------------------------
// Anthropic SSE event types
// ---------------------------------------------------------------------------

// AnthropicStreamEvent is a single SSE event in the Anthropic streaming protocol.
type AnthropicStreamEvent struct {
	Type string `json:"type"`

	// message_start
	Message *AnthropicResponse `json:"message,omitempty"`

	// content_block_start
	Index        *int                   `json:"index,omitempty"`
	ContentBlock *AnthropicContentBlock `json:"content_block,omitempty"`

	// content_block_delta
	Delta *AnthropicDelta `json:"delta,omitempty"`

	// message_delta
	Usage *AnthropicUsage `json:"usage,omitempty"`
}

// AnthropicDelta carries incremental content in streaming events.
type AnthropicDelta struct {
	Type string `json:"type,omitempty"` // "text_delta" | "input_json_delta" | "thinking_delta" | "signature_delta"

	// text_delta
	Text string `json:"text,omitempty"`

	// input_json_delta
	PartialJSON string `json:"partial_json,omitempty"`

	// thinking_delta
	Thinking string `json:"thinking,omitempty"`

	// signature_delta
	Signature string `json:"signature,omitempty"`

	// message_delta fields
	StopReason   string  `json:"stop_reason,omitempty"`
	StopSequence *string `json:"stop_sequence,omitempty"`
}

// ---------------------------------------------------------------------------
// OpenAI Responses API types
// ---------------------------------------------------------------------------

// ResponsesRequest is the request body for POST /v1/responses.
type ResponsesRequest struct {
	chatInputAudio     map[int]map[int]string
	Model              string              `json:"model"`
	Instructions       string              `json:"instructions,omitempty"`
	Input              json.RawMessage     `json:"input"` // string or []ResponsesInputItem
	MaxOutputTokens    *int                `json:"max_output_tokens,omitempty"`
	Temperature        *float64            `json:"temperature,omitempty"`
	TopP               *float64            `json:"top_p,omitempty"`
	Stream             bool                `json:"stream,omitempty"`
	Tools              []ResponsesTool     `json:"tools,omitempty"`
	Include            []string            `json:"include,omitempty"`
	Store              *bool               `json:"store,omitempty"`
	ParallelToolCalls  *bool               `json:"parallel_tool_calls,omitempty"`
	Reasoning          *ResponsesReasoning `json:"reasoning,omitempty"`
	Text               *ResponsesText      `json:"text,omitempty"`
	ToolChoice         json.RawMessage     `json:"tool_choice,omitempty"`
	ServiceTier        string              `json:"service_tier,omitempty"`
	PromptCacheKey     string              `json:"prompt_cache_key,omitempty"`
	PreviousResponseID string              `json:"previous_response_id,omitempty"`
	// Stop 在 Chat Completions 里是原生字段，Responses 协议本身没有。这里保留原样
	// （string 或 []string），仅在降级到 Chat Completions 时透传，避免客户端设的
	// 停止序列在转换层被静默丢弃。
	Stop json.RawMessage `json:"stop,omitempty"`
}

// ResponsesReasoning configures reasoning effort in the Responses API.
type ResponsesReasoning struct {
	Effort  string `json:"effort"`            // "low" | "medium" | "high" | "xhigh" | "max"
	Summary string `json:"summary,omitempty"` // "auto" | "concise" | "detailed"
}

// ResponsesText configures text output options in the Responses API.
type ResponsesText struct {
	Format    json.RawMessage `json:"format,omitempty"`    // Responses API 的结构化输出格式。
	Verbosity string          `json:"verbosity,omitempty"` // "low" | "medium" | "high"
}

// ResponsesInputItem is one item in the Responses API input array.
// The Type field determines which other fields are populated.
type ResponsesInputItem struct {
	// Common
	Type string `json:"type,omitempty"` // "" for role-based messages

	// Role-based messages (developer/system/user/assistant)
	Role    string          `json:"role,omitempty"`
	Content json.RawMessage `json:"content,omitempty"` // string or []ResponsesContentPart

	// type=reasoning，用于多轮回放加密推理。
	EncryptedContent string `json:"encrypted_content,omitempty"`

	// type=function_call
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	ID        string `json:"id,omitempty"`

	// type=function_call_output
	Output    string `json:"output,omitempty"`
	outputRaw json.RawMessage
}

// UnmarshalJSON 保留数组或对象形式的工具输出，供协议转换时还原多模态内容。
func (i *ResponsesInputItem) UnmarshalJSON(data []byte) error {
	type alias ResponsesInputItem
	var wire struct {
		*alias
		Arguments json.RawMessage `json:"arguments"`
		Output    json.RawMessage `json:"output"`
	}

	*i = ResponsesInputItem{}
	wire.alias = (*alias)(i)
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}

	if args := bytes.TrimSpace(wire.Arguments); len(args) > 0 && !bytes.Equal(args, []byte("null")) {
		if err := json.Unmarshal(args, &i.Arguments); err != nil {
			i.Arguments = string(args)
		}
	}

	output := bytes.TrimSpace(wire.Output)
	if len(output) == 0 || bytes.Equal(output, []byte("null")) {
		return nil
	}
	if err := json.Unmarshal(output, &i.Output); err == nil {
		return nil
	}

	i.outputRaw = append(i.outputRaw[:0], output...)
	i.Output = string(output)
	return nil
}

// ResponsesAnnotation 记录文本中引用的网页以及对应的字符区间。
type ResponsesAnnotation struct {
	Type       string `json:"type"`
	URL        string `json:"url,omitempty"`
	Title      string `json:"title,omitempty"`
	StartIndex int    `json:"start_index"`
	EndIndex   int    `json:"end_index"`
}

// ResponsesContentPart is a typed content part in a Responses message.
type ResponsesContentPart struct {
	Annotations []ResponsesAnnotation `json:"annotations,omitempty"`
	Type        string                `json:"type"` // input_text、output_text、input_image 或 input_file
	Text        string                `json:"text,omitempty"`
	Refusal     string                `json:"refusal,omitempty"`   // 拒绝内容独立于普通正文。
	ImageURL    string                `json:"image_url,omitempty"` // data URI for input_image

	// input_file 字段。
	Filename string `json:"filename,omitempty"`
	FileData string `json:"file_data,omitempty"` // data URI 格式的文件内容
	FileID   string `json:"file_id,omitempty"`
}

// ResponsesTool describes a tool in the Responses API.
type ResponsesTool struct {
	Type        string          `json:"type"` // "function" | "custom" | "web_search" | "x_search" | "local_shell" etc.
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
	// client 表示由调用方执行工具搜索。
	Execution string `json:"execution,omitempty"`

	// type=namespace 的子工具列表（tools 与 children 二选一，语义相同）。
	Tools    []ResponsesTool `json:"tools,omitempty"`
	Children []ResponsesTool `json:"children,omitempty"`

	// type=x_search
	AllowedXHandles          []string `json:"allowed_x_handles,omitempty"`
	ExcludedXHandles         []string `json:"excluded_x_handles,omitempty"`
	FromDate                 string   `json:"from_date,omitempty"`
	ToDate                   string   `json:"to_date,omitempty"`
	EnableImageUnderstanding *bool    `json:"enable_image_understanding,omitempty"`
	EnableVideoUnderstanding *bool    `json:"enable_video_understanding,omitempty"`
}

// UnmarshalJSON 容忍字符串形式的工具声明：codex 会以 "name" 简写声明 custom 工具，
func (t *ResponsesTool) UnmarshalJSON(data []byte) error {
	var name string
	if err := json.Unmarshal(data, &name); err == nil {
		*t = ResponsesTool{Type: "custom", Name: name}
		return nil
	}
	type alias ResponsesTool
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*t = ResponsesTool(a)
	return nil
}

// ResponsesResponse is the non-streaming response from POST /v1/responses.
type ResponsesResponse struct {
	ID     string `json:"id"`
	Object string `json:"object"` // "response"
	// CreatedAt 是 Unix 创建时间戳。严格 Responses 客户端将其视为必填字段，
	// 缺失会以 missing field 'created_at' 终止反序列化，因此始终输出且不使用 omitempty。
	CreatedAt   int64             `json:"created_at"`
	Model       string            `json:"model"`
	Status      string            `json:"status"` // "completed" | "incomplete" | "failed"
	Output      []ResponsesOutput `json:"output"`
	Usage       *ResponsesUsage   `json:"usage,omitempty"`
	ServiceTier string            `json:"service_tier,omitempty"` // 原样回传上游 tier

	// incomplete_details is present when status="incomplete"
	IncompleteDetails *ResponsesIncompleteDetails `json:"incomplete_details,omitempty"`

	// Error is present when status="failed"
	Error *ResponsesError `json:"error,omitempty"`

	// 从流式事件重建的输出可还原自定义工具调用。
	RenderCustomToolCalls bool `json:"-"`

	// 重建 xAI 输出时区分服务端搜索与客户端工具。
	XAIServerSideSearch bool `json:"-"`
}

// ResponsesError describes an error in a failed response.
type ResponsesError struct {
	Code       string `json:"code"`
	Type       string `json:"type,omitempty"`
	Message    string `json:"message"`
	StatusCode int    `json:"status_code,omitempty"` // 保留聚合上游附带的语义状态码，供账号错误策略判断。
}

// ResponsesIncompleteDetails explains why a response is incomplete.
type ResponsesIncompleteDetails struct {
	Reason string `json:"reason"` // "max_output_tokens" | "content_filter"
}

// ResponsesOutput is one output item in a Responses API response.
type ResponsesOutput struct {
	Type string `json:"type"` // "message" | "reasoning" | "function_call" | "web_search_call"

	// type=message
	ID      string                 `json:"id,omitempty"`
	Role    string                 `json:"role,omitempty"`
	Content []ResponsesContentPart `json:"content,omitempty"`
	Status  string                 `json:"status,omitempty"`

	// type=reasoning
	EncryptedContent string             `json:"encrypted_content,omitempty"`
	Summary          []ResponsesSummary `json:"summary,omitempty"`

	// type=function_call
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	// 来源为 namespace 子工具时的归属命名空间（codex 按 namespace+name 路由该调用）。
	Namespace string `json:"namespace,omitempty"`
	// 保留上游加密标记（含显式 null/[]），省略后密封参数会被误认为明文。
	EncryptedFunctionArgs json.RawMessage `json:"encrypted_function_args,omitempty"`

	// type=custom_tool_call（custom/freeform 工具，input 为自由文本）
	Input string `json:"input,omitempty"`

	// type=web_search_call
	Action *WebSearchAction `json:"action,omitempty"`
}

// MarshalJSON 让 message 与 tool_search_call 项与其流式线上形态保持一致：
// message 的 content 永远是数组，output_text 补齐 annotations/logprobs，refusal 保留 refusal 字段；
// tool_search_call 的 execution 固定为 "client"，arguments 为 JSON 对象。其余类型走默认结构体序列化。
func (o ResponsesOutput) MarshalJSON() ([]byte, error) {
	if o.Type == "message" || o.Type == "tool_search_call" {
		return json.Marshal(responsesItemWire(&o))
	}
	type responsesOutputAlias ResponsesOutput
	return json.Marshal(responsesOutputAlias(o))
}

// UnmarshalJSON 同时接受普通 function call 的字符串参数和 tool_search_call 的
// 对象参数。桥接层内部统一存储字符串，因此对象参数会保留为原始 JSON 文本。
func (o *ResponsesOutput) UnmarshalJSON(data []byte) error {
	type responsesOutputAlias ResponsesOutput

	var kind struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &kind); err != nil {
		return err
	}
	if kind.Type != "tool_search_call" {
		var decoded responsesOutputAlias
		if err := json.Unmarshal(data, &decoded); err != nil {
			return err
		}
		*o = ResponsesOutput(decoded)
		return nil
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	arguments, hasArguments := fields["arguments"]
	delete(fields, "arguments")
	normalized, err := json.Marshal(fields)
	if err != nil {
		return err
	}

	var decoded responsesOutputAlias
	if err := json.Unmarshal(normalized, &decoded); err != nil {
		return err
	}
	*o = ResponsesOutput(decoded)
	if !hasArguments || string(arguments) == "null" {
		return nil
	}

	var argumentString string
	if err := json.Unmarshal(arguments, &argumentString); err == nil {
		o.Arguments = argumentString
	} else {
		o.Arguments = string(arguments)
	}
	return nil
}

// WebSearchAction describes the search action in a web_search_call output item.
type WebSearchAction struct {
	Type    string   `json:"type,omitempty"`    // "search"
	Query   string   `json:"query,omitempty"`   // primary search query
	Queries []string `json:"queries,omitempty"` // all search queries executed
	// 保留来源原始 JSON，兼容字段形态变化。
	URL     json.RawMessage `json:"url,omitempty"` // 打开或查找页面时使用的目标地址
	Sources json.RawMessage `json:"sources,omitempty"`
}

// ResponsesSummary is a summary text block inside a reasoning output.
type ResponsesSummary struct {
	Type string `json:"type"` // "summary_text"
	Text string `json:"text"`
}

// ResponsesUsage holds token counts in Responses API format.
type ResponsesUsage struct {
	// 保留 xAI 的服务端工具计量，兼容格式转换后仍可按成功次数结算。
	ServerSideToolUsageDetails json.RawMessage `json:"server_side_tool_usage_details,omitempty"`
	InputTokens                int             `json:"input_tokens"`
	OutputTokens               int             `json:"output_tokens"`
	TotalTokens                int             `json:"total_tokens"`
	CacheCreationInputTokens   int             `json:"cache_creation_input_tokens,omitempty"`

	// Optional detailed breakdown
	InputTokensDetails  *ResponsesInputTokensDetails  `json:"input_tokens_details,omitempty"`
	OutputTokensDetails *ResponsesOutputTokensDetails `json:"output_tokens_details,omitempty"`
}

// UnmarshalJSON 兼容 OpenAI Responses 与 Chat Completions 两种 usage 字段命名。
func (u *ResponsesUsage) UnmarshalJSON(data []byte) error {
	type responsesUsageAlias ResponsesUsage
	type cacheTokenPresence struct {
		CacheCreationTokens *int `json:"cache_creation_tokens"`
		CacheWriteTokens    *int `json:"cache_write_tokens"`
	}
	var aux struct {
		responsesUsageAlias
		PromptTokens            int                           `json:"prompt_tokens"`
		CompletionTokens        int                           `json:"completion_tokens"`
		CacheCreationTokens     int                           `json:"cache_creation_tokens"`
		CacheWriteInputTokens   int                           `json:"cache_write_input_tokens"`
		CacheWriteTokens        int                           `json:"cache_write_tokens"`
		PromptTokensDetails     *ResponsesInputTokensDetails  `json:"prompt_tokens_details,omitempty"`
		CompletionTokensDetails *ResponsesOutputTokensDetails `json:"completion_tokens_details,omitempty"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	var nestedPresence struct {
		InputTokensDetails  *cacheTokenPresence `json:"input_tokens_details"`
		PromptTokensDetails *cacheTokenPresence `json:"prompt_tokens_details"`
	}
	if err := json.Unmarshal(data, &nestedPresence); err != nil {
		return err
	}
	*u = ResponsesUsage(aux.responsesUsageAlias)
	if u.InputTokens == 0 && aux.PromptTokens != 0 {
		u.InputTokens = aux.PromptTokens
	}
	if u.OutputTokens == 0 && aux.CompletionTokens != 0 {
		u.OutputTokens = aux.CompletionTokens
	}
	if u.CacheCreationInputTokens == 0 {
		switch {
		case aux.CacheWriteInputTokens > 0:
			u.CacheCreationInputTokens = aux.CacheWriteInputTokens
		case aux.CacheCreationTokens > 0:
			u.CacheCreationInputTokens = aux.CacheCreationTokens
		case aux.CacheWriteTokens > 0:
			u.CacheCreationInputTokens = aux.CacheWriteTokens
		}
	}
	if u.InputTokensDetails == nil && aux.PromptTokensDetails != nil {
		u.InputTokensDetails = aux.PromptTokensDetails
	}
	if u.OutputTokensDetails == nil && aux.CompletionTokensDetails != nil {
		u.OutputTokensDetails = aux.CompletionTokensDetails
	}
	var canonicalCacheCreationTokens *int
	switch {
	case nestedPresence.InputTokensDetails != nil && nestedPresence.InputTokensDetails.CacheWriteTokens != nil:
		canonicalCacheCreationTokens = nestedPresence.InputTokensDetails.CacheWriteTokens
	case nestedPresence.PromptTokensDetails != nil && nestedPresence.PromptTokensDetails.CacheWriteTokens != nil:
		canonicalCacheCreationTokens = nestedPresence.PromptTokensDetails.CacheWriteTokens
	case nestedPresence.InputTokensDetails != nil && nestedPresence.InputTokensDetails.CacheCreationTokens != nil:
		canonicalCacheCreationTokens = nestedPresence.InputTokensDetails.CacheCreationTokens
	case nestedPresence.PromptTokensDetails != nil && nestedPresence.PromptTokensDetails.CacheCreationTokens != nil:
		canonicalCacheCreationTokens = nestedPresence.PromptTokensDetails.CacheCreationTokens
	}
	if canonicalCacheCreationTokens != nil {
		u.CacheCreationInputTokens = max(*canonicalCacheCreationTokens, 0)
	}
	if u.TotalTokens == 0 && (u.InputTokens != 0 || u.OutputTokens != 0) {
		u.TotalTokens = u.InputTokens + u.OutputTokens
	}
	return nil
}

// ResponsesInputTokensDetails breaks down input token usage.
type ResponsesInputTokensDetails struct {
	CachedTokens        int `json:"cached_tokens,omitempty"`
	AudioTokens         int `json:"audio_tokens,omitempty"`
	CacheCreationTokens int `json:"cache_creation_tokens,omitempty"`
	CacheWriteTokens    int `json:"cache_write_tokens,omitempty"`
}

// ResponsesOutputTokensDetails breaks down output token usage.
type ResponsesOutputTokensDetails struct {
	ReasoningTokens          int `json:"reasoning_tokens,omitempty"`
	AudioTokens              int `json:"audio_tokens,omitempty"`
	AcceptedPredictionTokens int `json:"accepted_prediction_tokens,omitempty"`
	RejectedPredictionTokens int `json:"rejected_prediction_tokens,omitempty"`
}

// ---------------------------------------------------------------------------
// Responses SSE event types
// ---------------------------------------------------------------------------

// ResponsesStreamEvent is a single SSE event in the Responses streaming protocol.
// The Type field corresponds to the "type" in the JSON payload.
type ResponsesStreamEvent struct {
	Type string `json:"type"`

	// response.created / response.completed / response.done / response.failed / response.incomplete
	Response *ResponsesResponse `json:"response,omitempty"`
	// 部分 OpenAI 兼容上游会把 usage 放在终止事件顶层，而不是 response.usage。
	Usage *ResponsesUsage `json:"usage,omitempty"`

	// response.output_item.added / response.output_item.done
	Item *ResponsesOutput `json:"item,omitempty"`

	// response.output_text.delta / response.output_text.done
	OutputIndex  int    `json:"output_index,omitempty"`
	ContentIndex int    `json:"content_index,omitempty"`
	Delta        string `json:"delta,omitempty"`
	Text         string `json:"text,omitempty"`
	Refusal      string `json:"refusal,omitempty"`
	ItemID       string `json:"item_id,omitempty"`

	// response.function_call_arguments.delta / done
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`

	// response.custom_tool_call_input.done
	Input string `json:"input,omitempty"`

	// response.reasoning_summary_text.delta / done
	// 复用上面的 Text/Delta 字段，SummaryIndex 标识 summary part。
	SummaryIndex int `json:"summary_index,omitempty"`

	// response.content_part.added / done 以及
	// response.reasoning_summary_part.added / done。
	Part *ResponsesContentPart `json:"part,omitempty"`

	// 流式新增网页引用事件。
	AnnotationIndex int                  `json:"annotation_index,omitempty"`
	Annotation      *ResponsesAnnotation `json:"annotation,omitempty"`

	// error event fields
	Code  string `json:"code,omitempty"`
	Param string `json:"param,omitempty"`

	// SequenceNumber 始终写出，严格客户端将它视为必填字段；0 是合法的首帧序号。
	SequenceNumber int `json:"sequence_number"`
}

// ---------------------------------------------------------------------------
// OpenAI Chat Completions API types
// ---------------------------------------------------------------------------

// ChatCompletionsRequest is the request body for POST /v1/chat/completions.
type ChatCompletionsRequest struct {
	ambiguousInputAudio bool
	Model               string             `json:"model"`
	Messages            []ChatMessage      `json:"messages"`
	Instructions        string             `json:"instructions,omitempty"` // OpenAI Responses API compat
	MaxTokens           *int               `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int               `json:"max_completion_tokens,omitempty"`
	Temperature         *float64           `json:"temperature,omitempty"`
	TopP                *float64           `json:"top_p,omitempty"`
	Stream              bool               `json:"stream,omitempty"`
	StreamOptions       *ChatStreamOptions `json:"stream_options,omitempty"`
	Tools               []ChatTool         `json:"tools,omitempty"`
	ParallelToolCalls   *bool              `json:"parallel_tool_calls,omitempty"`
	ToolChoice          json.RawMessage    `json:"tool_choice,omitempty"`
	ReasoningEffort     string             `json:"reasoning_effort,omitempty"` // "low" | "medium" | "high" | "xhigh" | "max"
	ServiceTier         string             `json:"service_tier,omitempty"`
	Stop                json.RawMessage    `json:"stop,omitempty"`            // string or []string
	ResponseFormat      json.RawMessage    `json:"response_format,omitempty"` // Chat Completions 的结构化输出格式。
	WebSearchOptions    json.RawMessage    `json:"web_search_options,omitempty"`

	// Legacy function calling (deprecated but still supported)
	Functions    []ChatFunction  `json:"functions,omitempty"`
	FunctionCall json.RawMessage `json:"function_call,omitempty"`
}

// ChatStreamOptions configures streaming behavior.
type ChatStreamOptions struct {
	IncludeUsage bool `json:"include_usage,omitempty"`
}

// ChatAnnotation 表示聊天消息中的一条行内引用。
type ChatAnnotation struct {
	Type        string           `json:"type"` // "url_citation"
	URLCitation *ChatURLCitation `json:"url_citation,omitempty"`
}

// ChatURLCitation 保存网址、标题和正文中的引用区间。
type ChatURLCitation struct {
	URL        string `json:"url"`
	Title      string `json:"title,omitempty"`
	StartIndex int    `json:"start_index"`
	EndIndex   int    `json:"end_index"`
}

// ChatMessage is a single message in the Chat Completions conversation.
type ChatMessage struct {
	Role             string           `json:"role"` // "system" | "user" | "assistant" | "tool" | "function"
	Content          json.RawMessage  `json:"content,omitempty"`
	Refusal          string           `json:"refusal,omitempty"`
	ReasoningContent string           `json:"reasoning_content,omitempty"`
	Reasoning        string           `json:"reasoning,omitempty"`
	ReasoningDetails json.RawMessage  `json:"reasoning_details,omitempty"`
	Name             string           `json:"name,omitempty"`
	ToolCalls        []ChatToolCall   `json:"tool_calls,omitempty"`
	ToolCallID       string           `json:"tool_call_id,omitempty"`
	Annotations      []ChatAnnotation `json:"annotations,omitempty"`

	// Legacy function calling
	FunctionCall *ChatFunctionCall `json:"function_call,omitempty"`
}

// ChatContentPart is a typed content part in a multi-modal message.
type ChatContentPart struct {
	Type       string          `json:"type"` // text、image_url 或 file
	Text       string          `json:"text,omitempty"`
	ImageURL   *ChatImageURL   `json:"image_url,omitempty"`
	File       *ChatFile       `json:"file,omitempty"`
	InputAudio json.RawMessage `json:"input_audio,omitempty"`
}

// ChatImageURL contains the URL for an image content part.
type ChatImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"` // "auto" | "low" | "high"
}

// ChatFile 保存 "file" 内容 part 的载荷（例如 PDF 输入）。
type ChatFile struct {
	Filename string `json:"filename,omitempty"`
	FileData string `json:"file_data,omitempty"` // data URI 格式的文件内容
	FileID   string `json:"file_id,omitempty"`
}

// ChatTool describes a tool available to the model.
type ChatTool struct {
	Type     string        `json:"type"` // function、web_search、code_execution 或 x_search
	Function *ChatFunction `json:"function,omitempty"`

	// type=x_search
	AllowedXHandles          []string `json:"allowed_x_handles,omitempty"`
	ExcludedXHandles         []string `json:"excluded_x_handles,omitempty"`
	FromDate                 string   `json:"from_date,omitempty"`
	ToDate                   string   `json:"to_date,omitempty"`
	EnableImageUnderstanding *bool    `json:"enable_image_understanding,omitempty"`
	EnableVideoUnderstanding *bool    `json:"enable_video_understanding,omitempty"`
}

// ChatFunction describes a function tool definition.
type ChatFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

// ChatToolCall represents a tool call made by the assistant.
// Index is only populated in streaming chunks (omitted in non-streaming responses).
type ChatToolCall struct {
	Index    *int             `json:"index,omitempty"`
	ID       string           `json:"id,omitempty"`
	Type     string           `json:"type,omitempty"` // "function"
	Function ChatFunctionCall `json:"function"`
}

// ChatFunctionCall contains the function name and arguments.
type ChatFunctionCall struct {
	// Empty name is omitted so streamed arguments-only deltas never overwrite
	// the tool name a client accumulated from the first delta.
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments"`
}

// UnmarshalJSON 同时兼容官方字符串参数，以及部分 OpenAI 兼容历史回放里的对象参数。
func (c *ChatFunctionCall) UnmarshalJSON(data []byte) error {
	var raw struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	c.Name = raw.Name
	arguments := bytes.TrimSpace(raw.Arguments)
	if len(arguments) == 0 || string(arguments) == "null" {
		c.Arguments = ""
		return nil
	}
	var text string
	if err := json.Unmarshal(arguments, &text); err == nil {
		c.Arguments = text
		return nil
	}
	c.Arguments = string(arguments)
	return nil
}

// ChatCompletionsResponse is the non-streaming response from POST /v1/chat/completions.
type ChatCompletionsResponse struct {
	ID                string       `json:"id"`
	Object            string       `json:"object"` // "chat.completion"
	Created           int64        `json:"created"`
	Model             string       `json:"model"`
	Choices           []ChatChoice `json:"choices"`
	Usage             *ChatUsage   `json:"usage,omitempty"`
	SystemFingerprint string       `json:"system_fingerprint,omitempty"`
	ServiceTier       string       `json:"service_tier,omitempty"`
}

// ChatChoice is a single completion choice.
type ChatChoice struct {
	Index        int         `json:"index"`
	Message      ChatMessage `json:"message"`
	FinishReason string      `json:"finish_reason"` // "stop" | "length" | "tool_calls" | "content_filter"
}

// ChatUsage holds token counts in Chat Completions format.
type ChatUsage struct {
	PromptTokens            int               `json:"prompt_tokens"`
	CompletionTokens        int               `json:"completion_tokens"`
	TotalTokens             int               `json:"total_tokens"`
	PromptTokensDetails     *ChatTokenDetails `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails *ChatTokenDetails `json:"completion_tokens_details,omitempty"`
}

// ChatTokenDetails 提供 token 使用明细。prompt_tokens_details 与
// completion_tokens_details 复用同一结构；未设置字段会被省略，因此两侧只输出各自适用的字段。
//
// 字段集合对齐 OpenAI 官方 CompletionUsage schema：
//   - prompt_tokens_details: cached_tokens, audio_tokens
//   - completion_tokens_details: reasoning_tokens, audio_tokens,
//     accepted_prediction_tokens, rejected_prediction_tokens
type ChatTokenDetails struct {
	CachedTokens             int `json:"cached_tokens,omitempty"`
	AudioTokens              int `json:"audio_tokens,omitempty"`
	CacheCreationTokens      int `json:"cache_creation_tokens,omitempty"`
	CacheWriteTokens         int `json:"cache_write_tokens,omitempty"`
	ReasoningTokens          int `json:"reasoning_tokens,omitempty"`
	AcceptedPredictionTokens int `json:"accepted_prediction_tokens,omitempty"`
	RejectedPredictionTokens int `json:"rejected_prediction_tokens,omitempty"`
	cacheWriteTokensPresent  bool
}

func (details *ChatTokenDetails) UnmarshalJSON(data []byte) error {
	type detailsAlias ChatTokenDetails
	var decoded struct {
		detailsAlias
		CacheWriteTokens json.RawMessage `json:"cache_write_tokens"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*details = ChatTokenDetails(decoded.detailsAlias)
	if len(decoded.CacheWriteTokens) != 0 {
		if err := json.Unmarshal(decoded.CacheWriteTokens, &details.CacheWriteTokens); err != nil {
			return err
		}
		details.cacheWriteTokensPresent = true
	}
	return nil
}

func (details ChatTokenDetails) MarshalJSON() ([]byte, error) {
	type detailsAlias ChatTokenDetails
	var cacheWriteTokens *int
	if details.cacheWriteTokensPresent || details.CacheWriteTokens != 0 {
		cacheWriteTokens = &details.CacheWriteTokens
	}
	return json.Marshal(struct {
		detailsAlias
		CacheWriteTokens *int `json:"cache_write_tokens,omitempty"`
	}{detailsAlias: detailsAlias(details), CacheWriteTokens: cacheWriteTokens})
}

func (details *ChatTokenDetails) cacheCreationInputTokens() int {
	if details == nil {
		return 0
	}
	if details.cacheWriteTokensPresent || details.CacheWriteTokens > 0 {
		return max(details.CacheWriteTokens, 0)
	}
	return max(details.CacheCreationTokens, 0)
}

// ChatCompletionsChunk is a single streaming chunk from POST /v1/chat/completions.
type ChatCompletionsChunk struct {
	ID                string            `json:"id"`
	Object            string            `json:"object"` // "chat.completion.chunk"
	Created           int64             `json:"created"`
	Model             string            `json:"model"`
	Choices           []ChatChunkChoice `json:"choices"`
	Usage             *ChatUsage        `json:"usage,omitempty"`
	SystemFingerprint string            `json:"system_fingerprint,omitempty"`
	ServiceTier       string            `json:"service_tier,omitempty"`
}

// ChatChunkChoice is a single choice in a streaming chunk.
type ChatChunkChoice struct {
	Index        int       `json:"index"`
	Delta        ChatDelta `json:"delta"`
	FinishReason *string   `json:"finish_reason"` // pointer: null when not final
}

// ChatDelta carries incremental content in a streaming chunk.
type ChatDelta struct {
	Role             string           `json:"role,omitempty"`
	Content          *string          `json:"content,omitempty"` // pointer: omit when not present, null vs "" matters
	Refusal          *string          `json:"refusal,omitempty"`
	ReasoningContent *string          `json:"reasoning_content,omitempty"`
	Reasoning        *string          `json:"reasoning,omitempty"`
	ReasoningDetails json.RawMessage  `json:"reasoning_details,omitempty"`
	ToolCalls        []ChatToolCall   `json:"tool_calls,omitempty"`
	Annotations      []ChatAnnotation `json:"annotations,omitempty"`
}

// 兼容 OpenRouter 风格的签名思考记录。
type ChatReasoningDetail struct {
	Type   string `json:"type"`
	Data   string `json:"data,omitempty"`
	Format string `json:"format,omitempty"`
	Index  int    `json:"index"`
}

// ReasoningText 返回消息中的推理文本；正式字段有内容时优先于兼容别名。
func (m ChatMessage) ReasoningText() string {
	if m.ReasoningContent != "" {
		return m.ReasoningContent
	}
	return m.Reasoning
}

// ReasoningText 返回增量中的推理文本；正式字段即使显式为空也优先于兼容别名。
func (d ChatDelta) ReasoningText() *string {
	if d.ReasoningContent != nil {
		return d.ReasoningContent
	}
	return d.Reasoning
}

// ---------------------------------------------------------------------------
// Shared constants
// ---------------------------------------------------------------------------

// DefaultMinMaxOutputTokens 保留旧版输出预算下限，防止极小预算触发上游错误。
const DefaultMinMaxOutputTokens = 128

const minMaxOutputTokens = DefaultMinMaxOutputTokens

// normalizedMinOutputTokens 为未经过启动配置校验的内部调用保留安全默认值。
func normalizedMinOutputTokens(value int) int {
	if value < 16 {
		return DefaultMinMaxOutputTokens
	}
	return value
}
