package handler

import (
	"context"
	"errors"
	"sync"

	"github.com/TokenFlux/TokenRouter/internal/pkg/ip"
	"github.com/TokenFlux/TokenRouter/internal/service"
	coderws "github.com/coder/websocket"
)

var errOpenAIWSTurnAdmission = errors.New("websocket turn not authorized")

// 一轮只做一次准入。换号重放时沿用该轮已批准的分组、资金来源和计价时刻。
type openAIWSTurnBillingSnapshot struct {
	key          *service.APIKey
	subscription *service.UserSubscription
}

func sameWSTurnID(a, b *int64) bool {
	return a == b || a != nil && b != nil && *a == *b
}

// 标准模式重新确认授权，不能退回建连时的身份、余额或订阅。若管理员改变了付款关系、
// 绑定分组或资金选择，要求重新建连，避免在现有连接里切换到另一份授权。
// @project-doc docs/interfaces/openai_upstream.md#openai_ws_pool_lifecycle
func (h *OpenAIGatewayHandler) admitOpenAIWSTurn(ctx context.Context, conn *service.APIKey, clientIP, platform string) (openAIWSTurnBillingSnapshot, error) {
	deny := func() (openAIWSTurnBillingSnapshot, error) {
		return openAIWSTurnBillingSnapshot{}, service.NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "authorization or billing check failed", errOpenAIWSTurnAdmission)
	}
	if h.apiKeyService == nil || conn == nil || conn.User == nil || conn.Key == "" {
		return deny()
	}
	key, err := h.apiKeyService.GetByKey(ctx, conn.Key)
	if err != nil || key == nil || !key.IsActive() || key.ID != conn.ID || key.UserID != conn.UserID ||
		key.User == nil || !key.User.IsActive() || key.User.ID != conn.User.ID || !sameWSTurnID(key.TeamID, conn.TeamID) ||
		key.IsComposite != conn.IsComposite || key.SmartRouting != conn.SmartRouting ||
		service.APIKeyEffectiveBillingMode(key) != service.APIKeyEffectiveBillingMode(conn) ||
		!sameWSTurnID(key.PreferredSubscriptionID, conn.PreferredSubscriptionID) ||
		h.apiKeyService.CheckAPIKeyQuotaAndExpiry(key) != nil || h.apiKeyService.CheckTeamMemberLimits(key) != nil {
		return deny()
	}
	if len(key.IPWhitelist) > 0 || len(key.IPBlacklist) > 0 {
		if ok, _ := ip.CheckIPRestrictionWithCompiledRules(clientIP, key.CompiledIPWhitelist, key.CompiledIPBlacklist); !ok {
			return deny()
		}
	}
	if conn.GroupID != nil && (key.IsComposite || key.SmartRouting) {
		// 仅恢复已选分组，沿用认证流程选取该分组的用户 RPM 覆盖值。
		var binding *service.APIKeyCompositeGroup
		for i := range key.CompositeGroups {
			if key.CompositeGroups[i].GroupID == *conn.GroupID {
				binding = &key.CompositeGroups[i]
				break
			}
		}
		key, err = h.apiKeyService.SelectCompositeGroupForRequest(ctx, key, binding)
		if err != nil {
			return deny()
		}
	}
	if !sameWSTurnID(key.GroupID, conn.GroupID) {
		return deny()
	}
	if key.GroupID != nil {
		g := key.Group
		if g == nil || conn.Group == nil || g.ID != *key.GroupID || g.Platform != conn.Group.Platform ||
			!g.IsActive() || !key.User.CanBindGroup(g.ID, g.IsExclusive) ||
			(conn.Group.AllowsClientProtocol(service.GroupClientProtocolOpenAIResponses) && !g.AllowsClientProtocol(service.GroupClientProtocolOpenAIResponses)) {
			return deny()
		}
	}
	sub, err := h.apiKeyService.ResolveWSTurnSubscription(ctx, key)
	if err != nil {
		return deny()
	}
	// 智能路由的 RPM 去重范围也以本轮为界，不可复用首帧的计数。
	if key.SmartRouting {
		ctx = service.WithSmartRoutingRPMAdmission(ctx)
	}
	if err := h.billingCacheService.CheckBillingEligibility(ctx, key.User, key, key.Group, sub, platform); err != nil {
		return deny()
	}
	return openAIWSTurnBillingSnapshot{key: key, subscription: sub}, nil
}

// openAIWSTurnAPIKeyLookup 使用现有认证缓存读取后续轮次快照。
type openAIWSTurnAPIKeyLookup interface {
	GetByKey(ctx context.Context, key string) (*service.APIKey, error)
}

// openAIWSTurnBillingAPIKeys 为每轮冻结分组价卡与订阅；保留当前和前一轮，避免异步记账串价。
type openAIWSTurnBillingAPIKeys struct {
	mu   sync.Mutex
	keys map[int]openAIWSTurnBillingSnapshot
}

func (k *openAIWSTurnBillingAPIKeys) set(turn int, snapshot openAIWSTurnBillingSnapshot) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.keys == nil {
		k.keys = make(map[int]openAIWSTurnBillingSnapshot, 2)
	}
	for t := range k.keys {
		if t < turn-1 {
			delete(k.keys, t)
		}
	}
	k.keys[turn] = snapshot
}

func (k *openAIWSTurnBillingAPIKeys) forTurn(turn int, conn openAIWSTurnBillingSnapshot) openAIWSTurnBillingSnapshot {
	k.mu.Lock()
	defer k.mu.Unlock()
	if snapshot, ok := k.keys[turn]; ok {
		return snapshot
	}
	return conn
}

// refreshOpenAIWSTurnBillingAPIKey 只供简易模式更新展示价卡：分组取当前认证
// 快照，其余字段与建连快照共享。不满足采用条件时原样返回建连快照。
func refreshOpenAIWSTurnBillingAPIKey(ctx context.Context, lookup openAIWSTurnAPIKeyLookup, conn *service.APIKey) *service.APIKey {
	if lookup == nil || conn == nil || conn.Key == "" || conn.GroupID == nil || conn.Group == nil || conn.Group.ID != *conn.GroupID {
		return conn
	}
	latest, err := lookup.GetByKey(ctx, conn.Key)
	if err != nil || latest == nil || latest.ID != conn.ID || latest.IsComposite != conn.IsComposite || latest.SmartRouting != conn.SmartRouting {
		return conn
	}
	var group *service.Group
	if conn.IsComposite || conn.SmartRouting {
		// 只能刷新已选中的候选分组，禁止借调价跨组或回退到候选集合外。
		for _, binding := range latest.CompositeGroups {
			if binding.GroupID == *conn.GroupID {
				group = binding.Group
				break
			}
		}
	} else if latest.GroupID != nil && *latest.GroupID == *conn.GroupID {
		group = latest.Group
	}
	if group == nil || group.ID != conn.Group.ID ||
		group.Platform != conn.Group.Platform {
		return conn
	}
	turnKey := *conn
	turnKey.Group = group
	return &turnKey
}
