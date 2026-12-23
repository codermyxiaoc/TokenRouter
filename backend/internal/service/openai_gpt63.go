package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/TokenFlux/TokenRouter/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// GPT-6.3 Astra 的持久推理可由客户端以 disabled 或实验配置开启。
// 账号改写后再次约束最终型号，避免别名遗漏组策略，也避免重复应用普通档位映射。
func limitGPT63Persistent(body []byte, model, maxEffort, overLimit string) ([]byte, error) {
	if !isOpenAIGPT63Model(model) || NormalizeMaxReasoningEffort(maxEffort) == "" {
		return body, nil
	}
	deny := NormalizeMaxReasoningEffortOverLimit(overLimit) == ReasoningEffortOverLimitDeny
	maxEffort = NormalizeMaxReasoningEffort(maxEffort)
	paths := []string{"reasoning.effort", "reasoning_effort", "output_config.effort"}
	_, index := latestResponsesInputEffort(body)
	if index >= 0 {
		paths = append(paths, fmt.Sprintf("input.%d.reasoning.effort", index))
	}
	for _, path := range paths {
		if !strings.EqualFold(strings.TrimSpace(gjson.GetBytes(body, path).Str), "disabled") {
			continue
		}
		if deny {
			return nil, &ReasoningEffortOverLimitError{Requested: "disabled", Max: maxEffort}
		}
		var err error
		body, err = sjson.SetBytes(body, path, maxEffort)
		if err != nil {
			return nil, err
		}
	}
	// 输入数组只处理本轮生效的配置。后续已有明确档位时，不改写早先的历史记录。
	roots := []string{"reasoning"}
	if input := gjson.GetBytes(body, "input"); input.IsArray() {
		current := -1
		input.ForEach(func(k, item gjson.Result) bool {
			if int(k.Int()) >= index && item.Get("type").Str == responsesConfigurationUpdate &&
				item.Get("reasoning.experimental.persistent").IsObject() {
				current = int(k.Int())
			}
			return true
		})
		if current >= 0 {
			roots = append(roots, fmt.Sprintf("input.%d.reasoning", current))
		}
	}
	for _, root := range roots {
		experimental := root + ".experimental"
		if !gjson.GetBytes(body, experimental+".persistent").IsObject() {
			continue
		}
		if deny {
			return nil, &ReasoningEffortOverLimitError{Requested: "persistent", Max: maxEffort}
		}
		var err error
		body, err = sjson.DeleteBytes(body, experimental+".persistent")
		if err != nil {
			return nil, err
		}
		if len(gjson.GetBytes(body, experimental).Map()) == 0 {
			body, err = sjson.DeleteBytes(body, experimental)
			if err != nil {
				return nil, err
			}
		}
		body, err = sjson.SetBytes(body, root+".effort", maxEffort)
		if err != nil {
			return nil, err
		}
	}
	return body, nil
}

// 保留日期快照及用户内容，只移除当前型号不接受的采样选项。
func prepareGPT63Body(ctx context.Context, body []byte, model string) ([]byte, error) {
	if !isOpenAIGPT63Model(model) {
		return body, nil
	}
	if err := validateOpenAIReasoningEffort(body, model); err != nil {
		return nil, err
	}
	if ctx != nil {
		var maxEffort, overLimit string
		if policy, ok := ctx.Value(openAIReasoningEffortPolicyContextKey{}).(openAIReasoningEffortPolicy); ok {
			maxEffort, overLimit = policy.maxEffort, policy.overLimit
		} else if group, ok := ctx.Value(ctxkey.Group).(*Group); ok && group != nil && group.Platform == PlatformOpenAI {
			maxEffort, overLimit = group.MaxReasoningEffort, group.MaxReasoningEffortOverLimit
		}
		var err error
		body, err = limitGPT63Persistent(body, model, maxEffort, overLimit)
		if err != nil {
			return nil, err
		}
	}
	for _, key := range []string{"temperature", "top_p", "top_logprobs", "logprobs"} {
		if gjson.GetBytes(body, key).Exists() {
			var err error
			body, err = sjson.DeleteBytes(body, key)
			if err != nil {
				return nil, err
			}
		}
	}
	// 删除多个不支持的声明时只拼接一次，保留未修改标记的原始数值与编码。
	if items := parseRawJSONView(body).Get("include"); items.IsArray() {
		var kept []string
		removed := false
		items.ForEach(func(_, item gjson.Result) bool {
			if item.String() == "message.output_text.logprobs" {
				removed = true
			} else {
				kept = append(kept, item.Raw)
			}
			return true
		})
		if removed {
			edit, ok := newJSONSpanEdit(items, "["+strings.Join(kept, ",")+"]")
			if !ok {
				return nil, fmt.Errorf("invalid GPT-6.3 include span")
			}
			next, ok := applyJSONSpanEdits(body, []jsonSpanEdit{edit})
			if !ok {
				return nil, fmt.Errorf("invalid GPT-6.3 include edit")
			}
			body = next
		}
	}
	return body, nil
}

// 在协议分流前确定本次实际模型，包括自定义别名、透传和 compact 专用映射。
func prepareGPT63HTTP(ctx context.Context, c *gin.Context, account *Account, body []byte, dispatchModel string, messages bool) ([]byte, error) {
	if account == nil || !account.IsOpenAI() {
		return body, nil
	}
	model := strings.TrimSpace(dispatchModel)
	if model == "" {
		model = gjson.GetBytes(body, "model").String()
	}
	model = resolveOpenAIAccountUpstreamModelForRequest(account, model, c != nil && isOpenAIResponsesCompactPath(c))
	normalized, err := prepareGPT63Body(ctx, body, model)
	if err == nil || c == nil {
		return normalized, err
	}
	status, kind := http.StatusBadRequest, "invalid_request_error"
	var denied *ReasoningEffortOverLimitError
	if errors.As(err, &denied) {
		status, kind = http.StatusForbidden, "permission_error"
		MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
	} else {
		// 本地参数错误必须覆盖此前账号留下的 429/5xx，防止智能路由换组或冷却。
		MarkOpsRequestScopedError(c, kind)
	}
	if messages {
		writeAnthropicError(c, status, kind, err.Error())
	} else {
		writeChatCompletionsError(c, status, kind, err.Error())
	}
	return nil, err
}
