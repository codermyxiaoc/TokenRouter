package handler

import (
	"github.com/TokenFlux/TokenRouter/internal/pkg/ctxkey"
	middleware "github.com/TokenFlux/TokenRouter/internal/server/middleware"
	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/gin-gonic/gin"
)

// 原生 Messages 和 count_tokens 共用同一客户端识别结果。强制平台路径不借用降级账号池。
func (h *GatewayHandler) allowsMessagesFallback(c *gin.Context, apiKey *service.APIKey) bool {
	ctx := c.Request.Context()
	forced, _ := ctx.Value(ctxkey.ForcePlatform).(string)
	return apiKey.Group == nil || !apiKey.Group.ClaudeCodeOnly || service.IsClaudeCodeClient(ctx) || forced != "" ||
		h.allowsClaudeCodeCompatibilityFallback(c, apiKey, service.GroupClientProtocolAnthropicMessages)
}

// 保留原 Key 的计费主体。原生 Messages 与兼容桥在审核前验证同一条授权链。
func (h *GatewayHandler) allowsClaudeCodeCompatibilityFallback(c *gin.Context, apiKey *service.APIKey, protocol service.GroupClientProtocol) bool {
	if apiKey == nil || apiKey.SmartRouting || apiKey.Group == nil || apiKey.User == nil || h.gatewayService == nil {
		return false
	}
	subscription, _ := middleware.GetSubscriptionFromContext(c)
	ctx := service.WithGatewayFallbackAccess(c.Request.Context(), apiKey, subscription, h.gatewayService.ResolveGroupByID)
	chain, err := service.GatewayFallbackChain(ctx, apiKey.GroupID)
	if err != nil || len(chain) == 0 {
		return false
	}
	for _, next := range chain {
		if !next.AllowsClientProtocol(protocol) {
			return false
		}
		// Chat/Responses 的兼容桥只实现 Anthropic 与 Antigravity 转发。
		if protocol != service.GroupClientProtocolAnthropicMessages &&
			next.Platform != service.PlatformAnthropic && next.Platform != service.PlatformAntigravity {
			return false
		}
	}
	c.Request = c.Request.WithContext(ctx)
	return true
}
