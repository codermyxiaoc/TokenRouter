package claude

import "strings"

// IsOpus55Model 识别 Opus 5.5 的同型号写法，不将 Opus 5 或其它小版本当作 5.5。
// 供应商路径与版本后缀只用于能力/价格识别，不生成路由 ID 或承诺地域可用性。
func IsOpus55Model(model string) bool {
	return isClaude55Model(model, "opus")
}

// IsSonnet55Model 只识别 Sonnet 5.5 及其明确的供应商、日期和部署写法。
func IsSonnet55Model(model string) bool {
	return isClaude55Model(model, "sonnet")
}

// IsHaiku55Model 识别 Haiku 5.5 的供应商、日期和部署写法。
func IsHaiku55Model(model string) bool {
	return isClaude55Model(model, "haiku")
}

// IsClaude55SignedThinkingModel 标识缺省开启思考、需要回传签名历史的型号。
func IsClaude55SignedThinkingModel(model string) bool {
	return Claude56ModelID(model) != "" || IsOpus55Model(model) || IsSonnet55Model(model) || IsHaiku55Model(model) || IsClaude52Model(model)
}

func isClaude55Model(model, family string) bool {
	id := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndexByte(id, '/'); i >= 0 {
		id = id[i+1:]
	}
	for _, prefix := range []string{"us.", "eu.", "apac.", "jp.", "au.", "us-gov.", "global."} {
		id = strings.TrimPrefix(id, prefix)
	}
	id = strings.TrimPrefix(id, "anthropic.")
	for _, base := range []string{"claude-" + family + "-5-5", "claude-" + family + "-5.5"} {
		if id == base || strings.HasPrefix(id, base+"-") || strings.HasPrefix(id, base+"@") || strings.HasPrefix(id, base+":") {
			return true
		}
	}
	return false
}

// Claude56ModelID 只接受标准型号、已知供应商前缀和标准快照，不能将任意用户别名合并进正式价卡。
func Claude56ModelID(model string) string {
	id := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndexByte(id, '/'); i >= 0 {
		id = id[i+1:]
	}
	// Bedrock 的印度推理配置只在 Sonnet 5.6 使用，不泛化到其他型号。
	if id == "in.anthropic.claude-sonnet-5-6" {
		return "claude-sonnet-5-6"
	}
	for _, prefix := range []string{"us.", "eu.", "apac.", "jp.", "au.", "us-gov.", "global."} {
		id = strings.TrimPrefix(id, prefix)
	}
	id = strings.TrimPrefix(id, "anthropic.")
	id = strings.TrimSuffix(id, "-thinking")
	if len(id) > 9 && (id[len(id)-9] == '-' || id[len(id)-9] == '@') && strings.Trim(id[len(id)-8:], "0123456789") == "" {
		id = id[:len(id)-9]
	}
	switch id {
	case "claude-opus-5-6", "claude-opus-5.6":
		return "claude-opus-5-6"
	case "claude-sonnet-5-6", "claude-sonnet-5.6":
		return "claude-sonnet-5-6"
	}
	return ""
}
