package service

import (
	"context"
	"encoding/json"
	"github.com/TokenFlux/TokenRouter/internal/pkg/antigravity"
	"github.com/tidwall/gjson"
	"strings"
)

// Gemini 原生请求（/v1beta/models/{model}:generateContent 等）经 Antigravity 账号转发时，
// 客户端（如 Antigravity CLI / go-genai）习惯发"裸"模型名（gemini-3.8-flash）并用
// generationConfig.thinkingConfig 表达思考深度；而 Antigravity 上游的模型目录只有
// gemini-3.8-flash-low / -medium / -high / -tiered 这类带后缀的变体，裸名直接转发会被上游
// 以 404 "Requested entity was not found." 拒绝。
//
// 这里在账号 model_mapping 没有为裸名配置显式条目、但配置了它的后缀变体时，
// 按 thinkingConfig 自动挑一个变体：
//   - thinkingLevel: "low" / "medium" / "high" → 同名后缀
//   - thinkingBudget: -1（动态）→ high；0 → low；1..1024 → low；1025..8192 → medium；>8192 → high
//   - 未携带 thinkingConfig → high（与 Gemini 3 系列默认开启动态思考一致）
// 选中的后缀在映射表里不存在时按 high → medium → low → tiered 的顺序降级到存在的变体。
// 用户显式配置的精确或通配符映射始终优先，行为与现在完全一致。

// geminiThinkingTierSuffixes 是 Gemini 模型 ID 上表示思考档位的全部后缀（统一小写）。
// Antigravity 目录除 -low/-medium/-high/-tiered 外还会登记 -xhigh 等档位（如 gemini-4-neon-xhigh），
// 判断“是否已带档位后缀”、出站是否叠加 thinkingLevel、以及用量审计识别档位变体都以此为准。
// 注意：裸名自动解析时的候选档位顺序是另一份列表（见 resolveGeminiThinkingVariantForLevel），
// 不会因为这里多列了后缀而主动升档。
var geminiThinkingTierSuffixes = []string{"-minimal", "-low", "-medium", "-high", "-xhigh", "-max", "-tiered"}

const (
	geminiThinkingBudgetLowMax    = 1024
	geminiThinkingBudgetMediumMax = 8192
)

type geminiThinkingConfigProbe struct {
	GenerationConfig struct {
		ThinkingConfig *struct {
			ThinkingBudget *json.Number `json:"thinkingBudget"`
			ThinkingLevel  string       `json:"thinkingLevel"`
		} `json:"thinkingConfig"`
	} `json:"generationConfig"`
}

// hasGeminiThinkingVariantSuffix 判断模型名是否已经带了思考深度后缀。
// 已带后缀（包括 -xhigh）的模型名不再参与裸名变体解析，直接走常规映射。
func hasGeminiThinkingVariantSuffix(model string) bool {
	_, ok := trimGeminiThinkingTierSuffix(model)
	return ok
}

// trimGeminiThinkingTierSuffix 去掉 Gemini 模型 ID 末尾的思考档位后缀，返回 (基础模型名, 是否带后缀)。
// 比较不区分大小写，返回的基础模型名保留原始大小写；去掉后缀后为空的名字不视为档位变体。
func trimGeminiThinkingTierSuffix(model string) (string, bool) {
	lower := strings.ToLower(model)
	for _, suffix := range geminiThinkingTierSuffixes {
		if strings.HasSuffix(lower, suffix) && len(model) > len(suffix) {
			return model[:len(model)-len(suffix)], true
		}
	}
	return model, false
}

// geminiThinkingLevelFromBody 从 Gemini 原生请求体推导期望的思考档位（low/medium/high/xhigh）。
// 解析失败或未携带 thinkingConfig 时返回 "high"。
func geminiThinkingLevelFromBody(body []byte) string {
	if len(body) == 0 {
		return "high"
	}
	var probe geminiThinkingConfigProbe
	if err := json.Unmarshal(body, &probe); err != nil || probe.GenerationConfig.ThinkingConfig == nil {
		return "high"
	}
	tc := probe.GenerationConfig.ThinkingConfig
	switch strings.ToLower(strings.TrimSpace(tc.ThinkingLevel)) {
	case "minimal", "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh", "max":
		return "xhigh"
	}
	if tc.ThinkingBudget == nil {
		return "high"
	}
	budget, err := tc.ThinkingBudget.Float64()
	if err != nil {
		return "high"
	}
	switch {
	case budget < 0:
		return "high" // -1 = 动态思考
	case budget <= geminiThinkingBudgetLowMax:
		return "low" // 含 0（关闭思考）：上游没有"无思考"变体，取最浅档，budget 本身仍原样透传
	case budget <= geminiThinkingBudgetMediumMax:
		return "medium"
	default:
		return "high"
	}
}

// geminiThinkingLevelFromClaudeBody 结合兼容层转换后的 output_config.effort 与 thinking 配置推导档位。
// OpenAI Responses / Chat Completions 在 effort=low/minimal/none 时可能只写 output_config.effort 而不写 thinking，
// 优先读取显式 effort 可避免裸 Gemini 模型被默认归入 high 变体。
func geminiThinkingLevelFromClaudeBody(claudeBody []byte, thinking *antigravity.ThinkingConfig) string {
	intent := parseClaudeThinkingIntent(claudeBody)
	if intent.thinkingType != "disabled" {
		switch strings.ToLower(strings.TrimSpace(gjson.GetBytes(claudeBody, "output_config.effort").String())) {
		case "xhigh", "max":
			return "xhigh"
		}
	}
	switch intent.tier {
	case "minimal", "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	default:
		return geminiThinkingLevelFromClaudeThinking(thinking)
	}
}

// geminiThinkingLevelFromClaudeThinking 用 Claude Messages 协议的 thinking 配置推导档位，
// 阈值与 geminiThinkingLevelFromBody 保持一致，使同一请求无论走 Gemini 原生还是
// Chat Completions / Messages 兼容层都落到同一个上游变体。
func geminiThinkingLevelFromClaudeThinking(thinking *antigravity.ThinkingConfig) string {
	if thinking == nil {
		return "high"
	}
	if strings.EqualFold(strings.TrimSpace(thinking.Type), "disabled") {
		return "low"
	}
	budget := thinking.BudgetTokens
	switch {
	case budget <= 0:
		return "high" // 动态思考 / 未指定预算
	case budget <= geminiThinkingBudgetLowMax:
		return "low"
	case budget <= geminiThinkingBudgetMediumMax:
		return "medium"
	default:
		return "high"
	}
}

// accountRawModelMappingMatches 判断模型是否命中用户显式配置的精确或通配符映射，
// 区分管理员映射意图与 resolveModelMapping 运行时补进来的默认透传条目。
func accountRawModelMappingMatches(account *Account, model string) bool {
	if account == nil || account.Credentials == nil {
		return false
	}
	raw, _ := account.Credentials["model_mapping"].(map[string]any)
	for pattern, target := range raw {
		// 与 GetModelMapping 保持一致，非字符串映射不会参与实际路由。
		if _, valid := target.(string); valid && matchWildcard(pattern, model) {
			return true
		}
	}
	return false
}

// resolveGeminiThinkingVariant 为裸 Gemini 模型名挑选账号映射表里存在的思考深度变体。
// 返回 (映射后的上游模型名, 是否命中)。未命中时调用方应回退到常规 getMappedModel 流程。
func resolveGeminiThinkingVariant(account *Account, requestedModel string, body []byte) (string, bool) {
	return resolveGeminiThinkingVariantForLevel(account, requestedModel, geminiThinkingLevelFromBody(body))
}

// resolveGeminiThinkingVariantForLevel 统一不同入站协议的思考档位解析结果。
func resolveGeminiThinkingVariantForLevel(account *Account, requestedModel string, preferred string) (string, bool) {
	if account == nil {
		return "", false
	}
	model := strings.TrimSpace(strings.TrimPrefix(requestedModel, "models/"))
	if !strings.HasPrefix(model, "gemini-") || hasGeminiThinkingVariantSuffix(model) {
		return "", false
	}
	mapping := account.GetModelMapping()
	if len(mapping) == 0 {
		return "", false
	}
	// 裸名本身已有"真正的"映射 → 尊重现有配置，不做推导。判定分两层：
	//   1. 映射目标不是自己（如 gemini-3.8-flash → gemini-3.8-flash-tiered）：用户明确指定了目标；
	//   2. 映射目标是自己（原样透传）：仅当命中用户写入的精确或通配符映射时才尊重。
	//      resolveModelMapping 会给每个 Antigravity 账号自动补 gemini-3.x-flash 裸名自映射
	//      （ensureAntigravityDefaultPassthroughs），而上游目录里并没有裸名模型，那条自映射
	//      正是导致 404 的来源，不能算作用户意图。
	if mapped, matched := resolveRequestedModelInMapping(mapping, model); matched {
		if strings.TrimSpace(mapped) != model || accountRawModelMappingMatches(account, model) {
			return "", false
		}
	}

	if preferred == "" {
		preferred = "high"
	}
	order := []string{preferred}
	for _, level := range []string{"high", "medium", "low", "tiered"} {
		if level != preferred {
			order = append(order, level)
		}
	}
	for _, level := range order {
		candidate := model + "-" + level
		if mapped, matched := resolveRequestedModelInMapping(mapping, candidate); matched && strings.TrimSpace(mapped) != "" {
			return mapped, true
		}
	}
	return "", false
}

// antigravityThinkingLevelKey 使调度、重试和实际转发使用同一个 Gemini 变体。
type antigravityThinkingLevelKey struct{}

func withAntigravityThinkingLevel(ctx context.Context, level string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, antigravityThinkingLevelKey{}, level)
}

// WithAntigravityThinkingLevelFromBody 在调度前保存 Gemini 原生或 Messages 入站的思考预算。
func WithAntigravityThinkingLevelFromBody(ctx context.Context, body []byte) context.Context {
	var probe struct {
		Thinking         *antigravity.ThinkingConfig `json:"thinking"`
		GenerationConfig json.RawMessage             `json:"generationConfig"`
	}
	if json.Unmarshal(body, &probe) != nil {
		return ctx
	}
	level := geminiThinkingLevelFromClaudeThinking(probe.Thinking)
	if len(probe.GenerationConfig) > 0 {
		level = geminiThinkingLevelFromBody(body)
	}
	return withAntigravityThinkingLevel(ctx, level)
}

func antigravityThinkingLevelFromContext(ctx context.Context) string {
	if ctx != nil {
		if level, ok := ctx.Value(antigravityThinkingLevelKey{}).(string); ok {
			return level
		}
	}
	return "high"
}
