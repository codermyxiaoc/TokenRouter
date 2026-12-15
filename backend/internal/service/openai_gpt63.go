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
	if _, index := latestResponsesInputEffort(body); index >= 0 {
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
	if !gjson.GetBytes(body, "reasoning.experimental.persistent").IsObject() {
		return body, nil
	}
	if deny {
		return nil, &ReasoningEffortOverLimitError{Requested: "persistent", Max: maxEffort}
	}
	body, err := sjson.DeleteBytes(body, "reasoning.experimental.persistent")
	if err != nil {
		return nil, err
	}
	if len(gjson.GetBytes(body, "reasoning.experimental").Map()) == 0 {
		body, err = sjson.DeleteBytes(body, "reasoning.experimental")
		if err != nil {
			return nil, err
		}
	}
	return sjson.SetBytes(body, "reasoning.effort", maxEffort)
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
	items := gjson.GetBytes(body, "include")
	if items.IsArray() {
		values := items.Array()
		for i := len(values) - 1; i >= 0; i-- {
			if values[i].String() == "message.output_text.logprobs" {
				var err error
				body, err = sjson.DeleteBytes(body, fmt.Sprintf("include.%d", i))
				if err != nil {
					return nil, err
				}
			}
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
	}
	if messages {
		writeAnthropicError(c, status, kind, err.Error())
	} else {
		writeChatCompletionsError(c, status, kind, err.Error())
	}
	return nil, err
}
