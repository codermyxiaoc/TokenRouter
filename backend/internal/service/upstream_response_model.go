package service

import (
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const (
	upstreamResponseModelObserverContextKey = "upstream_response_model_observer"
	upstreamResponseModelMaxLength          = 200
)

// 每次转发或每轮 WebSocket 独立观测原始响应。模型声明仅用于展示，
// 不改变转发、模型恢复或计费。服务档位仍由原有结算逻辑单独裁决。
type upstreamResponseModelObserver struct {
	first    string
	terminal string
	conflict bool

	firstTier         string
	firstTierConflict bool
	terminalTier      string
}

func (o *upstreamResponseModelObserver) Observe(model string, terminal bool) {
	model = normalizeObservedUpstreamResponseModel(model)
	if model == "" {
		return
	}
	current := o.Model()
	if current != "" && !strings.EqualFold(current, model) {
		o.conflict = true
	}
	if terminal {
		o.terminal = model
		return
	}
	if o.first == "" {
		o.first = model
	}
}

func normalizeObservedUpstreamResponseModel(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	// 截断可能生成另一个看起来合法的模型名，超长声明不展示。
	if utf8.RuneCountInString(model) > upstreamResponseModelMaxLength {
		return ""
	}
	return model
}

func (o *upstreamResponseModelObserver) ObserveOpenAI(payload []byte, eventType string) {
	model := firstValidTrimmedGJSONModel(payload, "response.model", "model")
	terminal := isUpstreamResponseModelTerminalEvent(eventType)
	// 上游只有携带 model 的事件才同时提供可信的 service_tier；无 model 的
	// 增量帧不能作为计费依据。
	if model == "" {
		return
	}
	o.Observe(model, terminal)
	// Responses 的非终止事件通常只是回显请求档位，只有终止事件和无类型的
	// Chat Completions/非流式 JSON 才能作为实际处理档位的证据。
	if !terminal && strings.TrimSpace(eventType) != "" {
		return
	}
	tier := normalizeObservedOpenAIServiceTier(firstValidTrimmedGJSONModel(payload, "response.service_tier", "service_tier"))
	o.ObserveServiceTier(tier, terminal)
}

func (o *upstreamResponseModelObserver) ObserveAnthropic(payload []byte) {
	model := firstValidTrimmedGJSONModel(payload, "message.model", "model")
	if model != "" {
		o.Observe(model, false)
	}
	tier := normalizeObservedAnthropicSpeed(firstValidTrimmedGJSONModel(payload, "message.usage.speed", "usage.speed"))
	o.ObserveServiceTier(tier, false)
}

// ObserveServiceTier 记录上游声明的服务档位；终止事件优先，互相矛盾的非终止
// 声明全部作废，避免把不确定的档位用于计费。
func (o *upstreamResponseModelObserver) ObserveServiceTier(tier string, terminal bool) {
	if o == nil || tier == "" {
		return
	}
	if terminal {
		o.terminalTier = tier
		return
	}
	if o.firstTier == "" {
		o.firstTier = tier
		return
	}
	if o.firstTier != tier {
		o.firstTierConflict = true
	}
}

// ServiceTier 返回无歧义的上游实际服务档位；没有声明或声明冲突时返回空。
func (o *upstreamResponseModelObserver) ServiceTier() string {
	if o == nil {
		return ""
	}
	if o.terminalTier != "" {
		return o.terminalTier
	}
	if o.firstTierConflict {
		return ""
	}
	return o.firstTier
}

func normalizeObservedOpenAIServiceTier(raw string) string {
	switch value := strings.ToLower(strings.TrimSpace(raw)); value {
	case "priority", "fast":
		return OpenAIFastTierPriority
	case "default", "flex", "scale":
		return value
	default:
		return ""
	}
}

func normalizeObservedAnthropicSpeed(raw string) string {
	switch value := strings.ToLower(strings.TrimSpace(raw)); value {
	case "fast", "standard":
		return value
	default:
		return ""
	}
}

func (o *upstreamResponseModelObserver) ObserveGemini(payload []byte) {
	model := firstValidTrimmedGJSONModel(
		payload,
		"modelVersion",
		"response.modelVersion",
		"response.response.modelVersion",
	)
	// Gemini streaming has no universal terminal event carrying modelVersion;
	// treating each declaration as terminal retains the latest chunk.
	o.Observe(model, true)
}

func (o *upstreamResponseModelObserver) Model() string {
	if o == nil {
		return ""
	}
	if o.terminal != "" {
		return o.terminal
	}
	return o.first
}

func (o *upstreamResponseModelObserver) Conflict() bool {
	return o != nil && o.conflict
}

// 终态声明优先。缺少终态且流中声明冲突时无法确认响应模型。
func (o *upstreamResponseModelObserver) displayModel() string {
	if o == nil || (o.terminal == "" && o.conflict) {
		return ""
	}
	return o.Model()
}

func observedUpstreamResponseModel(c *gin.Context) string {
	return upstreamResponseModelObserverFromContext(c).displayModel()
}

// 同一连接复用 Gin 上下文，但模型和服务档位只属于本轮的上游响应。
// 使用独立观测器，避免前一轮的降档或冲突影响本轮计费。
func beginWSResponseModelObservation(c *gin.Context) *upstreamResponseModelObserver {
	return beginUpstreamResponseModelObservation(c)
}

// 只保存明确授权的模型名。拒绝控制字符，避免异常声明破坏用量写入或伪装成多行映射。
func (f ChannelUsageFields) responseModel(model string) *string {
	if !f.ExposeResponseModel || f.ChannelID <= 0 {
		return nil
	}
	model = normalizeObservedUpstreamResponseModel(model)
	if model == "" || strings.IndexFunc(model, unicode.IsControl) >= 0 ||
		strings.Contains(model, "→") || strings.Contains(model, "->") ||
		!utf8.ValidString(model) {
		return nil
	}
	return &model
}

// 原生 Messages 的计费档位由已有 usage 解析器负责，这里只观测模型，避免影响结算。
func observeAnthropicResponseModel(c *gin.Context, payload []byte) {
	observeAnthropicSafety(c, http.StatusOK, payload)
	if observer := upstreamResponseModelObserverFromContext(c); observer != nil {
		observer.Observe(firstValidTrimmedGJSONModel(payload, "message.model", "model"), false)
	}
}

// Gemini 协议转换会重写客户端模型名，因此从转换前的原始响应读取 modelVersion。
func observeGeminiResponseModel(c *gin.Context, payload []byte) {
	if observer := upstreamResponseModelObserverFromContext(c); observer != nil {
		observer.ObserveGemini(payload)
	}
}

func beginUpstreamResponseModelObservation(c *gin.Context) *upstreamResponseModelObserver {
	observer := &upstreamResponseModelObserver{}
	if c != nil {
		c.Set(upstreamResponseModelObserverContextKey, observer)
	}
	return observer
}

func upstreamResponseModelObserverFromContext(c *gin.Context) *upstreamResponseModelObserver {
	if c == nil {
		return nil
	}
	value, ok := c.Get(upstreamResponseModelObserverContextKey)
	if !ok {
		return nil
	}
	observer, _ := value.(*upstreamResponseModelObserver)
	return observer
}

func observedUpstreamResponseServiceTier(c *gin.Context) string {
	return upstreamResponseModelObserverFromContext(c).ServiceTier()
}

// resolvedOpenAIUpstreamServiceTierFromObserver preserves the final outbound
// request tier. The observed response tier remains separate on
// OpenAIForwardResult.UpstreamResponseServiceTier and is reconciled once, at
// usage time, where the account protocol is available. In particular, the
// private ChatGPT Codex backend commonly reports default even for effective
// Fast turns, while public API response tiers remain authoritative.
func resolvedOpenAIUpstreamServiceTierFromObserver(_ *upstreamResponseModelObserver, outboundBodyTier *string) *string {
	return outboundBodyTier
}
func resolvedOpenAIUpstreamServiceTier(c *gin.Context, outboundBodyTier *string) *string {
	return resolvedOpenAIUpstreamServiceTierFromObserver(upstreamResponseModelObserverFromContext(c), outboundBodyTier)
}

// observeOpenAIServiceTierInContext 在客户端别名恢复前观测上游声明的档位和模型。
func observeOpenAIServiceTierInContext(c *gin.Context, payload []byte, eventType string) {
	if c == nil || len(payload) == 0 {
		return
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	observer.ObserveOpenAI(payload, eventType)
	switch eventType {
	// 原生 Chat 的非终态帧没有 Responses 事件类型，也可能携带 delta.refusal。
	case "", "response.failed", "error", "response.incomplete", "response.completed", "response.done", "response.refusal.done", "response.output_item.done", "response.content_part.done":
		observeOpenAISafety(c, http.StatusOK, payload)
	}
}

// observeOpenAISSEBody 逐帧记录 Responses SSE 中的实际服务档位。
func observeOpenAISSEBody(c *gin.Context, body string) {
	if c == nil || strings.TrimSpace(body) == "" {
		return
	}
	forEachOpenAISSEFrame(body, func(eventType string, payload []byte) {
		observeOpenAIServiceTierInContext(c, payload, eventType)
	})
}

// openAIChatCompletionServiceTierEventType 为 Chat Completions 的结束 chunk
// 补出终止事件语义，使终态实际档位可以覆盖早期请求档位回显。
func openAIChatCompletionServiceTierEventType(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	if isOpenAIChatUsageOnlyStreamChunk(string(payload)) {
		return "response.completed"
	}
	for _, choice := range gjson.GetBytes(payload, "choices").Array() {
		if strings.TrimSpace(choice.Get("finish_reason").String()) != "" {
			return "response.completed"
		}
	}
	return ""
}

func firstValidTrimmedGJSONModel(payload []byte, paths ...string) string {
	if len(payload) == 0 {
		return ""
	}
	for _, path := range paths {
		value := gjson.GetBytes(payload, path)
		if !value.Exists() || value.Type != gjson.String {
			continue
		}
		if model := strings.TrimSpace(value.String()); model != "" {
			// Validate only after finding a candidate. This avoids a full validation
			// pass on the common model-free delta path while still rejecting malformed
			// payloads that appear to declare a model.
			if !gjson.ValidBytes(payload) {
				return ""
			}
			return model
		}
	}
	return ""
}

func isUpstreamResponseModelTerminalEvent(eventType string) bool {
	switch strings.TrimSpace(eventType) {
	case "response.completed", "response.done", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
		return true
	default:
		return false
	}
}
