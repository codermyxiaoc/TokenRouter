package service

import (
	"context"
	"strings"

	"github.com/tidwall/gjson"
)

// ReasoningEffortPersistent 只用于用量记录和超时分档，不向请求体注入该值。
const ReasoningEffortPersistent = "persistent"

// 原始请求可使用别名。在上游型号确定前保留标记及非 GPT-6.3 的普通档位。
type pendingPersistentUsageKey struct{}

type usageReasoningFields struct {
	raw        string
	persistent bool
}

func usageEffortFields(latest, nested, flat, output string, experimental bool) usageReasoningFields {
	if latest != "" {
		return usageReasoningFields{latest, strings.EqualFold(latest, "disabled")}
	}
	top := firstNonEmpty(nested, flat)
	return usageReasoningFields{
		raw: firstNonEmpty(top, output),
		// Anthropic 的 output_config.effort 不属于持久推理协议。
		persistent: experimental || strings.EqualFold(top, "disabled"),
	}
}

func usageEffortFromBody(body []byte, includeOutputConfig bool) usageReasoningFields {
	root := parseRawJSONView(body)
	reasoning := root.Get("reasoning")
	latest, _ := latestResponsesInputEffort(body, true)
	var output string
	if includeOutputConfig {
		output = root.Get("output_config.effort").Str
	}
	return usageEffortFields(latest, reasoning.Get("effort").Str, root.Get("reasoning_effort").Str, output, reasoning.Get("experimental.persistent").IsObject())
}

func usageEffortFromMap(body map[string]any, includeOutputConfig bool) usageReasoningFields {
	reasoning, _ := body["reasoning"].(map[string]any)
	nested, _ := reasoning["effort"].(string)
	flat, _ := body["reasoning_effort"].(string)
	experimental, _ := reasoning["experimental"].(map[string]any)
	persistent, _ := experimental["persistent"].(map[string]any)
	var output string
	if includeOutputConfig {
		config, _ := body["output_config"].(map[string]any)
		output, _ = config["effort"].(string)
	}
	return usageEffortFields(latestResponsesInputEffortFromMap(body, true), nested, flat, output, persistent != nil)
}

func (f usageReasoningFields) requested(target string, clientModels ...string) *string {
	if f.persistent && isOpenAIGPT63Model(target) {
		value := ReasoningEffortPersistent
		return &value
	}
	if f.raw != "" {
		return optionalTrimmedStringPtr(normalizeRequestedOpenAIReasoningEffort(f.raw))
	}
	for _, model := range clientModels {
		if effort := canonicalReasoningEffortFromModelSuffix(model); effort != "" {
			return &effort
		}
	}
	return nil
}

// 转发记录仅在实际目标支持时使用持久推理标签，保留项目原有的 max 归一化语义。
func (f usageReasoningFields) forwarded(target string, modelCandidates []string) *string {
	if f.persistent && isOpenAIGPT63Model(target) {
		value := ReasoningEffortPersistent
		return &value
	}
	return resolveOpenAIReasoningEffort(f.raw, modelCandidates)
}

// ResolveRequestedReasoningEffort 只用客户端型号推导后缀，避免把管理员映射的档位记为用户输入。
func ResolveRequestedReasoningEffort(body []byte, client, target string) *string {
	if client == "" {
		client = strings.TrimSpace(gjson.GetBytes(body, "model").String())
	}
	return usageEffortFromBody(body, true).requested(firstNonEmpty(target, client), client)
}

// WithRequestedReasoningEffortFromBody 在策略改写前提取原始请求，避免将完整请求体保存在上下文中。
func WithRequestedReasoningEffortFromBody(ctx context.Context, body []byte, client string) context.Context {
	return usageEffortFromBody(body, true).bind(ctx, client)
}

// WithRequestedReasoningEffortFromFields 复用 Responses 入口已扫描的顶层字段。
func WithRequestedReasoningEffortFromFields(ctx context.Context, body []byte, nested, flat, output string, experimental bool, client string) context.Context {
	latest, _ := latestResponsesInputEffort(body, true)
	return usageEffortFields(latest, nested, flat, output, experimental).bind(ctx, client)
}

func (f usageReasoningFields) bind(ctx context.Context, client string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if f.persistent {
		// 仅保留短字符串，不引用原始请求底层字节数组。
		f.raw = strings.Clone(f.raw)
		ctx = context.WithValue(ctx, pendingPersistentUsageKey{}, f)
	}
	if effort := f.requested(client, client); effort != nil {
		ctx = WithRequestedReasoningEffort(ctx, *effort)
	}
	return ctx
}

// RequestedReasoningEffortFromContextForModels 以首次确定的实际转发型号为准，不混用后续候选型号。
func RequestedReasoningEffortFromContextForModels(ctx context.Context, upstream, client string) *string {
	if ctx != nil {
		if f, ok := ctx.Value(pendingPersistentUsageKey{}).(usageReasoningFields); ok {
			return f.requested(firstNonEmpty(upstream, client), client)
		}
	}
	return RequestedReasoningEffortFromContext(ctx)
}
