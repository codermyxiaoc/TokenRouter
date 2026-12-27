package handler

import (
	"strings"

	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/gin-gonic/gin"
)

// bindRequestedReasoningEffort 在任何策略改写前保存客户端请求的档位。
func bindRequestedReasoningEffort(c *gin.Context, body []byte, model string) {
	if c == nil || c.Request == nil {
		return
	}
	ctx := service.WithRequestedReasoningEffortFromBody(c.Request.Context(), body, strings.TrimSpace(model))
	c.Request = c.Request.WithContext(ctx)
}

// stampOpenAIRequestedReasoningEffort 将请求 context 中的档位写入转发结果。
func stampOpenAIRequestedReasoningEffort(result *service.OpenAIForwardResult, c *gin.Context) {
	if result == nil || result.RequestedReasoningEffort != nil || c == nil || c.Request == nil {
		return
	}
	result.RequestedReasoningEffort = service.RequestedReasoningEffortFromContextForModels(c.Request.Context(), result.UpstreamModel, result.Model)
}

// stampForwardRequestedReasoningEffort 将兼容桥的客户端档位写入转发结果。
func stampForwardRequestedReasoningEffort(result *service.ForwardResult, c *gin.Context) {
	if result == nil || result.RequestedReasoningEffort != nil || c == nil || c.Request == nil {
		return
	}
	result.RequestedReasoningEffort = service.RequestedReasoningEffortFromContextForModels(c.Request.Context(), result.UpstreamModel, result.Model)
}
