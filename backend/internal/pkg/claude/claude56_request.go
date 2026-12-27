package claude

import (
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
)

// ValidateClaude56Request 对实际路由到 Opus/Sonnet 5.6 的请求统一校验，不静默替换客户端显式选择。
func ValidateClaude56Request(body []byte, model string) error {
	if Claude56ModelID(model) == "" {
		return nil
	}
	for _, field := range []string{"top_k", "thinking.budget_tokens"} {
		if v := gjson.GetBytes(body, field); v.Exists() && v.Type != gjson.Null {
			return fmt.Errorf("%s does not support %s; omit it", model, field)
		}
	}
	// Claude 5.6 允许单独提供默认采样值，不接受同时指定两个参数。
	temperature, topP := gjson.GetBytes(body, "temperature"), gjson.GetBytes(body, "top_p")
	hasTemperature := temperature.Exists() && temperature.Type != gjson.Null
	hasTopP := topP.Exists() && topP.Type != gjson.Null
	if hasTemperature && (temperature.Type != gjson.Number || temperature.Float() != 1) {
		return fmt.Errorf("%s does not support non-default temperature", model)
	}
	if hasTopP && (topP.Type != gjson.Number || topP.Float() != 0.99) {
		return fmt.Errorf("%s does not support non-default top_p", model)
	}
	if hasTemperature && hasTopP {
		return fmt.Errorf("%s does not allow temperature and top_p together; omit both", model)
	}
	if mode := gjson.GetBytes(body, "thinking.type").Str; mode != "" && mode != "adaptive" {
		return fmt.Errorf("%s requires adaptive thinking", model)
	}
	for _, path := range []string{"output_config.effort", "reasoning.effort", "reasoning_effort"} {
		effort := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, path).Str))
		switch effort {
		case "", "low", "medium", "high", "xhigh", "max":
		default:
			return fmt.Errorf("%s does not support reasoning effort %q", model, effort)
		}
	}
	choice := gjson.GetBytes(body, "tool_choice")
	switch choice.Str {
	case "required", "any", "tool":
		return fmt.Errorf("%s does not support forced tool_choice", model)
	}
	switch choice.Get("type").Str {
	case "tool", "any", "function", "required":
		return fmt.Errorf("%s does not support forced tool_choice", model)
	}
	return nil
}
