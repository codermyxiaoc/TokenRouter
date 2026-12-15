package service

import (
	"context"
	"sync"

	"github.com/TokenFlux/TokenRouter/internal/pkg/ctxkey"
)

// CanUseGatewayFallbackGroup 在每一跳按认证用户和指定订阅复核目标。管理员配置的回退关系本身不授予权限。
// @project-doc docs/domains/gateway_policy_controls.md#gateway_policy_layers
func CanUseGatewayFallbackGroup(key *APIKey, subscription *UserSubscription, target *Group) bool {
	if key == nil || key.SmartRouting || key.User == nil || target == nil || !target.IsActive() ||
		!key.User.CanBindGroup(target.ID, target.IsExclusive) {
		return false
	}
	return APIKeyEffectiveBillingMode(key) != APIKeyBillingModeSubscription || SubscriptionAllowsGroup(subscription, target.ID)
}

type fallbackAccessKey struct{}

// 审核和两种调度器使用同一条已核准的降级链。原 Key、请求头认证身份和计费分组保持不变。
type fallbackAccess struct {
	source int64
	load   func() ([]*Group, error)
}

// WithGatewayFallbackAccess 只为存在降级关系的请求建立惰性解析器。
// 客户端类型要在解析正文后才能确定，真正的 Claude Code 请求不需要查询备用分组。
func WithGatewayFallbackAccess(ctx context.Context, key *APIKey, sub *UserSubscription, lookup func(context.Context, int64) (*Group, error)) context.Context {
	if key == nil || key.Group == nil || !key.Group.ClaudeCodeOnly || key.Group.FallbackGroupID == nil {
		return ctx
	}
	if current, _ := ctx.Value(fallbackAccessKey{}).(*fallbackAccess); current != nil && current.source == key.Group.ID {
		return ctx
	}
	scope := &fallbackAccess{source: key.Group.ID}
	scope.load = sync.OnceValues(func() ([]*Group, error) {
		seen := map[int64]bool{key.Group.ID: true}
		var chain []*Group
		for group := key.Group; group.ClaudeCodeOnly; {
			if lookup == nil || key.SmartRouting || group.FallbackGroupID == nil || *group.FallbackGroupID <= 0 || seen[*group.FallbackGroupID] {
				return nil, ErrClaudeCodeOnly
			}
			id := *group.FallbackGroupID
			seen[id] = true
			next, err := lookup(ctx, id)
			if err != nil || next == nil || next.ID != id || !CanUseGatewayFallbackGroup(key, sub, next) {
				return nil, ErrClaudeCodeOnly
			}
			chain = append(chain, next)
			group = next
		}
		return chain, nil
	})
	return context.WithValue(ctx, fallbackAccessKey{}, scope)
}

// WithGatewayFallbackAccess 从认证时使用的分组仓储读取授权目标，不从用户请求中接受分组标识。
func (s *APIKeyService) WithGatewayFallbackAccess(ctx context.Context, key *APIKey, sub *UserSubscription) context.Context {
	if s == nil || s.groupRepo == nil {
		return WithGatewayFallbackAccess(ctx, key, sub, nil)
	}
	return WithGatewayFallbackAccess(ctx, key, sub, s.groupRepo.GetByIDLite)
}

// GatewayFallbackChain 返回本次确实使用的账号池路径。强制平台和 Claude Code 客户端不会走传统降级。
func GatewayFallbackChain(ctx context.Context, source *int64) ([]*Group, error) {
	if ctx == nil || source == nil || IsClaudeCodeClient(ctx) {
		return nil, nil
	}
	scope, _ := ctx.Value(fallbackAccessKey{}).(*fallbackAccess)
	if scope == nil || scope.source != *source {
		return nil, nil
	}
	if platform, _ := ctx.Value(ctxkey.ForcePlatform).(string); platform != "" {
		return nil, nil
	}
	if isSmartRoutingScoped(ctx) {
		return nil, ErrClaudeCodeOnly
	}
	return scope.load()
}

// 仅无认证身份的内部探测允许直接解析启用的公开组。网关请求必须使用已校验的链。
func allowInternalFallback(ctx context.Context, group *Group) bool {
	return group != nil && group.IsActive() && !group.IsExclusive && ctx.Value(ctxkey.UserID) == nil && ctx.Value(fallbackAccessKey{}) == nil
}
