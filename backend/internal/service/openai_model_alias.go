package service

import (
	"strconv"
	"strings"
)

func lastOpenAIModelSegment(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	if strings.Contains(model, "/") {
		parts := strings.Split(model, "/")
		model = parts[len(parts)-1]
	}
	return strings.TrimSpace(model)
}

func canonicalizeOpenAIModelAliasSpelling(model string) string {
	model = strings.ToLower(lastOpenAIModelSegment(model))
	if model == "" {
		return ""
	}

	normalized := strings.ReplaceAll(model, "_", "-")
	normalized = strings.Join(strings.Fields(normalized), "-")
	for strings.Contains(normalized, "--") {
		normalized = strings.ReplaceAll(normalized, "--", "-")
	}

	if strings.HasPrefix(normalized, "gpt5") {
		normalized = "gpt-5" + strings.TrimPrefix(normalized, "gpt5")
	}
	if !strings.HasPrefix(normalized, "gpt-") && !strings.Contains(normalized, "codex") {
		return ""
	}

	replacements := []struct {
		from string
		to   string
	}{
		{"gpt-5.6sol", "gpt-5.6-sol"},
		{"gpt-5.6terra", "gpt-5.6-terra"},
		{"gpt-5.6luna", "gpt-5.6-luna"},
		{"gpt-5.5pro", "gpt-5.5-pro"},
		{"gpt-5.4mini", "gpt-5.4-mini"},
		{"gpt-5.4nano", "gpt-5.4-nano"},
		{"gpt-5.3-codexspark", "gpt-5.3-codex-spark"},
		{"gpt-5.3codexspark", "gpt-5.3-codex-spark"},
		{"gpt-5.3codex", "gpt-5.3-codex"},
	}
	for _, replacement := range replacements {
		normalized = strings.ReplaceAll(normalized, replacement.from, replacement.to)
	}
	return normalized
}

func openAIModelSupportsReasoningEffort(model string, effort string) bool {
	value := strings.ToLower(strings.TrimSpace(effort))
	if value == "" {
		return false
	}
	value = strings.NewReplacer("-", "", "_", "", " ", "").Replace(value)
	if (isOpenAIGPT61SolModel(model) || openAIAstraOrSolModelID(model) != "") && (value == "none" || value == "minimal") {
		return false
	}
	switch value {
	case "max":
		return openAIModelSupportsMaxReasoningEffort(model)
	case "ultra":
		// Ultra 不是上游 reasoning effort，任何模型都不应声明支持。
		return false
	default:
		return true
	}
}

func openAIModelSupportsMaxReasoningEffort(model string) bool {
	if isOpenAIModelAtLeastVersion(model, 5, 6) {
		return true
	}

	// 国产模型的原生 max 档位与 GPT-5.6 使用同一 usage 语义。
	normalized := strings.ToLower(lastOpenAIModelSegment(model))
	normalized = strings.ReplaceAll(normalized, "_", "-")
	switch {
	case strings.HasPrefix(normalized, "deepseek-v4"), normalized == "deepseek-flash":
		return true
	case strings.HasPrefix(normalized, "glm-"):
		return true
	case strings.HasPrefix(normalized, "kimi-"), strings.HasPrefix(normalized, "moonshot-"):
		return true
	case normalized == "k3" || strings.HasPrefix(normalized, "k3-") || isKimiK31Model(normalized) || normalized == "minimax-m4" || normalized == "minimax-m4-highspeed":
		return true
	default:
		return false
	}
}

func isOpenAIModelAtLeastVersion(model string, minMajor, minMinor int) bool {
	major, minor, ok := parseOpenAIModelVersion(model)
	if !ok {
		return false
	}
	if major != minMajor {
		return major > minMajor
	}
	return minor >= minMinor
}

func parseOpenAIModelVersion(model string) (major int, minor int, ok bool) {
	normalized := canonicalizeOpenAIModelAliasSpelling(model)
	if normalized == "" || !strings.HasPrefix(normalized, "gpt-") {
		return 0, 0, false
	}

	rest := strings.TrimPrefix(normalized, "gpt-")
	majorEnd := 0
	for majorEnd < len(rest) && rest[majorEnd] >= '0' && rest[majorEnd] <= '9' {
		majorEnd++
	}
	if majorEnd == 0 {
		return 0, 0, false
	}

	major, err := strconv.Atoi(rest[:majorEnd])
	if err != nil {
		return 0, 0, false
	}

	minor = 0
	if majorEnd < len(rest) && rest[majorEnd] == '.' {
		minorStart := majorEnd + 1
		minorEnd := minorStart
		for minorEnd < len(rest) && rest[minorEnd] >= '0' && rest[minorEnd] <= '9' {
			minorEnd++
		}
		if minorEnd == minorStart {
			return 0, 0, false
		}
		minor, err = strconv.Atoi(rest[minorStart:minorEnd])
		if err != nil {
			return 0, 0, false
		}
	}

	return major, minor, true
}

func normalizeKnownOpenAICodexModel(model string) string {
	normalized := canonicalizeOpenAIModelAliasSpelling(model)
	if normalized == "" {
		return ""
	}

	if isOpenAIGPT61SolModel(normalized) {
		return "gpt-6.1-sol"
	}
	if base := openAIAstraOrSolModelID(normalized); base != "" {
		return base
	}
	// 6.1 Terra 与 6 Sol/Luna 一样接受 none 档位，共用受支持别名的归一规则。
	if mapped := normalizeOpenAIGPT6SolLunaModel(normalized); mapped != "" {
		return mapped
	}
	// 新产品只接受已登记的别名，未知后缀不能再进入旧 Codex 兜底。
	if strings.HasPrefix(normalized, "gpt-6.3-astra-") || normalized == "gpt-6.2-sol" || strings.HasPrefix(normalized, "gpt-6.2-sol-") ||
		normalized == "gpt-6.2-astra" || strings.HasPrefix(normalized, "gpt-6.2-astra-") ||
		normalized == "gpt-6.1-sol" || strings.HasPrefix(normalized, "gpt-6.1-sol-") ||
		normalized == "gpt-6.1-terra" || strings.HasPrefix(normalized, "gpt-6.1-terra-") ||
		normalized == "gpt-6-sol" || strings.HasPrefix(normalized, "gpt-6-sol-") ||
		normalized == "gpt-6-luna" || strings.HasPrefix(normalized, "gpt-6-luna-") {
		return ""
	}

	if mapped := getNormalizedCodexModel(normalized); mapped != "" {
		return mapped
	}
	if strings.HasSuffix(normalized, "-openai-compact") {
		if mapped := getNormalizedCodexModel(strings.TrimSuffix(normalized, "-openai-compact")); mapped != "" {
			return mapped
		}
	}

	switch {
	case isOpenAIGPT6AstraModel(normalized):
		return "gpt-6-astra"
	case strings.Contains(normalized, "gpt-5.6-sol"):
		return "gpt-5.6-sol"
	case strings.Contains(normalized, "gpt-5.6-terra"):
		return "gpt-5.6-terra"
	case strings.Contains(normalized, "gpt-5.6-luna"):
		return "gpt-5.6-luna"
	case normalized == "gpt-5.6" || strings.HasPrefix(normalized, "gpt-5.6-"):
		// 只内置 Sol/Terra/Luna，裸名称和未知变体不得落入旧 GPT 兜底。
		return ""
	case strings.Contains(normalized, "gpt-5.5-pro"):
		return "gpt-5.5-pro"
	case strings.Contains(normalized, "gpt-5.5"):
		return "gpt-5.5"
	case strings.Contains(normalized, "gpt-5.4-mini"):
		return "gpt-5.4-mini"
	case strings.Contains(normalized, "gpt-5.4-nano"):
		return "gpt-5.4-nano"
	case strings.Contains(normalized, "gpt-5.4"):
		return "gpt-5.4"
	case strings.Contains(normalized, "gpt-5.2"):
		return "gpt-5.2"
	case strings.Contains(normalized, "gpt-5.3-codex-spark"):
		return "gpt-5.3-codex-spark"
	case strings.Contains(normalized, "gpt-5.3-codex"):
		return "gpt-5.3-codex"
	case strings.Contains(normalized, "gpt-5.3"):
		return "gpt-5.3-codex"
	case strings.Contains(normalized, "codex"):
		return "gpt-5.3-codex"
	case strings.Contains(normalized, "gpt-5"):
		return "gpt-5.4"
	default:
		return ""
	}
}

// isOpenAIGPT56Model 判断是否 GPT-5.6 系列模型；入参可为原始模型名
// （含大小写/路径/后缀变体）或已归一化的基名，两者均能正确识别。
func isOpenAIGPT56Model(model string) bool {
	normalized := canonicalizeOpenAIModelAliasSpelling(model)
	for _, prefix := range []string{"gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna"} {
		if normalized == prefix || strings.HasPrefix(normalized, prefix+"-") {
			return true
		}
	}
	return false
}

// isOpenAIGPT6AstraModel 判断是否 GPT-6 Astra 模型；支持带渠道前缀和版本后缀的名称。
func isOpenAIGPT6AstraModel(model string) bool {
	normalized := canonicalizeOpenAIModelAliasSpelling(model)
	return normalized == "gpt-6-astra" || strings.HasPrefix(normalized, "gpt-6-astra-")
}

// normalizeOpenAIGPT6SolLunaModel 仅归一明确产品和受支持的推理别名。
// 官方尚未公布日期快照；不能把未知版本、preview 或其它产品后缀归入现有定价。
func normalizeOpenAIGPT6SolLunaModel(model string) string {
	normalized := canonicalizeOpenAIModelAliasSpelling(model)
	normalized = strings.TrimSuffix(normalized, "-openai-compact")
	for _, base := range []string{"gpt-6-sol", "gpt-6-luna", "gpt-6.1-terra"} {
		if normalized == base {
			return base
		}
		if suffix, ok := strings.CutPrefix(normalized, base+"-"); ok {
			switch suffix {
			case "none", "low", "medium", "high", "xhigh", "max":
				return base
			}
		}
	}
	return ""
}

// isOpenAIGPT6SolModel 供模型能力和专属价格回退复用同一产品边界。
func isOpenAIGPT6SolModel(model string) bool {
	return normalizeOpenAIGPT6SolLunaModel(model) == "gpt-6-sol"
}

// isOpenAIGPT61TerraModel 识别 6.1 Terra 及其受支持的推理别名（含 none），未知后缀不归入。
func isOpenAIGPT61TerraModel(model string) bool {
	return normalizeOpenAIGPT6SolLunaModel(model) == "gpt-6.1-terra"
}

// isOpenAIGPT61TerraModelSpelling 在受支持别名之外额外识别 -minimal 拼写，仅用于推理强度校验：
// Terra 官方档位为 none 到 max，不包含 minimal，需要识别出来后返回 400，而不是当作未知模型放行。
func isOpenAIGPT61TerraModelSpelling(model string) bool {
	if isOpenAIGPT61TerraModel(model) {
		return true
	}
	return strings.TrimSuffix(canonicalizeOpenAIModelAliasSpelling(model), "-openai-compact") == "gpt-6.1-terra-minimal"
}

// isOpenAIGPT6LunaModel 不接受未公布的其它 Luna 变体。
func isOpenAIGPT6LunaModel(model string) bool {
	return normalizeOpenAIGPT6SolLunaModel(model) == "gpt-6-luna"
}

func appendUsageBillingModelCandidate(candidates []string, seen map[string]struct{}, model string) []string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return candidates
	}
	add := func(candidate string) {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			return
		}
		key := strings.ToLower(candidate)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		candidates = append(candidates, candidate)
	}

	add(trimmed)
	if canonical := canonicalizeOpenAIModelAliasSpelling(trimmed); canonical != "" {
		add(canonical)
	}
	if normalized := normalizeKnownOpenAICodexModel(trimmed); normalized != "" {
		add(normalized)
	}
	return candidates
}

func usageBillingModelCandidates(primary string, alternates ...string) []string {
	seen := make(map[string]struct{}, 1+len(alternates))
	candidates := appendUsageBillingModelCandidate(nil, seen, primary)
	for _, alternate := range alternates {
		candidates = appendUsageBillingModelCandidate(candidates, seen, alternate)
	}
	return candidates
}

func firstUsageBillingModel(candidates []string) string {
	for _, candidate := range candidates {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// 兼容层保留 GPT-6.3 Astra 的日期快照，仅将已知推理后缀拆为独立档位。
// none、minimal 仍需识别，以便参数校验明确拒绝。
func splitOpenAIGPT63Model(model string) (modelID, effort string, ok bool) {
	const base = "gpt-6.3-astra"
	id := strings.TrimSuffix(canonicalizeOpenAIModelAliasSpelling(model), "-openai-compact")
	if id == base {
		return base, "", true
	}
	suffix, ok := strings.CutPrefix(id, base+"-")
	if !ok {
		return "", "", false
	}
	switch suffix {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return base, suffix, true
	}
	if isCodexDateSuffix(suffix) {
		return id, "", true
	}
	return "", "", false
}

// GPT-6.3 的型号识别与 GPT-6.2 的 Ultrafast 资格分开。
func isOpenAIGPT63Model(model string) bool {
	_, _, ok := splitOpenAIGPT63Model(model)
	return ok
}

func openAIAstraOrSolModelID(model string) string {
	if isOpenAIGPT63Model(model) {
		return "gpt-6.3-astra"
	}
	return openAIGPT62ModelID(model)
}

// openAIGPT62ModelID 返回 GPT-6.2 Sol/Astra 的发布模型名；支持推理档位与 compact 后缀。
// none/minimal 后缀仍可识别，以便推理强度校验明确拒绝而不是当作未知模型放行。
func openAIGPT62ModelID(model string) string {
	id := strings.TrimSuffix(canonicalizeOpenAIModelAliasSpelling(model), "-openai-compact")
	for _, base := range []string{"gpt-6.2-sol", "gpt-6.2-astra"} {
		if id == base {
			return base
		}
		if suffix, ok := strings.CutPrefix(id, base+"-"); ok {
			switch suffix {
			case "none", "minimal", "low", "medium", "high", "xhigh", "max":
				return base
			}
		}
	}
	return ""
}

// isOpenAIGPT62Model 判断是否 GPT-6.2 Sol/Astra（含受支持的推理档位别名）。
func isOpenAIGPT62Model(model string) bool {
	return openAIGPT62ModelID(model) != ""
}

// isOpenAIGPT61SolModel 保留 6.1 Sol 独立身份；无效推理档位仍可识别以便显式校验。
func isOpenAIGPT61SolModel(model string) bool {
	id := strings.TrimSuffix(canonicalizeOpenAIModelAliasSpelling(model), "-openai-compact")
	if id == "gpt-6.1-sol" {
		return true
	}
	suffix, ok := strings.CutPrefix(id, "gpt-6.1-sol-")
	if !ok {
		return false
	}
	switch suffix {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return true
	default:
		return false
	}
}

// 仅匹配已知旧型号及其日期、推理和 compact 后缀。
func usesLegacyOpenAIMaxEffort(model string) bool {
	id := strings.TrimSuffix(canonicalizeOpenAIModelAliasSpelling(model), "-openai-compact")
	if i := strings.LastIndexByte(id, '-'); i >= 0 && normalizeOpenAIReasoningEffort(id[i+1:]) != "" {
		id = id[:i]
	}
	if n := len(id); n > 11 && id[n-11] == '-' && isCodexDateSuffix(id[n-10:]) {
		id = id[:n-11]
	}
	switch id {
	case "gpt-5", "gpt-5-mini", "gpt-5-nano", "gpt-5-codex", "codex-mini-latest",
		"gpt-5.1", "gpt-5.1-codex", "gpt-5.1-codex-mini",
		"gpt-5.2", "gpt-5.2-codex", "gpt-5.2-pro",
		"gpt-5.3", "gpt-5.3-codex", "gpt-5.3-codex-spark",
		"gpt-5.4", "gpt-5.4-mini", "gpt-5.4-nano", "gpt-5.4-pro", "gpt-5.4-chat-latest",
		"gpt-5.5", "gpt-5.5-pro":
		return true
	default:
		return false
	}
}
