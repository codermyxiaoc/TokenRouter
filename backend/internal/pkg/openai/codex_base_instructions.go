package openai

import (
	_ "embed"
	"encoding/json"
	"strings"
	"sync"
)

// 仅收录上游 v0.2.29 的指令正文，不导入其模型目录或能力配置。
// GPT-5 和 GPT-6.0 来自 instructions_gpt*.txt，6.1 及以后取自 codex_gpt*.json
// 的 model_messages.instructions_template。6.3 对应 Codex v0.177.3，其余为 v0.172.0。
//
//go:embed codex_base_instructions.json
var codexBaseInstructionsJSON []byte

// 仅在首次启用时解析，解析失败时由调用方继续使用旧版指令。
var codexBaseInstructions = sync.OnceValue(func() map[string]string {
	var templates map[string]string
	if err := json.Unmarshal(codexBaseInstructionsJSON, &templates); err != nil {
		return nil
	}
	return templates
})

// LatestCodexBaseInstructionsForModel 按规范化后的模型名选择新版指令。
// 上游的 6.1 Terra 与 6 Astra、6.2 Sol 与 6.2 Astra 分别逐字节相同。
func LatestCodexBaseInstructionsForModel(model string) string {
	switch {
	case model == "gpt-6", model == "gpt-6.1-terra", strings.HasPrefix(model, "gpt-6-astra-"):
		model = "gpt-6-astra"
	case model == "gpt-6.2-sol":
		model = "gpt-6.2-astra"
	case strings.Contains(model, "codex"):
		return DefaultInstructions
	case strings.HasPrefix(model, "gpt-5.6"):
		model = "gpt-5.6"
	case strings.HasPrefix(model, "gpt-5.2"):
		model = "gpt-5.2"
	case strings.HasPrefix(model, "gpt-5.1"):
		model = "gpt-5.1"
	}
	templates := codexBaseInstructions()
	if instructions := templates[model]; instructions != "" {
		return instructions
	}
	return templates["gpt-5.5"]
}
