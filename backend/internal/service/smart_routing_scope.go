package service

import "context"

type smartRoutingScopeKey struct{}

// WithSmartRoutingScope 固定本次请求的候选选择，禁止后续传统 fallback 扩大分组范围。
func WithSmartRoutingScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, smartRoutingScopeKey{}, true)
}

func isSmartRoutingScoped(ctx context.Context) bool {
	return IsSmartRoutingScope(ctx)
}

// IsSmartRoutingScope 供缓存适配器限制智能路由的局部等待，不改变普通会话的超时语义。
func IsSmartRoutingScope(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	enabled, _ := ctx.Value(smartRoutingScopeKey{}).(bool)
	return enabled
}

type compositeAccountScopeKey struct{}

// WithCompositeAccountScope 复合 Key 按前缀选组后，账号池始终以当前分组为准。
// 不绑定固定 ID，允许现有的授权回退先选定新的目标分组。
// @project-doc docs/domains/composite_api_keys.md#group_selection
func WithCompositeAccountScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, compositeAccountScopeKey{}, true)
}

// IsAccountGroupScoped 只控制账号归属。是否允许传统分组回退仍由智能路由自己的标记决定。
func IsAccountGroupScoped(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	composite, _ := ctx.Value(compositeAccountScopeKey{}).(bool)
	return composite || IsSmartRoutingScope(ctx)
}
