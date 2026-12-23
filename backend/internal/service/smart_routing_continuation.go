package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// SmartRoutingContinuationBinding 只包含已验证租户所有权的响应路由，不能由客户端直接指定。
type SmartRoutingContinuationBinding struct {
	GroupID   int64
	AccountID int64
}

// GeminiInteractionStickyKey 保留旧缓存格式，按密钥隔离交互标识并避免明文落库。
func GeminiInteractionStickyKey(apiKeyID int64, interactionID string) string {
	sum := sha256.Sum256([]byte(strconv.FormatInt(apiKeyID, 10) + ":" + strings.TrimSpace(interactionID)))
	return "gemini:interaction:" + hex.EncodeToString(sum[:16])
}

// ResolveSmartRoutingInteraction 在当前密钥仍可访问的 Gemini 分组中查找续接归属。
// @project-doc docs/domains/smart_routing_api_keys.md#request_selection
func (s *SmartRoutingService) ResolveSmartRoutingInteraction(ctx context.Context, key *APIKey, interactionID string) (SmartRoutingContinuationBinding, error) {
	var result SmartRoutingContinuationBinding
	if s == nil || s.gateway == nil || s.gateway.cache == nil {
		return result, errors.New("Gemini interaction cache unavailable")
	}
	if key == nil || key.User == nil || key.ID <= 0 || strings.TrimSpace(interactionID) == "" {
		return result, nil
	}
	hash := GeminiInteractionStickyKey(key.ID, interactionID)
	lookupCtx, cancel := context.WithTimeout(WithSmartRoutingScope(ctx), time.Second)
	defer cancel()
	for _, candidate := range key.CompositeGroups {
		group := candidate.Group
		if group == nil || group.Platform != PlatformGemini || !group.IsActive() || !key.User.CanBindGroup(group.ID, group.IsExclusive) {
			continue
		}
		accountID, err := s.gateway.GetCachedSessionAccountID(lookupCtx, &group.ID, hash)
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil {
			return SmartRoutingContinuationBinding{}, err
		}
		if accountID <= 0 {
			continue
		}
		if result.GroupID != 0 && result.GroupID != group.ID {
			return SmartRoutingContinuationBinding{}, errors.New("ambiguous Gemini interaction ownership")
		}
		result = SmartRoutingContinuationBinding{GroupID: group.ID, AccountID: accountID}
	}
	return result, nil
}

// ResolveSmartRoutingContinuation 在当前已授权候选中查找真实归属，避免无关首组故障阻断后继组的续接。
func (s *SmartRoutingService) ResolveSmartRoutingContinuation(ctx context.Context, key *APIKey, responseID string) (SmartRoutingContinuationBinding, error) {
	var result SmartRoutingContinuationBinding
	if s == nil || s.openAI == nil || key == nil || key.User == nil || strings.TrimSpace(responseID) == "" {
		return result, nil
	}
	// 多候选查询共用总预算，Redis 故障不能把续接预选放大成逐组长等待。
	lookupCtx, cancel := context.WithTimeout(WithSmartRoutingScope(ctx), time.Second)
	defer cancel()
	store := s.openAI.getOpenAIWSStateStore()
	for _, binding := range key.CompositeGroups {
		if err := lookupCtx.Err(); err != nil {
			return SmartRoutingContinuationBinding{}, err
		}
		group := binding.Group
		if group == nil || !group.IsActive() || group.Platform != PlatformOpenAI || !key.User.CanBindGroup(group.ID, group.IsExclusive) {
			continue
		}
		allowed, err := s.openAI.ValidateOpenAIHTTPResponseOwner(lookupCtx, group.ID, responseID, key.User.ID, key.ID)
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil {
			return result, err
		}
		if !allowed {
			continue
		}
		if result.GroupID != 0 && result.GroupID != group.ID {
			return SmartRoutingContinuationBinding{}, errors.New("ambiguous smart routing continuation ownership")
		}
		accountID, err := store.GetResponseAccount(lookupCtx, group.ID, responseID)
		if err != nil {
			return result, err
		}
		if accountID <= 0 {
			return result, errors.New("smart routing continuation account binding unavailable")
		}
		result = SmartRoutingContinuationBinding{GroupID: group.ID, AccountID: accountID}
	}
	return result, nil
}
