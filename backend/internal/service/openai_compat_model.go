package service

import (
	"strings"

	"github.com/TokenFlux/TokenRouter/internal/pkg/apicompat"
)

func NormalizeOpenAICompatRequestedModel(model string) string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return ""
	}

	normalized, _, ok := splitOpenAICompatReasoningModel(trimmed)
	if !ok || normalized == "" {
		return trimmed
	}
	return normalized
}

func applyOpenAICompatModelNormalization(req *apicompat.AnthropicRequest) {
	if req == nil {
		return
	}

	originalModel := strings.TrimSpace(req.Model)
	if originalModel == "" {
		return
	}

	normalizedModel, derivedEffort, recognized := splitOpenAICompatReasoningModel(originalModel)
	if recognized && normalizedModel != "" {
		req.Model = normalizedModel
	}

	if req.OutputConfig != nil && strings.TrimSpace(req.OutputConfig.Effort) != "" {
		return
	}

	claudeEffort := openAIReasoningEffortToClaudeOutputEffort(derivedEffort)
	// Astra 6.3 区分 xhigh 和 max，保留别名中的原始档位，避免桥接后升档。
	if derivedEffort == "xhigh" && isOpenAIGPT63Model(originalModel) {
		claudeEffort = derivedEffort
	}
	// 保留不受支持的原始档位，让最终模型校验明确拒绝，避免隐式变成默认档位。
	if (isOpenAIGPT61SolModel(originalModel) || openAIAstraOrSolModelID(originalModel) != "") && (derivedEffort == "none" || derivedEffort == "minimal") {
		claudeEffort = derivedEffort
	}
	// 新型号明确支持关闭推理，模型后缀也不能意外回落到桥接默认 medium。
	if derivedEffort == "none" && (isOpenAIGPT6SolModel(originalModel) || isOpenAIGPT6LunaModel(originalModel) || isOpenAIGPT61TerraModel(originalModel)) {
		claudeEffort = "none"
	}
	if claudeEffort == "" {
		return
	}

	if req.OutputConfig == nil {
		req.OutputConfig = &apicompat.AnthropicOutputConfig{}
	}
	req.OutputConfig.Effort = claudeEffort
}

func splitOpenAICompatReasoningModel(model string) (normalizedModel string, reasoningEffort string, ok bool) {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return "", "", false
	}
	if id, effort, matched := splitOpenAIGPT63Model(trimmed); matched {
		return id, effort, true
	}

	modelID := trimmed
	if strings.Contains(modelID, "/") {
		parts := strings.Split(modelID, "/")
		modelID = parts[len(parts)-1]
	}
	modelID = strings.TrimSpace(modelID)
	if !strings.HasPrefix(strings.ToLower(modelID), "gpt-") {
		return trimmed, "", false
	}

	parts := strings.FieldsFunc(strings.ToLower(modelID), func(r rune) bool {
		switch r {
		case '-', '_', ' ':
			return true
		default:
			return false
		}
	})
	if len(parts) == 0 {
		return trimmed, "", false
	}

	last := strings.NewReplacer("-", "", "_", "", " ", "").Replace(parts[len(parts)-1])
	switch last {
	case "none":
		if isOpenAIGPT61SolModel(modelID) || openAIAstraOrSolModelID(modelID) != "" || isOpenAIGPT61TerraModel(modelID) || isOpenAIGPT6SolModel(modelID) || isOpenAIGPT6LunaModel(modelID) {
			reasoningEffort = "none"
		}
	case "minimal":
		if isOpenAIGPT61SolModel(modelID) || openAIAstraOrSolModelID(modelID) != "" {
			reasoningEffort = "minimal"
		}
	case "low", "medium", "high":
		reasoningEffort = last
	case "xhigh", "extrahigh":
		reasoningEffort = "xhigh"
	case "max":
		// max 是 GPT-5.6+ 的新增 reasoning 档位；旧模型
		// gpt-5.1-codex-max 中的 max 是模型名组成部分，不能剥离。
		if !openAIModelSupportsReasoningEffort(modelID, last) {
			return trimmed, "", false
		}
		reasoningEffort = last
	default:
		return trimmed, "", false
	}

	return normalizeCodexModel(modelID), reasoningEffort, true
}

func openAIReasoningEffortToClaudeOutputEffort(effort string) string {
	switch strings.TrimSpace(effort) {
	case "low", "medium", "high":
		return effort
	case "xhigh":
		return "max"
	case "max":
		return effort
	default:
		return ""
	}
}

// openAICompatAnthropicReasoningEffort 在最终上游模型确定后重新裁定 Messages 桥接的推理强度。
// Anthropic 的 max 通常转换为 OpenAI xhigh，但 GPT-5.6 支持原生 max，不能因客户端别名而降级。
func openAICompatAnthropicReasoningEffort(req *apicompat.AnthropicRequest, upstreamModel, convertedEffort string) string {
	if convertedEffort == "none" {
		return convertedEffort
	}
	if req == nil || req.OutputConfig == nil || strings.TrimSpace(req.OutputConfig.Effort) == "" {
		// DeepSeek 不接受默认 medium，未指定时采用原生 high。
		if convertedEffort == "medium" && strings.HasPrefix(strings.ToLower(lastOpenAIModelSegment(upstreamModel)), "deepseek-") {
			return "high"
		}
		return convertedEffort
	}
	if !strings.EqualFold(strings.TrimSpace(req.OutputConfig.Effort), "max") {
		return convertedEffort
	}
	if normalized := normalizeOpenAIReasoningEffortForModel(req.OutputConfig.Effort, upstreamModel); normalized != "" {
		return normalized
	}
	if strings.EqualFold(strings.TrimSpace(convertedEffort), "max") {
		return "xhigh"
	}
	return convertedEffort
}
