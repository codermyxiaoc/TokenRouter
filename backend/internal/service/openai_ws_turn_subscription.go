package service

import (
	"context"
	"errors"
)

// ResolveWSTurnSubscription 通过认证使用的同一订阅仓储重新选择本轮资金来源。
// 长连接不能使用建连时尚未过期、仍有额度的旧套餐快照。
func (s *APIKeyService) ResolveWSTurnSubscription(ctx context.Context, key *APIKey) (*UserSubscription, error) {
	mode := APIKeyEffectiveBillingMode(key)
	if mode == APIKeyBillingModeBalance {
		return nil, nil
	}
	if s == nil || s.userSubRepo == nil || key == nil || key.User == nil {
		return nil, ErrBillingServiceUnavailable
	}
	var groupID int64
	if key.GroupID != nil {
		groupID = *key.GroupID
	}
	subscriptions := &SubscriptionService{userSubRepo: s.userSubRepo}
	var sub *UserSubscription
	var err error
	var maintain bool
	if mode == APIKeyBillingModeSubscription {
		if key.PreferredSubscriptionID == nil {
			return nil, ErrPreferredSubscriptionInvalid
		}
		sub, err = subscriptions.GetSubscriptionForAPIKey(ctx, key.User.ID, *key.PreferredSubscriptionID)
		if err != nil || !sub.IsEffective() {
			return nil, ErrPreferredSubscriptionInvalid
		}
		if !SubscriptionAllowsGroup(sub, groupID) {
			return nil, ErrPreferredSubscriptionGroup
		}
		maintain, err = subscriptions.ValidateAndCheckLimits(sub, key.Group)
	} else {
		sub, maintain, err = subscriptions.GetUsableSubscription(ctx, key.User.ID, groupID)
		if errors.Is(err, ErrSubscriptionNotFound) {
			// 自动模式没有可用套餐时，交由计费准入检查余额和平台额度。
			return nil, nil
		}
	}
	if err != nil {
		return nil, err
	}
	if maintain {
		// 窗口重置后回读，后续 CheckBillingEligibility 依据真实用量复核。
		return subscriptions.EnsureWindowMaintenance(ctx, sub)
	}
	return sub, nil
}
