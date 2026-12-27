package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/TokenFlux/TokenRouter/internal/pkg/gemini"
	"io"
	"log"
	"math"
	mathrand "math/rand"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/TokenFlux/TokenRouter/internal/pkg/antigravity"
	"github.com/TokenFlux/TokenRouter/internal/pkg/ctxkey"
	"github.com/TokenFlux/TokenRouter/internal/pkg/geminicli"
	"github.com/TokenFlux/TokenRouter/internal/pkg/googleapi"
	"github.com/TokenFlux/TokenRouter/internal/pkg/logger"
	"github.com/TokenFlux/TokenRouter/internal/util/responseheaders"
	"github.com/TokenFlux/TokenRouter/internal/util/urlvalidator"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const geminiStickySessionTTL = time.Hour

const (
	// 未注入配置时的同账号重试次数，与 gateway.max_same_account_retries_gemini 默认值一致。
	geminiDefaultSameAccountRetries = 4
	geminiRetryBaseDelay            = 1 * time.Second
	geminiRetryMaxDelay             = 16 * time.Second
)

const geminiAppliedTempPolicyHeader = "X-TokenRouter-Internal-Temp-Policy-Applied"

// Gemini tool calling now requires `thoughtSignature` in parts that include `functionCall`.
// Many clients don't send it; we inject a known dummy signature to satisfy the validator.
// Ref: https://ai.google.dev/gemini-api/docs/thought-signatures
const geminiDummyThoughtSignature = "skip_thought_signature_validator"

// geminiVertexThinkingSignatureMarker 标记 Vertex 账号回给客户端的 thinking 块签名。
// /v1/messages 的请求历史里，任何 Gemini 账号都只回传带这个标记的思考签名：其它账号类型的兼容渲染
// 不输出思考签名，会话中途从 Claude 切过来时历史里的思考签名来自 Anthropic，发给 Gemini 只会换来签名校验失败。
const geminiVertexThinkingSignatureMarker = "vertex-thought-v1:"

// geminiVertexResponseOptions 是 Vertex 账号 /v1/messages 响应（流式与非流式）的渲染选项。
// text part 的签名不回给客户端：只为承载它而输出的空 thinking 块排在文本之后时，
// Claude Code 把最后一个块当作结果，得到空结果。Vertex 只强制校验 functionCall part 的签名。
var geminiVertexResponseOptions = antigravity.ResponseTransformOptions{
	ThinkingSignaturePrefix: geminiVertexThinkingSignatureMarker,
	DropTextSignatures:      true,
}

type GeminiMessagesCompatService struct {
	accountRepo               AccountRepository
	groupRepo                 GroupRepository
	cache                     GatewayCache
	schedulerSnapshot         *SchedulerSnapshotService
	tokenProvider             *GeminiTokenProvider
	rateLimitService          *RateLimitService
	httpUpstream              HTTPUpstream
	antigravityGatewayService *AntigravityGatewayService
	cfg                       *config.Config
	responseHeaderFilter      *responseheaders.CompiledHeaderFilter
	advancedAccountStats      *advancedAccountRuntimeStats
}

func (s *GeminiMessagesCompatService) readUpstreamErrorBody(resp *http.Response) []byte {
	if resp == nil || resp.Body == nil {
		return nil
	}
	limit := gatewayUpstreamErrorBodyReadLimit
	if s != nil && s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody && s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes > int(limit) {
		limit = int64(s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, limit))
	return body
}

func NewGeminiMessagesCompatService(
	accountRepo AccountRepository,
	groupRepo GroupRepository,
	cache GatewayCache,
	schedulerSnapshot *SchedulerSnapshotService,
	tokenProvider *GeminiTokenProvider,
	rateLimitService *RateLimitService,
	httpUpstream HTTPUpstream,
	antigravityGatewayService *AntigravityGatewayService,
	cfg *config.Config,
) *GeminiMessagesCompatService {
	return &GeminiMessagesCompatService{
		accountRepo:               accountRepo,
		groupRepo:                 groupRepo,
		cache:                     cache,
		schedulerSnapshot:         schedulerSnapshot,
		tokenProvider:             tokenProvider,
		rateLimitService:          rateLimitService,
		httpUpstream:              httpUpstream,
		antigravityGatewayService: antigravityGatewayService,
		cfg:                       cfg,
		responseHeaderFilter:      compileResponseHeaderFilter(cfg),
		advancedAccountStats:      newAdvancedAccountRuntimeStats(),
	}
}

// GetTokenProvider returns the token provider for OAuth accounts
func (s *GeminiMessagesCompatService) GetTokenProvider() *GeminiTokenProvider {
	return s.tokenProvider
}

func (s *GeminiMessagesCompatService) SelectAccountForModel(ctx context.Context, groupID *int64, sessionHash string, requestedModel string) (*Account, error) {
	return s.SelectAccountForModelWithExclusions(ctx, groupID, sessionHash, requestedModel, nil)
}

func (s *GeminiMessagesCompatService) SelectAccountForModelWithExclusions(ctx context.Context, groupID *int64, sessionHash string, requestedModel string, excludedIDs map[int64]struct{}) (*Account, error) {
	// 1. 确定目标平台和调度模式
	platform, useMixedScheduling, hasForcePlatform, group, err := s.resolvePlatformAndSchedulingMode(ctx, groupID)
	if err != nil {
		return nil, err
	}
	if group != nil {
		// 后续高级评分必须读取本次解析出的最终分组覆盖，而非再次走可能不同的缓存来源。
		ctx = context.WithValue(ctx, ctxkey.Group, group)
	}

	cacheKey := "gemini:" + sessionHash
	usesAdvancedScheduler := group != nil && group.UsesAdvancedScheduler()
	advancedSettings := s.advancedSchedulerEffectiveSettingsForRequest(ctx, groupID)

	// 2. 尝试粘性会话命中
	// 高级粘性加权会在全部硬过滤后的候选评分中处理缓存绑定，因此不允许旧硬粘性提前返回。
	if !usesAdvancedScheduler || !advancedSettings.stickyWeightedEnabled {
		if account := s.tryStickySessionHit(ctx, groupID, sessionHash, cacheKey, requestedModel, excludedIDs, platform, useMixedScheduling); account != nil {
			return account, nil
		}
	}

	// 3. 查询可调度账号。强制平台只限定平台，不能放宽智能路由或简易模式已限定的分组。
	accounts, err := s.listSchedulableAccountsOnce(ctx, groupID, platform, hasForcePlatform)
	if err != nil {
		return nil, fmt.Errorf("query accounts failed: %w", err)
	}
	if len(accounts) == 0 && groupID != nil && hasForcePlatform && !s.cfg.SimpleModeGroupIsolationEnabled() && !IsAccountGroupScoped(ctx) {
		accounts, err = s.listSchedulableAccountsOnce(ctx, nil, platform, hasForcePlatform)
		if err != nil {
			return nil, fmt.Errorf("query accounts failed: %w", err)
		}
	}

	// 4. 先执行既有硬过滤，再由分组选择基础或高级排序。
	eligible := s.eligibleGeminiAccounts(ctx, accounts, requestedModel, excludedIDs, platform, useMixedScheduling)
	var selected *Account
	if usesAdvancedScheduler {
		selected = s.selectAdvancedGeminiAccount(ctx, groupID, sessionHash, cacheKey, eligible, advancedSettings)
	} else {
		selected = s.selectBestGeminiAccountFromEligible(eligible)
	}

	if selected == nil {
		if err := s.groupModelUnsupportedErrorIfApplicable(ctx, accounts, requestedModel, platform, excludedIDs, useMixedScheduling); err != nil {
			return nil, err
		}
		if requestedModel != "" {
			return nil, fmt.Errorf("no available Gemini accounts supporting model: %s", requestedModel)
		}
		return nil, errors.New("no available Gemini accounts")
	}

	// 5. 设置粘性会话绑定
	if sessionHash != "" {
		_ = s.cache.SetSessionAccountID(ctx, derefGroupID(groupID), cacheKey, selected.ID, geminiStickySessionTTL)
	}

	return s.hydrateSelectedAccount(ctx, groupID, selected)
}

// resolvePlatformAndSchedulingMode 解析目标平台和调度模式。
// 返回：平台名称、是否使用混合调度、是否强制平台、已解析分组、错误。
func (s *GeminiMessagesCompatService) resolvePlatformAndSchedulingMode(ctx context.Context, groupID *int64) (platform string, useMixedScheduling bool, hasForcePlatform bool, group *Group, err error) {
	// 优先检查 context 中的强制平台（/antigravity 路由）
	forcePlatform, hasForcePlatform := ctx.Value(ctxkey.ForcePlatform).(string)
	if hasForcePlatform && forcePlatform != "" {
		if groupID == nil {
			return forcePlatform, false, true, nil, nil
		}
		if ctxGroup, ok := ctx.Value(ctxkey.Group).(*Group); ok && IsGroupContextValid(ctxGroup) && ctxGroup.ID == *groupID {
			return forcePlatform, false, true, ctxGroup, nil
		}
		group, err = s.groupRepo.GetByIDLite(ctx, *groupID)
		if err != nil {
			return "", false, false, nil, fmt.Errorf("get group failed: %w", err)
		}
		return forcePlatform, false, true, group, nil
	}

	if groupID != nil {
		// 根据分组 platform 决定查询哪种账号
		if ctxGroup, ok := ctx.Value(ctxkey.Group).(*Group); ok && IsGroupContextValid(ctxGroup) && ctxGroup.ID == *groupID {
			group = ctxGroup
		} else {
			group, err = s.groupRepo.GetByIDLite(ctx, *groupID)
			if err != nil {
				return "", false, false, nil, fmt.Errorf("get group failed: %w", err)
			}
		}
		// gemini 分组支持混合调度（包含启用了 mixed_scheduling 的 antigravity 账户）
		return group.Platform, group.Platform == PlatformGemini, false, group, nil
	}

	// 无分组时只使用原生 gemini 平台
	return PlatformGemini, true, false, nil, nil
}

// tryStickySessionHit 尝试从粘性会话获取账号。
// 如果命中且账号可用则返回账号；如果账号不可用则清理会话并返回 nil。
//
// tryStickySessionHit attempts to get account from sticky session.
// Returns account if hit and usable; clears session and returns nil if account unavailable.
func (s *GeminiMessagesCompatService) tryStickySessionHit(
	ctx context.Context,
	groupID *int64,
	sessionHash, cacheKey, requestedModel string,
	excludedIDs map[int64]struct{},
	platform string,
	useMixedScheduling bool,
) *Account {
	if sessionHash == "" {
		return nil
	}

	accountID, err := s.cache.GetSessionAccountID(ctx, derefGroupID(groupID), cacheKey)
	if err != nil || accountID <= 0 {
		return nil
	}

	if _, excluded := excludedIDs[accountID]; excluded {
		return nil
	}

	account, err := s.getSchedulableAccount(ctx, accountID)
	if err != nil {
		return nil
	}
	// 智能路由不能复用历史 simple 共享池留下的跨组粘性绑定。
	if IsAccountGroupScoped(ctx) && groupID == nil || (IsAccountGroupScoped(ctx) || s.cfg.SimpleModeGroupIsolationEnabled()) && !openAIStickyAccountMatchesGroup(account, groupID) {
		return nil
	}

	// 检查账号是否需要清理粘性会话
	// Check if sticky session should be cleared
	if shouldClearStickySession(account, requestedModel) {
		_ = s.cache.DeleteSessionAccountID(ctx, derefGroupID(groupID), cacheKey)
		return nil
	}

	// 验证账号是否可用于当前请求
	// Verify account is usable for current request
	if !s.isAccountUsableForRequest(ctx, account, requestedModel, platform, useMixedScheduling) {
		return nil
	}

	// 刷新会话 TTL 并返回账号
	// Refresh session TTL and return account
	_ = s.cache.RefreshSessionTTL(ctx, derefGroupID(groupID), cacheKey, geminiStickySessionTTL)
	return account
}

// isAccountUsableForRequest 检查账号是否可用于当前请求。
// 验证：模型调度、模型支持、平台匹配、速率限制预检。
//
// isAccountUsableForRequest checks if account is usable for current request.
// Validates: model scheduling, model support, platform matching, rate limit precheck.
func (s *GeminiMessagesCompatService) isAccountUsableForRequest(
	ctx context.Context,
	account *Account,
	requestedModel, platform string,
	useMixedScheduling bool,
) bool {
	return s.isAccountUsableForRequestWithPrecheck(ctx, account, requestedModel, platform, useMixedScheduling, nil)
}

func (s *GeminiMessagesCompatService) isAccountUsableForRequestWithPrecheck(
	ctx context.Context,
	account *Account,
	requestedModel, platform string,
	useMixedScheduling bool,
	precheckResult map[int64]bool,
) bool {
	// 检查模型调度能力
	// Check model scheduling capability
	if !account.IsSchedulableForModelWithContext(ctx, requestedModel) {
		return false
	}

	// 检查模型支持
	// Check model support
	if requestedModel != "" && !s.isModelSupportedByAccount(account, requestedModel) {
		return false
	}

	// 检查平台匹配
	// Check platform matching
	if !s.isAccountValidForPlatform(account, platform, useMixedScheduling) {
		return false
	}

	// 速率限制预检
	// Rate limit precheck
	if !s.passesRateLimitPreCheckWithCache(ctx, account, requestedModel, precheckResult) {
		return false
	}

	return true
}

// isAccountValidForPlatform 检查账号是否匹配目标平台。
// 原生平台直接匹配；混合调度模式下 antigravity 需要启用 mixed_scheduling。
//
// isAccountValidForPlatform checks if account matches target platform.
// Native platform matches directly; mixed scheduling mode requires antigravity to enable mixed_scheduling.
func (s *GeminiMessagesCompatService) isAccountValidForPlatform(account *Account, platform string, useMixedScheduling bool) bool {
	if account.Platform == platform {
		return true
	}
	if useMixedScheduling && account.Platform == PlatformAntigravity && account.IsMixedSchedulingEnabled() {
		return true
	}
	return false
}

func (s *GeminiMessagesCompatService) passesRateLimitPreCheckWithCache(ctx context.Context, account *Account, requestedModel string, precheckResult map[int64]bool) bool {
	if s.rateLimitService == nil || requestedModel == "" {
		return true
	}

	if precheckResult != nil {
		if ok, exists := precheckResult[account.ID]; exists {
			return ok
		}
	}

	ok, err := s.rateLimitService.PreCheckUsage(ctx, account, requestedModel)
	if err != nil {
		logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini PreCheck] Account %d precheck error: %v", account.ID, err)
	}
	return ok
}

// eligibleGeminiAccounts 在高级和基础调度器前复用 Gemini 现有的全部硬过滤规则。
func (s *GeminiMessagesCompatService) eligibleGeminiAccounts(
	ctx context.Context,
	accounts []Account,
	requestedModel string,
	excludedIDs map[int64]struct{},
	platform string,
	useMixedScheduling bool,
) []*Account {
	precheckResult := s.buildPreCheckUsageResultMap(ctx, accounts, requestedModel)
	eligible := make([]*Account, 0, len(accounts))

	for i := range accounts {
		acc := &accounts[i]

		// 跳过被排除的账号
		if _, excluded := excludedIDs[acc.ID]; excluded {
			continue
		}

		// 检查账号是否可用于当前请求
		if !s.isAccountUsableForRequestWithPrecheck(ctx, acc, requestedModel, platform, useMixedScheduling, precheckResult) {
			continue
		}
		eligible = append(eligible, acc)
	}

	return eligible
}

func (s *GeminiMessagesCompatService) selectBestGeminiAccountFromEligible(eligible []*Account) *Account {
	var selected *Account
	for _, account := range eligible {
		if account == nil {
			continue
		}
		if selected == nil || s.isBetterGeminiAccount(account, selected) {
			selected = account
		}
	}
	return selected
}

// groupUsesAdvancedScheduler 只让最终分组显式选择高级模式；无分组路径保持基础调度。
func (s *GeminiMessagesCompatService) groupUsesAdvancedScheduler(ctx context.Context, groupID *int64, hasForcePlatform bool) bool {
	if s == nil || groupID == nil || *groupID <= 0 {
		return false
	}
	if group, ok := ctx.Value(ctxkey.Group).(*Group); ok && IsGroupContextValid(group) && group.ID == *groupID {
		return group.UsesAdvancedScheduler()
	}
	if s.schedulerSnapshot != nil {
		if group, err := s.schedulerSnapshot.GetGroupByID(ctx, *groupID); err == nil && group != nil {
			return group.UsesAdvancedScheduler()
		}
	}
	if s.groupRepo == nil {
		return false
	}
	group, err := s.groupRepo.GetByIDLite(ctx, *groupID)
	return err == nil && group != nil && group.UsesAdvancedScheduler()
}

func (s *GeminiMessagesCompatService) advancedSchedulerStats() *advancedAccountRuntimeStats {
	if s == nil {
		return nil
	}
	if s.rateLimitService != nil {
		if stats := s.rateLimitService.AdvancedSchedulerRuntimeStats(); stats != nil {
			return stats
		}
	}
	if s.advancedAccountStats == nil {
		s.advancedAccountStats = newAdvancedAccountRuntimeStats()
	}
	return s.advancedAccountStats
}

// advancedSchedulerEffectiveSettingsForRequest 返回最终分组的高级调度有效配置。
func (s *GeminiMessagesCompatService) advancedSchedulerEffectiveSettingsForRequest(ctx context.Context, groupID *int64) advancedSchedulerEffectiveSettings {
	gateway := &OpenAIGatewayService{cfg: s.cfg, rateLimitService: s.rateLimitService, schedulerSnapshot: s.schedulerSnapshot}
	return gateway.advancedSchedulerEffectiveSettingsForRequest(ctx, groupID)
}

// selectAdvancedGeminiAccount 在 Gemini 已完成硬过滤后复用通用高级评分与 Top-K 选择。
func (s *GeminiMessagesCompatService) selectAdvancedGeminiAccount(
	ctx context.Context,
	groupID *int64,
	sessionHash string,
	cacheKey string,
	eligible []*Account,
	settings advancedSchedulerEffectiveSettings,
) *Account {
	if len(eligible) == 0 {
		return nil
	}
	var stickyAccountID int64
	if sessionHash != "" && s.cache != nil {
		stickyAccountID, _ = s.cache.GetSessionAccountID(ctx, derefGroupID(groupID), cacheKey)
	}
	input := advancedSchedulerSelectionInput{
		GroupID:         groupID,
		SessionHash:     cacheKey,
		StickyAccountID: stickyAccountID,
		StickyWeighted:  settings.stickyWeightedEnabled,
		TopK:            settings.topK,
	}
	candidates, _ := scoreAdvancedSchedulerCandidates(
		eligible,
		nil,
		s.advancedSchedulerStats(),
		settings.weights,
		input,
		time.Now(),
	)
	selectionOrder := buildAdvancedSchedulerSelectionOrder(candidates, input)
	if len(selectionOrder) == 0 {
		return nil
	}
	return selectionOrder[0].account
}

// groupModelUnsupportedErrorIfApplicable 在确认是分组模型限制时返回 typed error。
func (s *GeminiMessagesCompatService) groupModelUnsupportedErrorIfApplicable(ctx context.Context, accounts []Account, requestedModel string, platform string, excludedIDs map[int64]struct{}, useMixedScheduling bool) error {
	requestedModel = strings.TrimSpace(requestedModel)
	if requestedModel == "" || len(accounts) == 0 {
		return nil
	}
	precheckResult := s.buildPreCheckUsageResultMap(ctx, accounts, requestedModel)
	hasRelevantAccount := false
	for i := range accounts {
		acc := &accounts[i]
		if excludedIDs != nil {
			if _, excluded := excludedIDs[acc.ID]; excluded {
				continue
			}
		}
		if !acc.IsSchedulable() || !s.isAccountValidForPlatform(acc, platform, useMixedScheduling) || !s.passesRateLimitPreCheckWithCache(ctx, acc, requestedModel, precheckResult) {
			continue
		}
		hasRelevantAccount = true
		if s.isModelSupportedByAccount(acc, requestedModel) {
			return nil
		}
	}
	if !hasRelevantAccount {
		return nil
	}
	return newGroupModelUnsupportedError(platform, requestedModel, accounts)
}

func (s *GeminiMessagesCompatService) buildPreCheckUsageResultMap(ctx context.Context, accounts []Account, requestedModel string) map[int64]bool {
	if s.rateLimitService == nil || requestedModel == "" || len(accounts) == 0 {
		return nil
	}

	candidates := make([]*Account, 0, len(accounts))
	for i := range accounts {
		candidates = append(candidates, &accounts[i])
	}

	result, err := s.rateLimitService.PreCheckUsageBatch(ctx, candidates, requestedModel)
	if err != nil {
		logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini PreCheckBatch] failed: %v", err)
	}
	return result
}

// isBetterGeminiAccount 判断 candidate 是否比 current 更优。
// 规则：优先级更高（数值更小）优先；同优先级时，未使用过的优先（OAuth > 非 OAuth），其次是最久未使用的。
//
// isBetterGeminiAccount checks if candidate is better than current.
// Rules: higher priority (lower value) wins; same priority: never used (OAuth > non-OAuth) > least recently used.
func (s *GeminiMessagesCompatService) isBetterGeminiAccount(candidate, current *Account) bool {
	// 优先级更高（数值更小）
	if candidate.Priority < current.Priority {
		return true
	}
	if candidate.Priority > current.Priority {
		return false
	}

	// 同优先级，比较最后使用时间
	switch {
	case candidate.LastUsedAt == nil && current.LastUsedAt != nil:
		// candidate 从未使用，优先
		return true
	case candidate.LastUsedAt != nil && current.LastUsedAt == nil:
		// current 从未使用，保持
		return false
	case candidate.LastUsedAt == nil && current.LastUsedAt == nil:
		// 都未使用，优先选择 OAuth 账号（更兼容 Code Assist 流程）
		return candidate.Type == AccountTypeOAuth && current.Type != AccountTypeOAuth
	default:
		// 都使用过，选择最久未使用的
		return candidate.LastUsedAt.Before(*current.LastUsedAt)
	}
}

// isModelSupportedByAccount 根据账户平台检查模型支持
func (s *GeminiMessagesCompatService) isModelSupportedByAccount(account *Account, requestedModel string) bool {
	if account.Platform == PlatformAntigravity {
		if strings.TrimSpace(requestedModel) == "" {
			return true
		}
		return mapAntigravityModel(account, requestedModel) != ""
	}
	return account.IsModelSupported(requestedModel)
}

// GetAntigravityGatewayService 返回 AntigravityGatewayService
func (s *GeminiMessagesCompatService) GetAntigravityGatewayService() *AntigravityGatewayService {
	return s.antigravityGatewayService
}

func (s *GeminiMessagesCompatService) getSchedulableAccount(ctx context.Context, accountID int64) (*Account, error) {
	if s.schedulerSnapshot != nil {
		return s.schedulerSnapshot.GetAccount(ctx, accountID)
	}
	return s.accountRepo.GetByID(ctx, accountID)
}

func (s *GeminiMessagesCompatService) hydrateSelectedAccount(ctx context.Context, groupID *int64, account *Account) (*Account, error) {
	// 复查最终账号所属分组，避免粘性会话或旧快照越过分组边界。
	if account != nil && s.schedulerSnapshot == nil && (s.cfg.SimpleModeGroupIsolationEnabled() || IsAccountGroupScoped(ctx)) && !openAIStickyAccountMatchesGroup(account, groupID) {
		return nil, ErrNoAvailableAccounts
	}
	if account == nil || s.schedulerSnapshot == nil {
		return account, nil
	}
	hydrated, err := s.schedulerSnapshot.GetAccount(ctx, account.ID)
	if err != nil {
		return nil, err
	}
	if hydrated == nil {
		return nil, fmt.Errorf("selected gemini account %d not found during hydration", account.ID)
	}
	if (s.cfg.SimpleModeGroupIsolationEnabled() || IsAccountGroupScoped(ctx)) && !openAIStickyAccountMatchesGroup(hydrated, groupID) {
		return nil, ErrNoAvailableAccounts
	}
	return hydrated, nil
}

func (s *GeminiMessagesCompatService) listSchedulableAccountsOnce(ctx context.Context, groupID *int64, platform string, hasForcePlatform bool) ([]Account, error) {
	if s.schedulerSnapshot != nil {
		accounts, _, err := s.schedulerSnapshot.ListSchedulableAccounts(ctx, groupID, platform, hasForcePlatform)
		return accounts, err
	}

	useMixedScheduling := platform == PlatformGemini && !hasForcePlatform
	queryPlatforms := []string{platform}
	if useMixedScheduling {
		queryPlatforms = []string{platform, PlatformAntigravity}
	}

	if groupID != nil {
		return s.accountRepo.ListSchedulableByGroupIDAndPlatforms(ctx, *groupID, queryPlatforms)
	}
	if s.cfg.UsesSharedSimpleModePool() && !IsAccountGroupScoped(ctx) {
		return s.accountRepo.ListSchedulableByPlatforms(ctx, queryPlatforms)
	}
	return s.accountRepo.ListSchedulableUngroupedByPlatforms(ctx, queryPlatforms)
}

func (s *GeminiMessagesCompatService) validateUpstreamBaseURL(raw string) (string, error) {
	if s.cfg != nil && !s.cfg.Security.URLAllowlist.Enabled {
		normalized, err := urlvalidator.ValidateURLFormat(raw, s.cfg.Security.URLAllowlist.AllowInsecureHTTP)
		if err != nil {
			return "", fmt.Errorf("invalid base_url: %w", err)
		}
		return normalized, nil
	}
	normalized, err := urlvalidator.ValidateHTTPSURL(raw, urlvalidator.ValidationOptions{
		AllowedHosts:     s.cfg.Security.URLAllowlist.UpstreamHosts,
		RequireAllowlist: true,
		AllowPrivate:     s.cfg.Security.URLAllowlist.AllowPrivateHosts,
	})
	if err != nil {
		return "", fmt.Errorf("invalid base_url: %w", err)
	}
	return normalized, nil
}

// HasAntigravityAccounts 检查是否有可用的 antigravity 账户
func (s *GeminiMessagesCompatService) HasAntigravityAccounts(ctx context.Context, groupID *int64) (bool, error) {
	accounts, err := s.listSchedulableAccountsOnce(ctx, groupID, PlatformAntigravity, false)
	if err != nil {
		return false, err
	}
	return len(accounts) > 0, nil
}

// SelectAccountForAIStudioEndpoints selects an account that is likely to succeed against
// generativelanguage.googleapis.com (e.g. GET /v1beta/models).
//
// Preference order:
// 1) API key accounts (AI Studio)
// 2) OAuth accounts without project_id (AI Studio OAuth)
// 3) OAuth accounts explicitly marked as ai_studio
// 4) Any remaining Gemini accounts (fallback)
// SelectAccountForAIStudioEndpoints 保留旧内部调用名，使用统一模型接口选号。
func (s *GeminiMessagesCompatService) SelectAccountForAIStudioEndpoints(ctx context.Context, groupID *int64) (*Account, error) {
	return s.SelectAccountForModelsEndpoints(ctx, groupID)
}

// resolveAdvancedSchedulerGroup 为不经过普通模型选择的 Gemini 入口补齐最终分组。
func (s *GeminiMessagesCompatService) resolveAdvancedSchedulerGroup(ctx context.Context, groupID *int64) (*Group, bool) {
	if s == nil || groupID == nil || *groupID <= 0 {
		return nil, false
	}
	if group, ok := ctx.Value(ctxkey.Group).(*Group); ok && IsGroupContextValid(group) && group.ID == *groupID {
		return group, true
	}
	if s.schedulerSnapshot != nil {
		if group, err := s.schedulerSnapshot.GetGroupByID(ctx, *groupID); err == nil && group != nil {
			return group, true
		}
	}
	if s.groupRepo == nil {
		return nil, false
	}
	group, err := s.groupRepo.GetByIDLite(ctx, *groupID)
	return group, err == nil && group != nil
}

func (s *GeminiMessagesCompatService) Forward(ctx context.Context, c *gin.Context, account *Account, body []byte) (*ForwardResult, error) {
	beginUpstreamResponseModelObservation(c)
	beginGeminiImageOutputObservation(c)
	startTime := time.Now()

	var req struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("parse request: %w", err)
	}
	if strings.TrimSpace(req.Model) == "" {
		return nil, fmt.Errorf("missing model")
	}

	originalModel := req.Model
	// 所有 Gemini 账号类型都执行账号模型映射，OAuth 也必须与调度和可见模型解析保持一致。
	mappedModel := resolveAccountMappedModelForForward(account, req.Model)

	renderWithAntigravity := account.IsVertexServiceAccount()
	geminiReq, err := convertClaudeMessagesToGeminiRequest(body, mappedModel, true)
	if err != nil {
		return nil, s.writeClaudeError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
	}
	if geminiImageGenerationDenied(c, geminiReq, originalModel, mappedModel) {
		return nil, s.writeClaudeError(c, http.StatusBadRequest, "invalid_request_error", ImageGenerationPermissionMessage())
	}
	var imagePolicyErr error
	ctx, imagePolicyErr = prepareGeminiImageAttempt(ctx, c, s.imageCooldownStore(), account, geminiReq, mappedModel, originalModel)
	if imagePolicyErr != nil {
		return nil, imagePolicyErr
	}
	geminiReq = ensureGeminiFunctionCallThoughtSignatures(geminiReq)
	includeThoughts := (req.Stream || renderWithAntigravity) && claudeRequestEnablesThinking(body)
	geminiReq = applyGeminiCompatThinkingConfig(geminiReq, body, mappedModel, includeThoughts)
	originalClaudeBody := body

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	var requestIDHeader string
	var buildReq func(ctx context.Context) (*http.Request, string, error)
	useUpstreamStream := req.Stream
	if account.Type == AccountTypeOAuth && !req.Stream && strings.TrimSpace(account.GetCredential("project_id")) != "" {
		// Code Assist's non-streaming generateContent may return no content; use streaming upstream and aggregate.
		useUpstreamStream = true
	}

	switch account.Type {
	case AccountTypeAPIKey:
		buildReq = func(ctx context.Context) (*http.Request, string, error) {
			apiKey := account.GetCredential("api_key")
			if strings.TrimSpace(apiKey) == "" {
				return nil, "", errors.New("gemini api_key not configured")
			}

			baseURL := account.GetGeminiBaseURL(geminicli.AIStudioBaseURL)
			normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
			if err != nil {
				return nil, "", err
			}

			action := "generateContent"
			if req.Stream {
				action = "streamGenerateContent"
			}
			fullURL, err := buildGeminiAIStudioModelActionURL(normalizedBaseURL, mappedModel, action, req.Stream)
			if err != nil {
				return nil, "", err
			}

			restGeminiReq := normalizeGeminiRequestForAIStudio(geminiReq)
			upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(restGeminiReq))
			if err != nil {
				return nil, "", err
			}
			upstreamReq.Header.Set("Content-Type", "application/json")
			upstreamReq.Header.Set("x-goog-api-key", apiKey)
			return upstreamReq, "x-request-id", nil
		}
		requestIDHeader = "x-request-id"

	case AccountTypeOAuth:
		buildReq = func(ctx context.Context) (*http.Request, string, error) {
			if s.tokenProvider == nil {
				return nil, "", errors.New("gemini token provider not configured")
			}
			accessToken, err := s.tokenProvider.GetAccessToken(ctx, account)
			if err != nil {
				return nil, "", err
			}

			projectID := strings.TrimSpace(account.GetCredential("project_id"))

			action := "generateContent"
			if useUpstreamStream {
				action = "streamGenerateContent"
			}

			// Two modes for OAuth:
			// 1. With project_id -> Code Assist API (wrapped request)
			// 2. Without project_id -> AI Studio API (direct OAuth, like API key but with Bearer token)
			if projectID != "" {
				// Mode 1: Code Assist API
				baseURL, err := s.validateUpstreamBaseURL(geminicli.GeminiCliBaseURL)
				if err != nil {
					return nil, "", err
				}
				fullURL := fmt.Sprintf("%s/v1internal:%s", strings.TrimRight(baseURL, "/"), action)
				if useUpstreamStream {
					fullURL += "?alt=sse"
				}

				wrapped := map[string]any{
					"model":   mappedModel,
					"project": projectID,
				}
				var inner any
				if err := json.Unmarshal(geminiReq, &inner); err != nil {
					return nil, "", fmt.Errorf("failed to parse gemini request: %w", err)
				}
				wrapped["request"] = inner
				wrappedBytes, _ := json.Marshal(wrapped)

				upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(wrappedBytes))
				if err != nil {
					return nil, "", err
				}
				upstreamReq.Header.Set("Content-Type", "application/json")
				upstreamReq.Header.Set("Authorization", "Bearer "+accessToken)
				upstreamReq.Header.Set("User-Agent", geminicli.GeminiCLIUserAgent)
				return upstreamReq, "x-request-id", nil
			} else {
				// Mode 2: AI Studio API with OAuth (like API key mode, but using Bearer token)
				baseURL := account.GetGeminiBaseURL(geminicli.AIStudioBaseURL)
				normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
				if err != nil {
					return nil, "", err
				}

				fullURL, err := buildGeminiAIStudioModelActionURL(normalizedBaseURL, mappedModel, action, useUpstreamStream)
				if err != nil {
					return nil, "", err
				}

				restGeminiReq := normalizeGeminiRequestForAIStudio(geminiReq)
				upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(restGeminiReq))
				if err != nil {
					return nil, "", err
				}
				upstreamReq.Header.Set("Content-Type", "application/json")
				upstreamReq.Header.Set("Authorization", "Bearer "+accessToken)
				return upstreamReq, "x-request-id", nil
			}
		}
		requestIDHeader = "x-request-id"

	case AccountTypeServiceAccount:
		buildReq = func(ctx context.Context) (*http.Request, string, error) {
			action := "generateContent"
			if req.Stream {
				action = "streamGenerateContent"
			}
			fullURL, err := buildVertexGeminiAccountURL(account, mappedModel, action, req.Stream, "")
			if err != nil {
				return nil, "", err
			}

			restGeminiReq := normalizeGeminiRequestForAIStudio(geminiReq)
			upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(restGeminiReq))
			if err != nil {
				return nil, "", err
			}
			upstreamReq.Header.Set("Content-Type", "application/json")
			if err := setVertexGeminiAuth(ctx, upstreamReq, account, s.tokenProvider); err != nil {
				return nil, "", err
			}
			return upstreamReq, "x-request-id", nil
		}
		requestIDHeader = "x-request-id"

	default:
		return nil, fmt.Errorf("unsupported account type: %s", account.Type)
	}

	var resp *http.Response
	// checkedPolicy 是循环内对当前 resp 的错误策略检查结果，未检查时为 nil。
	var checkedPolicy *ErrorPolicyResult
	signatureRetryStage := 0
	maxAttempts := s.geminiMaxAttemptsPerAccount()
	// 签名降级重发不占用同号重试次数：每进入一个降级阶段，循环上限随之顺延一次。
	for attempt := 1; attempt <= maxAttempts+signatureRetryStage; attempt++ {
		checkedPolicy = nil
		upstreamReq, idHeader, err := buildReq(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			if failoverErr := s.handleVertexServiceAccountNotFound(ctx, c, account, err); failoverErr != nil {
				return nil, failoverErr
			}
			// Local build error: don't retry.
			if strings.Contains(err.Error(), "missing project_id") {
				return nil, s.writeClaudeError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
			}
			return nil, s.writeClaudeError(c, http.StatusBadGateway, "upstream_error", err.Error())
		}
		requestIDHeader = idHeader

		resp, err = doGeminiImageAwareRequest(ctx, s.httpUpstream, upstreamReq, proxyURL, account, s.cache, mappedModel, GeminiImageAttemptOperation(geminiReq))
		if err != nil {
			return nil, s.handleUpstreamTransportError(ctx, c, account, err)
		}

		// Special-case: signature/thought_signature validation errors are not transient, but may be fixed by
		// downgrading Claude thinking/tool history to plain text (conservative two-stage retry).
		if resp.StatusCode == http.StatusBadRequest && signatureRetryStage < 2 {
			respBody := s.readUpstreamErrorBody(resp)
			_ = resp.Body.Close()

			if isGeminiSignatureRelatedError(respBody) {
				upstreamReqID := resp.Header.Get(requestIDHeader)
				if upstreamReqID == "" {
					upstreamReqID = resp.Header.Get("x-goog-request-id")
				}
				upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
				upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
				upstreamDetail := ""
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
					if maxBytes <= 0 {
						maxBytes = 2048
					}
					upstreamDetail = truncateString(string(respBody), maxBytes)
				}
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  upstreamReqID,
					Kind:               "signature_error",
					Message:            upstreamMsg,
					Detail:             upstreamDetail,
				})

				var strippedClaudeBody []byte
				stageName := ""
				// 历史思考只删除，不降级成用户可见正文。
				retrySourceBody := dropClaudeHistoryThinkingBlocks(originalClaudeBody)
				switch signatureRetryStage {
				case 0:
					// Stage 1: disable thinking + thinking->text
					strippedClaudeBody = FilterThinkingBlocksForRetry(retrySourceBody, originalModel)
					stageName = "thinking-only"
					signatureRetryStage = 1
				default:
					// Stage 2: additionally downgrade tool_use/tool_result blocks to text
					strippedClaudeBody = FilterSignatureSensitiveBlocksForRetry(retrySourceBody, originalModel)
					stageName = "thinking+tools"
					signatureRetryStage = 2
				}
				retryGeminiReq, txErr := convertClaudeMessagesToGeminiRequest(strippedClaudeBody, mappedModel, true)
				if txErr == nil {
					logger.LegacyPrintf("service.gemini_messages_compat", "Gemini account %d: detected signature-related 400, retrying with downgraded Claude blocks (%s)", account.ID, stageName)
					geminiReq = applyGeminiCompatThinkingConfig(retryGeminiReq, originalClaudeBody, mappedModel, includeThoughts)
					if err := sleepGeminiBackoff(ctx, 1); err != nil {
						return nil, err
					}
					continue
				}
			}

			// Restore body for downstream error handling.
			resp = &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     resp.Header.Clone(),
				Body:       io.NopCloser(bytes.NewReader(respBody)),
			}
			break
		}

		// 错误策略优先：匹配则跳过重试直接处理。
		checked, rebuilt := s.checkErrorPolicyInLoop(ctx, account, resp, mappedModel)
		resp = rebuilt
		checkedPolicy = checked
		if checked != nil && *checked != ErrorPolicyNone {
			break
		}

		if resp.StatusCode >= 400 && !ImageAttemptHasPolicy(ctx) && s.shouldRetryGeminiUpstreamError(account, resp.StatusCode) {
			respBody := s.readUpstreamErrorBody(resp)
			_ = resp.Body.Close()
			// Don't treat insufficient-scope as transient.
			if resp.StatusCode == 403 && isGeminiInsufficientScope(resp.Header, respBody) {
				resp = &http.Response{
					StatusCode: resp.StatusCode,
					Header:     resp.Header.Clone(),
					Body:       io.NopCloser(bytes.NewReader(respBody)),
				}
				break
			}
			if resp.StatusCode == 429 {
				// 提前处理账号级429，使并发请求避开已确认限流账号。
				s.handleGeminiUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody)
			}
			retryAttempt := attempt - signatureRetryStage
			if retryAttempt < maxAttempts {
				upstreamReqID := resp.Header.Get(requestIDHeader)
				if upstreamReqID == "" {
					upstreamReqID = resp.Header.Get("x-goog-request-id")
				}
				upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
				upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
				upstreamDetail := ""
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
					if maxBytes <= 0 {
						maxBytes = 2048
					}
					upstreamDetail = truncateString(string(respBody), maxBytes)
				}
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  upstreamReqID,
					Kind:               "retry",
					Message:            upstreamMsg,
					Detail:             upstreamDetail,
				})

				logger.LegacyPrintf("service.gemini_messages_compat", "Gemini account %d: upstream status %d, retry %d/%d", account.ID, resp.StatusCode, retryAttempt, maxAttempts)
				if err := sleepGeminiBackoff(ctx, retryAttempt); err != nil {
					return nil, err
				}
				continue
			}
			// Final attempt: surface the upstream error body (mapped below) instead of a generic retry error.
			resp = &http.Response{
				StatusCode: resp.StatusCode,
				Header:     resp.Header.Clone(),
				Body:       io.NopCloser(bytes.NewReader(respBody)),
			}
			break
		}

		break
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		respBody := s.readUpstreamErrorBody(resp)
		decision := s.applyGeminiUpstreamErrorPolicy(ctx, account, resp.StatusCode, resp.Header, respBody, mappedModel, checkedPolicy)
		upstreamReqID := resp.Header.Get(requestIDHeader)
		if upstreamReqID == "" {
			upstreamReqID = resp.Header.Get("x-goog-request-id")
		}
		if decision.Policy == ErrorPolicyCustomSkipped || decision.Policy == ErrorPolicyPoolBypassed {
			if failoverErr := s.skippedErrorPolicyFailoverError(c, account, resp.StatusCode, respBody, upstreamReqID); failoverErr != nil {
				return nil, failoverErr
			}
			if decision.Policy == ErrorPolicyCustomSkipped {
				return nil, s.writeGeminiCustomCodeSkippedError(c, account, resp.StatusCode, upstreamReqID, respBody, func() {
					_ = s.writeClaudeError(c, http.StatusInternalServerError, "api_error", geminiCustomCodeSkippedClientMessage)
				})
			}
			return nil, s.writeGeminiMappedError(c, account, resp.StatusCode, upstreamReqID, respBody)
		}
		if decision.ShouldReturnGenericError() {
			genericBody := []byte(`{"error":{"message":"Upstream gateway error"}}`)
			return nil, s.writeGeminiMappedError(c, account, http.StatusInternalServerError, upstreamReqID, genericBody)
		}
		msg400 := strings.ToLower(strings.TrimSpace(extractUpstreamErrorMessage(respBody)))
		googleConfigError := resp.StatusCode == http.StatusBadRequest && isGoogleProjectConfigError(msg400)
		defaultFailover := googleConfigError || isUpstreamModelNotFoundError(resp.StatusCode, respBody) || s.shouldFailoverGeminiUpstreamError(resp.StatusCode)
		if decision.ShouldFailover(account, resp.StatusCode, defaultFailover) {
			upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
			upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
			upstreamDetail := ""
			if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
				maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
				if maxBytes <= 0 {
					maxBytes = 2048
				}
				upstreamDetail = truncateString(string(respBody), maxBytes)
			}
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
				Platform:           account.Platform,
				AccountID:          account.ID,
				AccountName:        account.Name,
				UpstreamStatusCode: resp.StatusCode,
				UpstreamRequestID:  upstreamReqID,
				Kind:               "failover",
				Message:            upstreamMsg,
				Detail:             upstreamDetail,
				Reason:             upstreamModelNotFoundEventReason(resp.StatusCode, respBody),
			})
			if googleConfigError {
				log.Printf("[Gemini] status=400 google_config_error failover=true upstream_message=%q account=%d", upstreamMsg, account.ID)
			}
			return nil, &UpstreamFailoverError{
				StatusCode:             resp.StatusCode,
				ResponseBody:           respBody,
				RetryableOnSameAccount: decision.RetryableOnSameAccount(account, resp.StatusCode),
			}
		}
		return nil, s.writeGeminiMappedError(c, account, resp.StatusCode, upstreamReqID, respBody)
	}

	requestID := resp.Header.Get(requestIDHeader)
	if requestID == "" {
		requestID = resp.Header.Get("x-goog-request-id")
	}
	if requestID != "" {
		c.Header("x-request-id", requestID)
	}

	if err := s.prepareGeminiResponseFailover(ctx, c, account, resp, mappedModel, requestID, useUpstreamStream, geminiReq); err != nil {
		return nil, err
	}
	var usage *ClaudeUsage
	var firstTokenMs *int
	clientDisconnect := false
	streamFinished := false
	if req.Stream {
		var streamRes *geminiStreamResult
		if renderWithAntigravity {
			streamRes, err = s.handleStreamingResponseWithAntigravity(c, resp, startTime, originalModel)
		} else {
			streamRes, err = s.handleStreamingResponse(c, resp, startTime, originalModel)
		}
		if err != nil {
			return nil, err
		}
		usage = streamRes.usage
		firstTokenMs = streamRes.firstTokenMs
		clientDisconnect = streamRes.clientDisconnect
		streamFinished = streamRes.finished
	} else {
		if useUpstreamStream {
			collected, usageObj, _, err := collectGeminiSSEObserved(resp.Body, true, func(raw []byte) {
				observeGeminiResponseModel(c, raw)
			})
			if err != nil {
				return nil, s.writeClaudeError(c, http.StatusBadGateway, "upstream_error", "Failed to read upstream stream")
			}
			collectedBytes, _ := json.Marshal(collected)
			observeGeminiImageOutputs(c, collectedBytes)
			claudeResp, usageObj2 := convertGeminiToClaudeMessage(collected, originalModel, collectedBytes, false)
			if body, err := json.Marshal(claudeResp); err == nil {
				c.Data(http.StatusOK, "application/json; charset=utf-8", body)
			} else {
				c.JSON(http.StatusOK, claudeResp)
			}
			usage = usageObj2
			if usageObj != nil && (usageObj.InputTokens > 0 || usageObj.OutputTokens > 0) {
				usage = usageObj
			}
		} else {
			usage, err = s.handleNonStreamingResponse(c, resp, originalModel, renderWithAntigravity)
			if err != nil {
				return nil, err
			}
		}
	}

	// 图片生成计费
	imageInputSize := s.extractImageInputSize(body)
	imageSize := normalizeOpenAIImageSizeTier(imageInputSize)
	imageCount := resolveGeminiImageCount(c, originalModel, mappedModel)
	// 客户端在收到结束分片前断开时只计已送达的图片：Claude 兼容流不向客户端转发图片。
	if clientDisconnect && !streamFinished {
		imageCount = 0
	}

	return &ForwardResult{
		RequestID:                 requestID,
		UpstreamHeaders:           resp.Header,
		Usage:                     *usage,
		Model:                     originalModel,
		UpstreamModel:             mappedModel,
		UpstreamResponseModel:     observedUpstreamResponseModel(c),
		Stream:                    req.Stream,
		Duration:                  time.Since(startTime),
		FirstTokenMs:              firstTokenMs,
		ReasoningEffort:           extractGeminiReasoningEffortFromBody(geminiReq), // 按最终发送的思考档位结算，签名降级重试同样适用。
		ClientDisconnect:          clientDisconnect,
		ImageCount:                imageCount,
		geminiImageOutputObserved: observedGeminiImageOutputs(c) > 0,
		ImageSize:                 imageSize,
		ImageInputSize:            imageInputSize,
		// Vertex 多区域端点按 1.1 倍计价，只作用于默认模型价。
		UpstreamPriceMultiplier: VertexUpstreamPriceMultiplier(account, mappedModel, ""),
	}, nil
}

func isGeminiSignatureRelatedError(respBody []byte) bool {
	msg := strings.ToLower(strings.TrimSpace(extractAntigravityErrorMessage(respBody)))
	if msg == "" {
		msg = strings.ToLower(string(respBody))
	}
	return strings.Contains(msg, "thought_signature") || strings.Contains(msg, "signature")
}

func (s *GeminiMessagesCompatService) ForwardNative(ctx context.Context, c *gin.Context, account *Account, originalModel string, action string, stream bool, body []byte) (*ForwardResult, error) {
	beginUpstreamResponseModelObservation(c)
	beginGeminiImageOutputObservation(c)
	startTime := time.Now()

	if strings.TrimSpace(originalModel) == "" {
		return nil, s.writeGoogleError(c, http.StatusBadRequest, "Missing model in URL")
	}
	if strings.TrimSpace(action) == "" {
		return nil, s.writeGoogleError(c, http.StatusBadRequest, "Missing action in URL")
	}
	if len(body) == 0 {
		return nil, s.writeGoogleError(c, http.StatusBadRequest, "Request body is empty")
	}

	// 过滤掉 parts 为空的消息（Gemini API 不接受空 parts）
	if filteredBody, err := filterEmptyPartsFromGeminiRequest(body); err == nil {
		body = filteredBody
	}

	switch action {
	case "generateContent", "streamGenerateContent", "countTokens":
		// ok
	default:
		return nil, s.writeGoogleError(c, http.StatusNotFound, "Unsupported action: "+action)
	}

	// 渠道映射后的模型进入账号后统一解析为最终上游模型，不按凭据类型跳过。
	mappedModel := resolveAccountMappedModelForForward(account, originalModel)
	if action != "countTokens" && geminiImageGenerationDenied(c, body, originalModel, mappedModel) {
		return nil, s.writeGoogleError(c, http.StatusBadRequest, ImageGenerationPermissionMessage())
	}
	if action != "countTokens" {
		var imagePolicyErr error
		ctx, imagePolicyErr = prepareGeminiImageAttempt(ctx, c, s.imageCooldownStore(), account, body, mappedModel, originalModel)
		if imagePolicyErr != nil {
			return nil, imagePolicyErr
		}
	}

	// 部分 Gemini 上游要求工具调用始终带签名。
	// Claude 目标不接受 Gemini 的占位思考签名。
	if !isClaudeAnthropicModel(mappedModel) {
		body = ensureGeminiFunctionCallThoughtSignatures(body)
	}

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	useUpstreamStream := stream
	upstreamAction := action
	if account.Type == AccountTypeOAuth && !stream && action == "generateContent" && strings.TrimSpace(account.GetCredential("project_id")) != "" {
		// Code Assist's non-streaming generateContent may return no content; use streaming upstream and aggregate.
		useUpstreamStream = true
		upstreamAction = "streamGenerateContent"
	}
	forceAIStudio := action == "countTokens"

	var requestIDHeader string
	var buildReq func(ctx context.Context) (*http.Request, string, error)
	// cachedContentLocation 是 Vertex 账号请求引用的显式缓存所在区域，未引用时为空。
	var cachedContentLocation string

	switch account.Type {
	case AccountTypeAPIKey:
		buildReq = func(ctx context.Context) (*http.Request, string, error) {
			apiKey := account.GetCredential("api_key")
			if strings.TrimSpace(apiKey) == "" {
				return nil, "", errors.New("gemini api_key not configured")
			}

			baseURL := account.GetGeminiBaseURL(geminicli.AIStudioBaseURL)
			normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
			if err != nil {
				return nil, "", err
			}

			fullURL, err := buildGeminiAIStudioModelActionURL(normalizedBaseURL, mappedModel, upstreamAction, useUpstreamStream)
			if err != nil {
				return nil, "", err
			}

			upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(body))
			if err != nil {
				return nil, "", err
			}
			upstreamReq.Header.Set("Content-Type", "application/json")
			upstreamReq.Header.Set("x-goog-api-key", apiKey)
			return upstreamReq, "x-request-id", nil
		}
		requestIDHeader = "x-request-id"

	case AccountTypeOAuth:
		buildReq = func(ctx context.Context) (*http.Request, string, error) {
			if s.tokenProvider == nil {
				return nil, "", errors.New("gemini token provider not configured")
			}
			accessToken, err := s.tokenProvider.GetAccessToken(ctx, account)
			if err != nil {
				return nil, "", err
			}

			projectID := strings.TrimSpace(account.GetCredential("project_id"))

			// Two modes for OAuth:
			// 1. With project_id -> Code Assist API (wrapped request)
			// 2. Without project_id -> AI Studio API (direct OAuth, like API key but with Bearer token)
			if projectID != "" && !forceAIStudio {
				// Mode 1: Code Assist API
				baseURL, err := s.validateUpstreamBaseURL(geminicli.GeminiCliBaseURL)
				if err != nil {
					return nil, "", err
				}
				fullURL := fmt.Sprintf("%s/v1internal:%s", strings.TrimRight(baseURL, "/"), upstreamAction)
				if useUpstreamStream {
					fullURL += "?alt=sse"
				}

				wrapped := map[string]any{
					"model":   mappedModel,
					"project": projectID,
				}
				var inner any
				if err := json.Unmarshal(body, &inner); err != nil {
					return nil, "", fmt.Errorf("failed to parse gemini request: %w", err)
				}
				wrapped["request"] = inner
				wrappedBytes, _ := json.Marshal(wrapped)

				upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(wrappedBytes))
				if err != nil {
					return nil, "", err
				}
				upstreamReq.Header.Set("Content-Type", "application/json")
				upstreamReq.Header.Set("Authorization", "Bearer "+accessToken)
				upstreamReq.Header.Set("User-Agent", geminicli.GeminiCLIUserAgent)
				return upstreamReq, "x-request-id", nil
			} else {
				// Mode 2: AI Studio API with OAuth (like API key mode, but using Bearer token)
				baseURL := account.GetGeminiBaseURL(geminicli.AIStudioBaseURL)
				normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
				if err != nil {
					return nil, "", err
				}

				fullURL, err := buildGeminiAIStudioModelActionURL(normalizedBaseURL, mappedModel, upstreamAction, useUpstreamStream)
				if err != nil {
					return nil, "", err
				}

				upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(body))
				if err != nil {
					return nil, "", err
				}
				upstreamReq.Header.Set("Content-Type", "application/json")
				upstreamReq.Header.Set("Authorization", "Bearer "+accessToken)
				return upstreamReq, "x-request-id", nil
			}
		}
		requestIDHeader = "x-request-id"

	case AccountTypeServiceAccount:
		cachedContentLocation = geminiCachedContentLocationInBody(body)
		buildReq = func(ctx context.Context) (*http.Request, string, error) {
			fullURL, err := buildVertexGeminiAccountURL(account, mappedModel, upstreamAction, useUpstreamStream, cachedContentLocation)
			if err != nil {
				return nil, "", err
			}

			upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(body))
			if err != nil {
				return nil, "", err
			}
			upstreamReq.Header.Set("Content-Type", "application/json")
			if err := setVertexGeminiAuth(ctx, upstreamReq, account, s.tokenProvider); err != nil {
				return nil, "", err
			}
			return upstreamReq, "x-request-id", nil
		}
		requestIDHeader = "x-request-id"

	default:
		return nil, s.writeGoogleError(c, http.StatusBadGateway, "Unsupported account type: "+account.Type)
	}

	var resp *http.Response
	// checkedPolicy 是循环内对当前 resp 的错误策略检查结果，未检查时为 nil。
	var checkedPolicy *ErrorPolicyResult
	maxAttempts := s.geminiMaxAttemptsPerAccount()
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		checkedPolicy = nil
		upstreamReq, idHeader, err := buildReq(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			if failoverErr := s.handleVertexServiceAccountNotFound(ctx, c, account, err); failoverErr != nil {
				return nil, failoverErr
			}
			// Local build error: don't retry.
			if strings.Contains(err.Error(), "missing project_id") {
				return nil, s.writeGoogleError(c, http.StatusBadRequest, err.Error())
			}
			return nil, s.writeGoogleError(c, http.StatusBadGateway, err.Error())
		}
		requestIDHeader = idHeader

		resp, err = doGeminiImageAwareRequest(ctx, s.httpUpstream, upstreamReq, proxyURL, account, s.cache, mappedModel, GeminiImageAttemptOperation(body))
		if err != nil {
			transportErr := s.handleUpstreamTransportError(ctx, c, account, err)
			// 仅上游传输失败允许本地计数估算，客户端取消不转为成功。
			var failoverErr *UpstreamFailoverError
			if action == "countTokens" && errors.As(transportErr, &failoverErr) {
				estimated := estimateGeminiCountTokens(body)
				c.JSON(http.StatusOK, map[string]any{"totalTokens": estimated})
				return &ForwardResult{
					RequestID:     "",
					Usage:         ClaudeUsage{},
					Model:         originalModel,
					UpstreamModel: mappedModel,
					Stream:        false,
					Duration:      time.Since(startTime),
					FirstTokenMs:  nil,
				}, nil
			}
			return nil, transportErr
		}

		// 引用缓存不存在、上游网关持有缓存的账号不可用先于错误策略识别：错误策略会写临时不可调度，
		// 重试与换号也无法恢复。
		if passthrough, rebuilt := s.cachedContentPassthroughInLoop(ctx, account, resp); passthrough {
			resp = rebuilt
			break
		} else {
			resp = rebuilt
		}

		// 错误策略优先：匹配则跳过重试直接处理。
		checked, rebuilt := s.checkErrorPolicyInLoop(ctx, account, resp, mappedModel)
		resp = rebuilt
		checkedPolicy = checked
		if checked != nil && *checked != ErrorPolicyNone {
			break
		}

		if resp.StatusCode >= 400 && !ImageAttemptHasPolicy(ctx) && s.shouldRetryGeminiUpstreamError(account, resp.StatusCode) {
			respBody := s.readUpstreamErrorBody(resp)
			_ = resp.Body.Close()
			// Don't treat insufficient-scope as transient.
			if resp.StatusCode == 403 && isGeminiInsufficientScope(resp.Header, respBody) {
				resp = &http.Response{
					StatusCode: resp.StatusCode,
					Header:     resp.Header.Clone(),
					Body:       io.NopCloser(bytes.NewReader(respBody)),
				}
				break
			}
			if resp.StatusCode == 429 {
				s.handleGeminiUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody)
			}
			if attempt < maxAttempts {
				upstreamReqID := resp.Header.Get(requestIDHeader)
				if upstreamReqID == "" {
					upstreamReqID = resp.Header.Get("x-goog-request-id")
				}
				upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
				upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
				upstreamDetail := ""
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
					if maxBytes <= 0 {
						maxBytes = 2048
					}
					upstreamDetail = truncateString(string(respBody), maxBytes)
				}
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  upstreamReqID,
					Kind:               "retry",
					Message:            upstreamMsg,
					Detail:             upstreamDetail,
				})

				logger.LegacyPrintf("service.gemini_messages_compat", "Gemini account %d: upstream status %d, retry %d/%d", account.ID, resp.StatusCode, attempt, maxAttempts)
				if err := sleepGeminiBackoff(ctx, attempt); err != nil {
					return nil, err
				}
				continue
			}
			if action == "countTokens" {
				estimated := estimateGeminiCountTokens(body)
				c.JSON(http.StatusOK, map[string]any{"totalTokens": estimated})
				return &ForwardResult{
					RequestID:     "",
					Usage:         ClaudeUsage{},
					Model:         originalModel,
					UpstreamModel: mappedModel,
					Stream:        false,
					Duration:      time.Since(startTime),
					FirstTokenMs:  nil,
				}, nil
			}
			// Final attempt: surface the upstream error body (passed through below) instead of a generic retry error.
			resp = &http.Response{
				StatusCode: resp.StatusCode,
				Header:     resp.Header.Clone(),
				Body:       io.NopCloser(bytes.NewReader(respBody)),
			}
			break
		}

		break
	}
	defer func() { _ = resp.Body.Close() }()

	requestID := resp.Header.Get(requestIDHeader)
	if requestID == "" {
		requestID = resp.Header.Get("x-goog-request-id")
	}
	if requestID != "" {
		c.Header("x-request-id", requestID)
	}

	isOAuth := account.Type == AccountTypeOAuth

	if resp.StatusCode >= 400 {
		respBody := s.readUpstreamErrorBody(resp)
		// 引用缓存不存在是请求问题：统一返回 403，不改账号状态、不换号。
		if isGeminiCachedContentNotFound(resp.StatusCode, respBody) {
			return nil, s.writeGeminiCachedContentNotFound(c, account, resp, respBody, requestID, isOAuth)
		}
		// 上游网关的限流 / 不可用只针对其持有缓存的账号：不改本账号状态，按池模式配置同账号重试，用尽后透传。
		if isGeminiBoundCacheUpstreamPassthrough(ctx, account, resp.StatusCode) {
			return nil, s.boundCacheUpstreamPassthroughError(c, account, resp.StatusCode, respBody, requestID)
		}
		// Best-effort fallback for OAuth tokens missing AI Studio scopes when calling countTokens.
		// This avoids Gemini SDKs failing hard during preflight token counting.
		// Checked before error policy so it always works regardless of custom error codes.
		if action == "countTokens" && isOAuth && isGeminiInsufficientScope(resp.Header, respBody) {
			estimated := estimateGeminiCountTokens(body)
			c.JSON(http.StatusOK, map[string]any{"totalTokens": estimated})
			return &ForwardResult{
				RequestID:       requestID,
				UpstreamHeaders: resp.Header,
				Usage:           ClaudeUsage{},
				Model:           originalModel,
				UpstreamModel:   mappedModel,
				Stream:          false,
				Duration:        time.Since(startTime),
				FirstTokenMs:    nil,
			}, nil
		}

		return nil, s.nativeUpstreamError(ctx, c, account, resp, respBody, mappedModel, requestID, checkedPolicy, isOAuth)
	}

	if action != "countTokens" {
		if err := s.prepareGeminiResponseFailover(ctx, c, account, resp, mappedModel, requestID, useUpstreamStream, body); err != nil {
			return nil, err
		}
	}
	var usage *ClaudeUsage
	var firstTokenMs *int
	clientDisconnect := false
	streamFinished := false
	var groundingQueries geminiGroundingQueries
	var observeGrounding func([]byte)
	if action != "countTokens" && account.Platform == PlatformGemini &&
		configuredGeminiGroundingPrice(getAPIKeyFromContext(c)) != nil {
		observeGrounding = groundingQueries.observe
	}

	if stream {
		streamRes, err := s.handleNativeStreamingResponse(c, resp, startTime, isOAuth, account, requestID, observeGrounding)
		if err != nil {
			return nil, err
		}
		usage = streamRes.usage
		firstTokenMs = streamRes.firstTokenMs
		clientDisconnect = streamRes.clientDisconnect
		streamFinished = streamRes.finished
	} else {
		if useUpstreamStream {
			var best geminiResponseSignal
			collected, usageObj, stats, err := collectGeminiSSEObserved(resp.Body, isOAuth, func(raw []byte) {
				if observeGrounding != nil {
					observeGrounding(raw)
				}
				observeGeminiResponseModel(c, raw)
				if sig, ok := detectGeminiResponseSignal(raw); ok && sig.Kind > best.Kind {
					best = sig
				}
			})
			if err != nil {
				// 聚合读失败不能抹掉此前已观测的上游信号；未读到信号时不制造空响应错误。
				if best.Kind != geminiSignalNone {
					s.finalizeGeminiSSESignal(c, account, false, requestID, best, stats.dataEvents > 0, stats.fallback)
				}
				return nil, s.writeGoogleError(c, http.StatusBadGateway, "Failed to read upstream stream")
			}
			s.finalizeGeminiSSESignal(c, account, false, requestID, best, stats.dataEvents > 0, stats.fallback)
			b, _ := json.Marshal(collected)
			observeGeminiImageOutputs(c, b)
			c.Data(http.StatusOK, "application/json", b)
			usage = usageObj
		} else {
			usageResp, err := s.handleNativeNonStreamingResponse(c, resp, isOAuth, account, requestID, observeGrounding)
			if err != nil {
				return nil, err
			}
			usage = usageResp
		}
	}

	if usage == nil {
		usage = &ClaudeUsage{}
	}

	// 图片生成计费
	imageInputSize := s.extractImageInputSize(body)
	imageSize := normalizeOpenAIImageSizeTier(imageInputSize)
	imageCount := resolveGeminiImageCount(c, originalModel, mappedModel)
	// 客户端在收到结束分片前断开时只计已送达的图片。
	if clientDisconnect && !streamFinished {
		imageCount = observedGeminiImageOutputs(c)
	}

	// 仅向明确设置正价的原生 Gemini 分组收取单次响应内去重的 Google 搜索费用。
	responseModel := observedUpstreamResponseModel(c)
	queryCount := len(groundingQueries)
	if queryCount > 0 && (imageCount > 0 || upstreamResponseModelObserverFromContext(c).Conflict() || !geminiPerQueryGrounding(firstNonEmptyString(responseModel, mappedModel))) {
		queryCount = 0
	}
	return &ForwardResult{
		RequestID:                 requestID,
		UpstreamHeaders:           resp.Header,
		Usage:                     *usage,
		Model:                     originalModel,
		UpstreamModel:             mappedModel,
		UpstreamResponseModel:     responseModel,
		geminiGroundingQueryCount: queryCount,
		Stream:                    stream,
		ReasoningEffort:           extractGeminiReasoningEffortFromBody(body),
		Duration:                  time.Since(startTime),
		FirstTokenMs:              firstTokenMs,
		ClientDisconnect:          clientDisconnect,
		ImageCount:                imageCount,
		geminiImageOutputObserved: observedGeminiImageOutputs(c) > 0,
		ImageSize:                 imageSize,
		ImageInputSize:            imageInputSize,
		// 引用显式缓存时按缓存所在区域判断是否走多区域端点。
		UpstreamPriceMultiplier: VertexUpstreamPriceMultiplier(account, mappedModel, cachedContentLocation),
	}, nil
}

// checkErrorPolicyInLoop 对每个错误响应只执行一次显式策略；返回结果供最终处理复用。
func (s *GeminiMessagesCompatService) checkErrorPolicyInLoop(ctx context.Context, account *Account, resp *http.Response, mappedModel string) (*ErrorPolicyResult, *http.Response) {
	if resp.StatusCode < 400 || s.rateLimitService == nil {
		return nil, resp
	}
	body := s.readUpstreamErrorBody(resp)
	_ = resp.Body.Close()
	rebuilt := &http.Response{StatusCode: resp.StatusCode, Header: resp.Header.Clone(), Body: io.NopCloser(bytes.NewReader(body))}
	if isGeminiClientInvalidRequestError(resp.StatusCode, body) {
		return nil, rebuilt
	}
	policy := s.rateLimitService.ApplyExplicitErrorPolicy(ctx, account, resp.StatusCode, body, mappedModel)
	return &policy, rebuilt
}

// cachedContentPassthroughInLoop 判断上游响应是否跳过同号重试与错误策略直接处理：引用缓存不存在，
// 或绑定缓存的请求在上游网关账号上收到的 429 / 5xx。读取过的响应体以内存副本重建。
func (s *GeminiMessagesCompatService) cachedContentPassthroughInLoop(ctx context.Context, account *Account, resp *http.Response) (passthrough bool, rebuilt *http.Response) {
	if isGeminiBoundCacheUpstreamPassthrough(ctx, account, resp.StatusCode) {
		return true, resp
	}
	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound:
	default:
		return false, resp
	}
	body := s.readUpstreamErrorBody(resp)
	_ = resp.Body.Close()
	rebuilt = &http.Response{
		StatusCode: resp.StatusCode,
		Header:     resp.Header.Clone(),
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
	return isGeminiCachedContentNotFound(resp.StatusCode, body), rebuilt
}

func (s *GeminiMessagesCompatService) shouldRetryGeminiUpstreamError(account *Account, statusCode int) bool {
	switch statusCode {
	case 429, 500, 502, 503, 504, 529:
		return true
	case 403:
		// GeminiCli OAuth occasionally returns 403 transiently (activation/quota propagation); allow retry.
		if account == nil || account.Type != AccountTypeOAuth {
			return false
		}
		oauthType := strings.ToLower(strings.TrimSpace(account.GetCredential("oauth_type")))
		if oauthType == "" && strings.TrimSpace(account.GetCredential("project_id")) != "" {
			// Legacy/implicit Code Assist OAuth accounts.
			oauthType = "code_assist"
		}
		return oauthType == "code_assist"
	default:
		return false
	}
}

func (s *GeminiMessagesCompatService) shouldFailoverGeminiUpstreamError(statusCode int) bool {
	switch statusCode {
	case 401, 403, 429, 529:
		return true
	default:
		return statusCode >= 500
	}
}

// skippedErrorPolicyFailoverError 处理 ErrorPolicySkipped：跳过账号状态写入不等于跳过换号。
// 可切换的状态码返回 UpstreamFailoverError；池模式仅对配置的状态允许同账号重试。
func (s *GeminiMessagesCompatService) skippedErrorPolicyFailoverError(c *gin.Context, account *Account, statusCode int, respBody []byte, upstreamRequestID string) *UpstreamFailoverError {
	modelMissing := isUpstreamModelNotFoundError(statusCode, respBody)
	if !modelMissing && !s.shouldFailoverGeminiUpstreamError(statusCode) {
		return nil
	}
	upstreamMsg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(respBody)))
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: statusCode,
		UpstreamRequestID:  upstreamRequestID,
		Kind:               "failover",
		Message:            upstreamMsg,
		Reason:             upstreamModelNotFoundEventReason(statusCode, respBody),
		Detail:             s.upstreamErrorDetail(respBody),
	})
	return &UpstreamFailoverError{
		StatusCode:             statusCode,
		ResponseBody:           respBody,
		RetryableOnSameAccount: !modelMissing && account.IsPoolMode() && account.IsPoolModeRetryableStatus(statusCode),
	}
}

const geminiCustomCodeSkippedClientMessage = "Upstream gateway error"

// upstreamErrorDetail 按配置截断上游错误体，用于运维日志。
// boundCacheUpstreamPassthroughError 构造绑定显式缓存的请求在上游网关账号上收到 429/5xx 时的失败转移错误。
// 缓存只存在于该账号，处理器不换号；池模式账号对 pool_mode_retry_status_codes 内的状态码按 pool_mode_retry_count
// 同账号重试，用尽或不可重试时原样回写上游响应。故障在上游网关持有缓存的账号上，与本账号健康无关，
// 因此可重试的错误标为请求级瞬时故障，重试用尽也不临时封禁本账号；每次可重试的失败登记一条 retry 事件。
// 同号重试不换号，不会触发显式缓存的强制计费。同步上游 Sub2API a20741237。
func (s *GeminiMessagesCompatService) boundCacheUpstreamPassthroughError(c *gin.Context, account *Account, statusCode int, respBody []byte, upstreamRequestID string) *UpstreamFailoverError {
	retryable := account.IsPoolMode() && account.IsPoolModeRetryableStatus(statusCode)
	if retryable {
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			Platform:           account.Platform,
			AccountID:          account.ID,
			AccountName:        account.Name,
			UpstreamStatusCode: statusCode,
			UpstreamRequestID:  upstreamRequestID,
			Kind:               "retry",
			Message:            sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(respBody))),
			Detail:             s.upstreamErrorDetail(respBody),
		})
	}
	return &UpstreamFailoverError{
		StatusCode:               statusCode,
		ResponseBody:             respBody,
		BoundUpstreamPassthrough: true,
		RetryableOnSameAccount:   retryable,
		RequestScopedTransient:   retryable,
	}
}

func (s *GeminiMessagesCompatService) upstreamErrorDetail(body []byte) string {
	if s == nil || s.cfg == nil || !s.cfg.Gateway.LogUpstreamErrorBody {
		return ""
	}
	maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
	if maxBytes <= 0 {
		maxBytes = 2048
	}
	return truncateString(string(body), maxBytes)
}

// writeGeminiCustomCodeSkippedError 对自定义错误码未命中的请求隐藏上游细节并返回 500。
func (s *GeminiMessagesCompatService) writeGeminiCustomCodeSkippedError(c *gin.Context, account *Account, upstreamStatus int, upstreamRequestID string, body []byte, write func()) error {
	upstreamMsg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(body)))
	upstreamDetail := s.upstreamErrorDetail(body)
	setOpsUpstreamError(c, upstreamStatus, upstreamMsg, upstreamDetail)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: upstreamStatus,
		UpstreamRequestID:  upstreamRequestID,
		Kind:               "http_error",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})
	write()
	if upstreamMsg == "" {
		return fmt.Errorf("gemini upstream error: %d (not in custom error codes)", upstreamStatus)
	}
	return fmt.Errorf("gemini upstream error: %d (not in custom error codes) message=%s", upstreamStatus, upstreamMsg)
}

// writeGeminiNativeUpstreamError 按原始状态码和响应体透传不可切换的 Gemini 错误。
func (s *GeminiMessagesCompatService) writeGeminiNativeUpstreamError(c *gin.Context, account *Account, resp *http.Response, respBody []byte, requestID string, isOAuth bool) error {
	if isGeminiClientInvalidRequestError(resp.StatusCode, respBody) {
		MarkOpsRequestScopedError(c, "invalid_request_error")
	}
	respBody = unwrapIfNeeded(isOAuth, respBody)
	upstreamMsg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(respBody)))
	upstreamDetail := s.upstreamErrorDetail(respBody)
	setOpsUpstreamError(c, resp.StatusCode, upstreamMsg, upstreamDetail)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: resp.StatusCode,
		UpstreamRequestID:  requestID,
		Kind:               "http_error",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}
	MarkResponseCommitted(c)
	c.Data(resp.StatusCode, contentType, respBody)
	if upstreamMsg == "" {
		return fmt.Errorf("gemini upstream error: %d", resp.StatusCode)
	}
	return fmt.Errorf("gemini upstream error: %d message=%s", resp.StatusCode, upstreamMsg)
}

// writeGeminiCachedContentNotFound 记录上游原始错误，并向客户端统一返回缓存不存在的 403：
// 各上游的响应形态不同，且 Vertex 的文案含上游缓存资源 ID。失败由请求引用的缓存决定，ops 按客户端请求错误统计。
func (s *GeminiMessagesCompatService) writeGeminiCachedContentNotFound(c *gin.Context, account *Account, resp *http.Response, respBody []byte, requestID string, isOAuth bool) error {
	respBody = unwrapIfNeeded(isOAuth, respBody)
	upstreamMsg := s.recordGeminiNativeUpstreamError(c, account, resp.StatusCode, respBody, requestID)
	MarkOpsRequestScopedError(c, "permission_error")
	MarkResponseCommitted(c)
	c.Data(http.StatusForbidden, "application/json", []byte(GeminiCachedContentNotFoundResponse))
	return fmt.Errorf("gemini upstream error: %d message=%s", resp.StatusCode, upstreamMsg)
}

// recordGeminiNativeUpstreamError 把上游错误响应登记到 ops 上下文，返回脱敏后的上游错误文案。
func (s *GeminiMessagesCompatService) recordGeminiNativeUpstreamError(c *gin.Context, account *Account, statusCode int, respBody []byte, requestID string) string {
	upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
	upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
	upstreamDetail := s.upstreamErrorDetail(respBody)
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini] native upstream error %d: %s", statusCode, truncateForLog(respBody, s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes))
	}
	setOpsUpstreamError(c, statusCode, upstreamMsg, upstreamDetail)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: statusCode,
		UpstreamRequestID:  requestID,
		Kind:               "http_error",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})
	return upstreamMsg
}

// geminiMaxAttemptsPerAccount 返回可重试上游错误在单个账号上的最大请求次数（首次请求 + 同账号重试）。
// @project-doc docs/interfaces/gemini_upstream.md#gemini_same_account_retries
func (s *GeminiMessagesCompatService) geminiMaxAttemptsPerAccount() int {
	if s == nil || s.cfg == nil {
		return geminiDefaultSameAccountRetries + 1
	}
	return s.cfg.Gateway.MaxSameAccountRetriesGemini + 1
}

func sleepGeminiBackoff(ctx context.Context, attempt int) error {
	delay := geminiRetryBaseDelay * time.Duration(1<<uint(attempt-1))
	if delay > geminiRetryMaxDelay {
		delay = geminiRetryMaxDelay
	}

	// +/- 20% jitter
	r := mathrand.New(mathrand.NewSource(time.Now().UnixNano()))
	jitter := time.Duration(float64(delay) * 0.2 * (r.Float64()*2 - 1))
	sleepFor := delay + jitter
	if sleepFor < 0 {
		sleepFor = 0
	}
	// 退避期间响应客户端取消，避免已断开的请求继续占用账号。
	timer := time.NewTimer(sleepFor)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

var (
	sensitiveQueryParamRegex = regexp.MustCompile(`(?i)([?&](?:key|client_secret|access_token|refresh_token)=)[^&"\s]+`)
	// 供应商可能在诊断消息中回显临时参考图地址；路径中的票据与查询凭据一样必须遮罩。
	videoReferenceTicketRegex = regexp.MustCompile(`(/api/v1/video-references/)[a-fA-F0-9]{64}([^a-fA-F0-9]|$)`)
	retryInRegex              = regexp.MustCompile(`Please retry in ([0-9.]+)s`)
	geminiSubsecondRetryRE    = regexp.MustCompile(`Please retry in ([0-9.]+(?:ms|us|µs|μs|ns))[.,]?(?:\s|$)`)
)

func sanitizeUpstreamErrorMessage(msg string) string {
	if msg == "" {
		return msg
	}
	msg = sensitiveQueryParamRegex.ReplaceAllString(msg, `$1***`)
	return videoReferenceTicketRegex.ReplaceAllString(msg, `${1}[redacted]${2}`)
}

func (s *GeminiMessagesCompatService) writeGeminiMappedError(c *gin.Context, account *Account, upstreamStatus int, upstreamRequestID string, body []byte) error {
	if isGeminiClientInvalidRequestError(upstreamStatus, body) {
		MarkOpsRequestScopedError(c, "invalid_request_error")
	}
	MarkResponseCommitted(c)
	upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(body))
	upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
	upstreamDetail := ""
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		upstreamDetail = truncateString(string(body), maxBytes)
	}
	setOpsUpstreamError(c, upstreamStatus, upstreamMsg, upstreamDetail)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: upstreamStatus,
		UpstreamRequestID:  upstreamRequestID,
		Kind:               "http_error",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})

	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini] upstream error %d: %s", upstreamStatus, truncateForLog(body, s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes))
	}

	if status, errType, errMsg, matched := applyErrorPassthroughRule(
		c,
		PlatformGemini,
		upstreamStatus,
		body,
		http.StatusBadGateway,
		"upstream_error",
		"Upstream request failed",
	); matched {
		c.JSON(status, gin.H{
			"type":  "error",
			"error": gin.H{"type": errType, "message": errMsg},
		})
		if upstreamMsg == "" {
			upstreamMsg = errMsg
		}
		if upstreamMsg == "" {
			return fmt.Errorf("upstream error: %d (passthrough rule matched)", upstreamStatus)
		}
		return fmt.Errorf("upstream error: %d (passthrough rule matched) message=%s", upstreamStatus, upstreamMsg)
	}

	var statusCode int
	var errType, errMsg string

	if mapped := mapGeminiErrorBodyToClaudeError(body); mapped != nil {
		errType = mapped.Type
		if mapped.Message != "" {
			errMsg = mapped.Message
		}
		if mapped.StatusCode > 0 {
			statusCode = mapped.StatusCode
		}
	}

	switch upstreamStatus {
	case 400:
		if statusCode == 0 {
			statusCode = http.StatusBadRequest
		}
		if errType == "" {
			errType = "invalid_request_error"
		}
		if errMsg == "" {
			if upstreamMsg != "" {
				errMsg = upstreamMsg
			} else {
				errMsg = "Invalid request"
			}
		}
	case 401:
		if statusCode == 0 {
			statusCode = http.StatusBadGateway
		}
		if errType == "" {
			errType = "authentication_error"
		}
		if errMsg == "" {
			errMsg = "Upstream authentication failed, please contact administrator"
		}
	case 403:
		if statusCode == 0 {
			statusCode = http.StatusBadGateway
		}
		if errType == "" {
			errType = "permission_error"
		}
		if errMsg == "" {
			errMsg = "Upstream access forbidden, please contact administrator"
		}
	case 404:
		if statusCode == 0 {
			statusCode = http.StatusNotFound
		}
		if errType == "" {
			errType = "not_found_error"
		}
		if errMsg == "" {
			errMsg = "Resource not found"
		}
	case 429:
		if statusCode == 0 {
			statusCode = http.StatusTooManyRequests
		}
		if errType == "" {
			errType = "rate_limit_error"
		}
		if errMsg == "" {
			errMsg = "Upstream rate limit exceeded, please retry later"
		}
	case 529:
		if statusCode == 0 {
			statusCode = http.StatusServiceUnavailable
		}
		if errType == "" {
			errType = "overloaded_error"
		}
		if errMsg == "" {
			errMsg = "Upstream service overloaded, please retry later"
		}
	case 500, 502, 503, 504:
		if statusCode == 0 {
			statusCode = http.StatusBadGateway
		}
		if errType == "" {
			switch upstreamStatus {
			case 504:
				errType = "timeout_error"
			case 503:
				errType = "overloaded_error"
			default:
				errType = "api_error"
			}
		}
		if errMsg == "" {
			errMsg = "Upstream service temporarily unavailable"
		}
	default:
		if statusCode == 0 {
			statusCode = http.StatusBadGateway
		}
		if errType == "" {
			errType = "upstream_error"
		}
		if errMsg == "" {
			errMsg = "Upstream request failed"
		}
	}

	c.JSON(statusCode, gin.H{
		"type":  "error",
		"error": gin.H{"type": errType, "message": errMsg},
	})
	if upstreamMsg == "" {
		return fmt.Errorf("upstream error: %d", upstreamStatus)
	}
	return fmt.Errorf("upstream error: %d message=%s", upstreamStatus, upstreamMsg)
}

type claudeErrorMapping struct {
	Type       string
	Message    string
	StatusCode int
}

func mapGeminiErrorBodyToClaudeError(body []byte) *claudeErrorMapping {
	if len(body) == 0 {
		return nil
	}

	var parsed struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil
	}
	if strings.TrimSpace(parsed.Error.Status) == "" && parsed.Error.Code == 0 && strings.TrimSpace(parsed.Error.Message) == "" {
		return nil
	}

	mapped := &claudeErrorMapping{
		Type:    mapGeminiStatusToClaudeErrorType(parsed.Error.Status),
		Message: "",
	}
	if mapped.Type == "" {
		mapped.Type = "upstream_error"
	}

	switch strings.ToUpper(strings.TrimSpace(parsed.Error.Status)) {
	case "INVALID_ARGUMENT":
		mapped.StatusCode = http.StatusBadRequest
	case "NOT_FOUND":
		mapped.StatusCode = http.StatusNotFound
	case "RESOURCE_EXHAUSTED":
		mapped.StatusCode = http.StatusTooManyRequests
	default:
		// Keep StatusCode unset and let HTTP status mapping decide.
	}

	// Keep messages generic by default; upstream error message can be long or include sensitive fragments.
	return mapped
}

func mapGeminiStatusToClaudeErrorType(status string) string {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "INVALID_ARGUMENT":
		return "invalid_request_error"
	case "PERMISSION_DENIED":
		return "permission_error"
	case "NOT_FOUND":
		return "not_found_error"
	case "RESOURCE_EXHAUSTED":
		return "rate_limit_error"
	case "UNAUTHENTICATED":
		return "authentication_error"
	case "UNAVAILABLE":
		return "overloaded_error"
	case "INTERNAL":
		return "api_error"
	case "DEADLINE_EXCEEDED":
		return "timeout_error"
	default:
		return ""
	}
}

type geminiStreamResult struct {
	usage            *ClaudeUsage
	firstTokenMs     *int
	clientDisconnect bool // 客户端在流式传输中途断开，结果为断开前已收集的部分
	finished         bool // 断开前已收到上游 finishReason
}

// handleNonStreamingResponse 转换非流式响应。renderWithAntigravity 为 true 时响应体由 antigravity 的非流式处理器渲染，
// 计费用量仍取自上游 usageMetadata。
func (s *GeminiMessagesCompatService) handleNonStreamingResponse(c *gin.Context, resp *http.Response, originalModel string, renderWithAntigravity bool) (*ClaudeUsage, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, s.writeClaudeError(c, http.StatusBadGateway, "upstream_error", "Failed to read upstream response")
	}

	unwrappedBody, err := unwrapGeminiResponse(body)
	if err != nil {
		return nil, s.writeClaudeError(c, http.StatusBadGateway, "upstream_error", "Failed to parse upstream response")
	}
	observeGeminiResponseModel(c, unwrappedBody)
	observeGeminiImageOutputs(c, unwrappedBody)

	if renderWithAntigravity {
		claudeResp, _, err := antigravity.TransformGeminiToClaudeWithOptions(unwrappedBody, originalModel, geminiVertexResponseOptions)
		if err != nil {
			return nil, s.writeClaudeError(c, http.StatusBadGateway, "upstream_error", "Failed to parse upstream response")
		}
		c.Data(http.StatusOK, "application/json", claudeResp)
		usage := extractGeminiUsage(unwrappedBody)
		if usage == nil {
			usage = &ClaudeUsage{}
		}
		return usage, nil
	}

	var geminiResp map[string]any
	if err := json.Unmarshal(unwrappedBody, &geminiResp); err != nil {
		return nil, s.writeClaudeError(c, http.StatusBadGateway, "upstream_error", "Failed to parse upstream response")
	}

	claudeResp, usage := convertGeminiToClaudeMessage(geminiResp, originalModel, unwrappedBody, false)
	responseBody, err := json.Marshal(claudeResp)
	if err != nil {
		return nil, err
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", responseBody)

	return usage, nil
}

// handleStreamingResponseWithAntigravity 用 antigravity 的流式处理器把上游 SSE 渲染为 Claude SSE。
// 计费所需的用量（含图片输出 token）、图片张数与结束标记，按 handleStreamingResponse 的口径逐行取自上游。
func (s *GeminiMessagesCompatService) handleStreamingResponseWithAntigravity(c *gin.Context, resp *http.Response, startTime time.Time, originalModel string) (*geminiStreamResult, error) {
	var counters geminiUsageCounters
	var usage *ClaudeUsage
	finished := false
	observeLine := func(line string) {
		payload := strings.TrimSpace(line)
		if !strings.HasPrefix(payload, "data:") {
			return
		}
		payload = strings.TrimSpace(strings.TrimPrefix(payload, "data:"))
		if payload == "" || payload == "[DONE]" {
			return
		}
		unwrappedBytes, err := unwrapGeminiResponse([]byte(payload))
		if err != nil {
			return
		}
		observeGeminiResponseModel(c, unwrappedBytes)
		observeGeminiImageOutputs(c, unwrappedBytes)
		if u := counters.observe(unwrappedBytes); u != nil {
			usage = u
		}
		if gjson.GetBytes(unwrappedBytes, "candidates.0.finishReason").String() != "" {
			finished = true
		}
	}

	streamRes, err := streamGeminiSSEAsClaude(c, resp, startTime, originalModel, s.cfg, observeLine, geminiVertexResponseOptions)
	if err != nil {
		return nil, err
	}
	// 与 handleStreamingResponse 一致：客户端断开前没有可计费输出时按读取失败返回，不记零用量。
	if streamRes.clientDisconnect && !usage.hasObservedTokens() && observedGeminiImageOutputs(c) == 0 {
		return nil, fmt.Errorf("stream read error: %w", context.Canceled)
	}
	if usage == nil {
		usage = &ClaudeUsage{}
	}
	return &geminiStreamResult{
		usage:            usage,
		firstTokenMs:     streamRes.firstTokenMs,
		clientDisconnect: streamRes.clientDisconnect,
		finished:         finished,
	}, nil
}

func (s *GeminiMessagesCompatService) handleStreamingResponse(c *gin.Context, resp *http.Response, startTime time.Time, originalModel string) (*geminiStreamResult, error) {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		return nil, errors.New("streaming not supported")
	}

	messageID := generateAnthropicMsgID()
	writeAnthropicStreamEvent := func(event string, data any) {
		writeSSE(c.Writer, event, data)
	}
	messageStart := map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            messageID,
			"type":          "message",
			"role":          "assistant",
			"model":         originalModel,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage": map[string]any{
				"input_tokens":  0,
				"output_tokens": 0,
			},
		},
	}
	writeAnthropicStreamEvent("message_start", messageStart)
	flusher.Flush()

	var firstTokenMs *int
	var counters geminiUsageCounters
	var usage ClaudeUsage
	finishReason := ""
	sawToolUse := false

	nextBlockIndex := 0
	openBlockIndex := -1
	openBlockType := ""
	var seenText geminiTextDelta
	var seenThought geminiTextDelta
	openToolIndex := -1
	openToolID := ""
	openToolName := ""
	var toolBoundary geminiToolCallBoundary
	var seenToolJSON geminiTextDelta
	var grounding geminiGroundingAccumulator

	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			if geminiStreamAbortedWithBillableOutput(c, err, &usage) {
				logger.LegacyPrintf("service.gemini_messages_compat", "[GeminiAPI] Client disconnected during messages stream, billing collected usage: %v", err)
				return &geminiStreamResult{
					usage:            &usage,
					firstTokenMs:     firstTokenMs,
					clientDisconnect: true,
					finished:         finishReason != "",
				}, nil
			}
			return nil, fmt.Errorf("stream read error: %w", err)
		}

		if !strings.HasPrefix(line, "data:") {
			if errors.Is(err, io.EOF) {
				break
			}
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			if errors.Is(err, io.EOF) {
				break
			}
			continue
		}

		unwrappedBytes, err := unwrapGeminiResponse([]byte(payload))
		if err != nil {
			continue
		}
		observeGeminiResponseModel(c, unwrappedBytes)
		observeGeminiImageOutputs(c, unwrappedBytes)

		var geminiResp map[string]any
		if err := json.Unmarshal(unwrappedBytes, &geminiResp); err != nil {
			continue
		}

		if fr := extractGeminiFinishReason(geminiResp); fr != "" {
			finishReason = fr
		}
		grounding.Observe(geminiResp)

		parts := extractGeminiParts(geminiResp)
		for _, part := range parts {
			if text, ok := part["text"].(string); ok && isGeminiThoughtPart(part) {
				delta := seenThought.next(text)
				if delta == "" {
					continue
				}
				if openToolIndex >= 0 {
					writeAnthropicStreamEvent("content_block_stop", map[string]any{
						"type":  "content_block_stop",
						"index": openToolIndex,
					})
					openToolIndex = -1
					openToolName = ""
					seenToolJSON.reset()
					toolBoundary = geminiToolCallBoundary{}
				}
				if openBlockType != "thinking" {
					if openBlockIndex >= 0 {
						writeAnthropicStreamEvent("content_block_stop", map[string]any{
							"type":  "content_block_stop",
							"index": openBlockIndex,
						})
					}
					openBlockType = "thinking"
					openBlockIndex = nextBlockIndex
					nextBlockIndex++
					writeAnthropicStreamEvent("content_block_start", map[string]any{
						"type":  "content_block_start",
						"index": openBlockIndex,
						"content_block": map[string]any{
							"type":      "thinking",
							"thinking":  "",
							"signature": "",
						},
					})
				}
				if firstTokenMs == nil {
					ms := int(time.Since(startTime).Milliseconds())
					firstTokenMs = &ms
				}
				writeAnthropicStreamEvent("content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": openBlockIndex,
					"delta": map[string]any{
						"type":     "thinking_delta",
						"thinking": delta,
					},
				})
				flusher.Flush()
				continue
			}
			if text, ok := part["text"].(string); ok && text != "" {
				// 开始文本块前先关闭已打开的 tool_use 块，和 functionCall 分支
				// 先关闭文本块的处理保持对称；否则工具块和文本块会在
				// Anthropic SSE 中重叠，违反 content block 生命周期约束。
				if openToolIndex >= 0 {
					writeAnthropicStreamEvent("content_block_stop", map[string]any{
						"type":  "content_block_stop",
						"index": openToolIndex,
					})
					openToolIndex = -1
					openToolName = ""
					seenToolJSON.reset()
					toolBoundary = geminiToolCallBoundary{}
				}

				delta := seenText.next(text)
				if delta == "" {
					continue
				}

				if openBlockType != "text" {
					if openBlockIndex >= 0 {
						writeAnthropicStreamEvent("content_block_stop", map[string]any{
							"type":  "content_block_stop",
							"index": openBlockIndex,
						})
					}
					openBlockType = "text"
					openBlockIndex = nextBlockIndex
					nextBlockIndex++
					writeAnthropicStreamEvent("content_block_start", map[string]any{
						"type":  "content_block_start",
						"index": openBlockIndex,
						"content_block": map[string]any{
							"type": "text",
							"text": "",
						},
					})
				}

				if firstTokenMs == nil {
					ms := int(time.Since(startTime).Milliseconds())
					firstTokenMs = &ms
				}
				writeAnthropicStreamEvent("content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": openBlockIndex,
					"delta": map[string]any{
						"type": "text_delta",
						"text": delta,
					},
				})
				flusher.Flush()
				continue
			}

			if fc, ok := part["functionCall"].(map[string]any); ok && fc != nil {
				name, _ := fc["name"].(string)
				if strings.TrimSpace(name) == "" {
					name = "tool"
				}

				// 工具调用前先关闭当前文本块。
				if openBlockIndex >= 0 {
					writeAnthropicStreamEvent("content_block_stop", map[string]any{
						"type":  "content_block_stop",
						"index": openBlockIndex,
					})
					openBlockIndex = -1
					openBlockType = ""
				}

				// 分片收到工具参数时保持同一个 tool_use 块；同名并行调用按调用边界拆成独立块。
				argsJSONText := geminiToolCallArgsJSON(fc["args"])
				if openToolIndex >= 0 && toolBoundary.startsNewBlock(openToolName, seenToolJSON.seen.String(), argsJSONText, fc) {
					writeAnthropicStreamEvent("content_block_stop", map[string]any{
						"type":  "content_block_stop",
						"index": openToolIndex,
					})
					openToolIndex = -1
					openToolName = ""
					seenToolJSON.reset()
					toolBoundary = geminiToolCallBoundary{}
				}

				if openToolIndex < 0 {
					openToolID = "toolu_" + randomHex(8)
					openToolIndex = nextBlockIndex
					openToolName = name
					nextBlockIndex++
					sawToolUse = true

					writeAnthropicStreamEvent("content_block_start", map[string]any{
						"type":  "content_block_start",
						"index": openToolIndex,
						"content_block": map[string]any{
							"type":  "tool_use",
							"id":    openToolID,
							"name":  name,
							"input": map[string]any{},
						},
					})
				}

				delta := seenToolJSON.next(argsJSONText)
				toolBoundary.observe(fc)
				if delta != "" {
					writeAnthropicStreamEvent("content_block_delta", map[string]any{
						"type":  "content_block_delta",
						"index": openToolIndex,
						"delta": map[string]any{
							"type":         "input_json_delta",
							"partial_json": delta,
						},
					})
				}
				flusher.Flush()
			}
		}

		if u := counters.observe(unwrappedBytes); u != nil {
			usage = *u
		}

		// EOF 前最后一行即使没有换行符也要处理。
		if errors.Is(err, io.EOF) {
			break
		}
	}

	groundingInfo := grounding.Build()
	if groundingInfo != nil && openBlockType == "text" && openBlockIndex >= 0 {
		for _, citation := range geminiGroundingToAnthropicCitations(groundingInfo) {
			writeAnthropicStreamEvent("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": openBlockIndex,
				"delta": map[string]any{
					"type":     "citations_delta",
					"citation": citation,
				},
			})
		}
	}

	if openBlockIndex >= 0 {
		writeAnthropicStreamEvent("content_block_stop", map[string]any{
			"type":  "content_block_stop",
			"index": openBlockIndex,
		})
	}
	if openToolIndex >= 0 {
		writeAnthropicStreamEvent("content_block_stop", map[string]any{
			"type":  "content_block_stop",
			"index": openToolIndex,
		})
	}
	if groundingInfo != nil {
		for _, block := range geminiGroundingToAnthropicBlocks(groundingInfo) {
			idx := nextBlockIndex
			nextBlockIndex++
			writeAnthropicStreamEvent("content_block_start", map[string]any{
				"type":          "content_block_start",
				"index":         idx,
				"content_block": block,
			})
			writeAnthropicStreamEvent("content_block_stop", map[string]any{
				"type":  "content_block_stop",
				"index": idx,
			})
		}
	}

	stopReason := mapGeminiFinishReasonToClaudeStopReason(finishReason)
	if sawToolUse {
		stopReason = "tool_use"
	}

	usageObj := map[string]any{
		"output_tokens": usage.OutputTokens,
	}
	if usage.InputTokens > 0 || usage.CacheReadInputTokens > 0 {
		usageObj["input_tokens"] = usage.InputTokens
	}
	if usage.CacheReadInputTokens > 0 {
		usageObj["cache_read_input_tokens"] = usage.CacheReadInputTokens
	}
	writeAnthropicStreamEvent("message_delta", map[string]any{
		"type": "message_delta",
		"delta": map[string]any{
			"stop_reason":   stopReason,
			"stop_sequence": nil,
		},
		"usage": usageObj,
	})
	writeAnthropicStreamEvent("message_stop", map[string]any{
		"type": "message_stop",
	})
	flusher.Flush()

	return &geminiStreamResult{usage: &usage, firstTokenMs: firstTokenMs}, nil
}

func writeSSE(w io.Writer, event string, data any) {
	if event != "" {
		_, _ = fmt.Fprintf(w, "event: %s\n", event)
	}
	b, _ := json.Marshal(data)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", string(b))
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// generateAnthropicMsgID 生成 Anthropic 官方格式的消息 ID：msg_01 + 22 位 Base62。
func generateAnthropicMsgID() string {
	const charset = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	const idLen = 22
	randomBytes := make([]byte, idLen)
	if _, err := rand.Read(randomBytes); err != nil {
		// 极端情况下熵源不可用，仍保持客户端依赖的固定格式。
		return fmt.Sprintf("msg_01%022x", uint64(time.Now().UnixNano()))
	}
	b := make([]byte, idLen)
	for i := range b {
		b[i] = charset[int(randomBytes[i])%len(charset)]
	}
	return "msg_01" + string(b)
}

func (s *GeminiMessagesCompatService) writeClaudeError(c *gin.Context, status int, errType, message string) error {
	MarkResponseCommitted(c)
	c.JSON(status, gin.H{
		"type":  "error",
		"error": gin.H{"type": errType, "message": message},
	})
	return fmt.Errorf("%s", message)
}

func (s *GeminiMessagesCompatService) writeGoogleError(c *gin.Context, status int, message string) error {
	MarkResponseCommitted(c)
	c.JSON(status, gin.H{
		"error": gin.H{
			"code":    status,
			"message": message,
			"status":  googleapi.HTTPStatusToGoogleStatus(status),
		},
	})
	return fmt.Errorf("%s", message)
}

func unwrapIfNeeded(isOAuth bool, raw []byte) []byte {
	if !isOAuth {
		return raw
	}
	inner, err := unwrapGeminiResponse(raw)
	if err != nil {
		return raw
	}
	return inner
}

func collectGeminiSSE(body io.Reader, isOAuth bool) (map[string]any, *ClaudeUsage, error) {
	collected, usage, _, err := collectGeminiSSEObserved(body, isOAuth, nil)
	return collected, usage, err
}

// geminiSSECollectStats 保存是否收到业务事件和有界的非 SSE 兜底正文。
type geminiSSECollectStats struct {
	dataEvents int
	fallback   *geminiSSEFallbackBody
}

// collectGeminiSSEObserved 在保留本地 reasoning/图片/工具 part 聚合的同时观测错误信号。
func collectGeminiSSEObserved(body io.Reader, isOAuth bool, observe func([]byte)) (map[string]any, *ClaudeUsage, geminiSSECollectStats, error) {
	reader := bufio.NewReader(body)

	var last map[string]any
	var lastWithParts map[string]any
	var collectedParts []any
	var grounding geminiGroundingAccumulator
	var counters geminiUsageCounters
	usage := &ClaudeUsage{}
	stats := geminiSSECollectStats{fallback: &geminiSSEFallbackBody{}}

	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if !strings.HasPrefix(trimmed, "data:") {
				if stats.dataEvents == 0 {
					stats.fallback.AddLine(trimmed)
				}
			} else {
				payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				switch payload {
				case "", "[DONE]":
					if payload == "[DONE]" {
						return attachGeminiGroundingMetadata(mergeCollectedGeminiParts(pickGeminiCollectResult(last, lastWithParts), collectedParts), grounding.Raw()), usage, stats, nil
					}
				default:
					var parsed map[string]any
					rawBytes := []byte(payload)
					if isOAuth {
						innerBytes, err := unwrapGeminiResponse([]byte(payload))
						if err == nil {
							rawBytes = innerBytes
							_ = json.Unmarshal(innerBytes, &parsed)
						}
					} else {
						rawBytes = []byte(payload)
						_ = json.Unmarshal(rawBytes, &parsed)
					}
					if len(rawBytes) > 0 {
						stats.dataEvents++
						if observe != nil {
							observe(rawBytes)
						}
					}
					if parsed != nil {
						last = parsed
						grounding.Observe(parsed)
						if u := counters.observe(rawBytes); u != nil {
							usage = u
						}
						if parts := extractGeminiParts(parsed); len(parts) > 0 {
							lastWithParts = parsed
							collectedParts = appendCollectedGeminiParts(collectedParts, parts)
						}
					}
				}
			}
		}

		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, stats, err
		}
	}

	return attachGeminiGroundingMetadata(mergeCollectedGeminiParts(pickGeminiCollectResult(last, lastWithParts), collectedParts), grounding.Raw()), usage, stats, nil
}

func pickGeminiCollectResult(last map[string]any, lastWithParts map[string]any) map[string]any {
	if lastWithParts != nil {
		return lastWithParts
	}
	if last != nil {
		return last
	}
	return map[string]any{}
}

// appendCollectedGeminiParts 聚合 SSE 增量，同时保持 reasoning 与普通文本的边界。
func appendCollectedGeminiParts(collected []any, parts []map[string]any) []any {
	for _, part := range parts {
		partCopy := make(map[string]any, len(part))
		for key, value := range part {
			partCopy[key] = value
		}

		text, hasText := partCopy["text"].(string)
		if hasText && text != "" && len(collected) > 0 {
			if previous, ok := collected[len(collected)-1].(map[string]any); ok {
				previousText, previousHasText := previous["text"].(string)
				previousThought, _ := previous["thought"].(bool)
				currentThought, _ := partCopy["thought"].(bool)
				if previousHasText && previousThought == currentThought {
					previousCopy := make(map[string]any, len(previous))
					for key, value := range previous {
						previousCopy[key] = value
					}
					previousCopy["text"] = previousText + text
					collected[len(collected)-1] = previousCopy
					continue
				}
			}
		}

		collected = append(collected, partCopy)
	}
	return collected
}

// mergeCollectedGeminiParts 将完整 SSE part 序列写回最终 Gemini 响应。
func mergeCollectedGeminiParts(response map[string]any, collectedParts []any) map[string]any {
	if len(collectedParts) == 0 {
		return response
	}

	// 浅拷贝外层响应，避免直接改动调用方保留的 map。
	result := make(map[string]any)
	for k, v := range response {
		result[k] = v
	}

	// 取出或创建 candidates。
	candidates, ok := result["candidates"].([]any)
	if !ok || len(candidates) == 0 {
		candidates = []any{map[string]any{}}
	} else {
		candidates = append([]any(nil), candidates...)
	}

	// 取出第一个 candidate。
	candidate, ok := candidates[0].(map[string]any)
	if !ok {
		candidate = make(map[string]any)
		candidates[0] = candidate
	} else {
		candidateCopy := make(map[string]any, len(candidate))
		for key, value := range candidate {
			candidateCopy[key] = value
		}
		candidate = candidateCopy
		candidates[0] = candidate
	}

	// 取出或创建 content。
	content, ok := candidate["content"].(map[string]any)
	if !ok {
		content = map[string]any{"role": "model"}
		candidate["content"] = content
	} else {
		contentCopy := make(map[string]any, len(content))
		for key, value := range content {
			contentCopy[key] = value
		}
		content = contentCopy
		candidate["content"] = content
	}

	content["parts"] = append([]any(nil), collectedParts...)
	result["candidates"] = candidates

	return result
}

type geminiNativeStreamResult struct {
	usage            *ClaudeUsage
	firstTokenMs     *int
	clientDisconnect bool // 客户端在流式传输中途断开，结果为断开前已收集的部分
	finished         bool // 断开前已收到上游 finishReason
}

func isGeminiInsufficientScope(headers http.Header, body []byte) bool {
	if strings.Contains(strings.ToLower(headers.Get("Www-Authenticate")), "insufficient_scope") {
		return true
	}
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "insufficient authentication scopes") || strings.Contains(lower, "access_token_scope_insufficient")
}

// isGeminiCachedContentNotFound 识别请求引用的显式缓存不存在（含已过期、已删除、不属于当前项目）时上游的响应，
// 这类响应由请求的 cachedContent 决定，与账号凭据状态无关：
//   - AI Studio 及本系统网关：一律 403 "CachedContent not found (or permission denied)"；
//   - Vertex 生成请求：400 "Invalid resource state for cache content {id}."；
//   - Vertex 缓存资源 GET / PATCH / DELETE：404 "Cached content {id} is not found."。
func isGeminiCachedContentNotFound(statusCode int, body []byte) bool {
	lower := strings.ToLower(string(body))
	switch statusCode {
	case http.StatusForbidden:
		return strings.Contains(lower, "cachedcontent not found")
	case http.StatusBadRequest:
		return strings.Contains(lower, "invalid resource state for cache content")
	case http.StatusNotFound:
		return strings.Contains(lower, "cached content") && strings.Contains(lower, "not found")
	default:
		return false
	}
}

func estimateGeminiCountTokens(reqBody []byte) int {
	total := 0

	// systemInstruction.parts[].text
	gjson.GetBytes(reqBody, "systemInstruction.parts").ForEach(func(_, part gjson.Result) bool {
		if t := strings.TrimSpace(part.Get("text").String()); t != "" {
			total += estimateTokensForText(t)
		}
		return true
	})

	// contents[].parts[].text
	gjson.GetBytes(reqBody, "contents").ForEach(func(_, content gjson.Result) bool {
		content.Get("parts").ForEach(func(_, part gjson.Result) bool {
			if t := strings.TrimSpace(part.Get("text").String()); t != "" {
				total += estimateTokensForText(t)
			}
			return true
		})
		return true
	})

	if total < 0 {
		return 0
	}
	return total
}

func estimateTokensForText(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	runes := []rune(s)
	if len(runes) == 0 {
		return 0
	}
	ascii := 0
	for _, r := range runes {
		if r <= 0x7f {
			ascii++
		}
	}
	asciiRatio := float64(ascii) / float64(len(runes))
	if asciiRatio >= 0.8 {
		// Roughly 4 chars per token for English-like text.
		return (len(runes) + 3) / 4
	}
	// For CJK-heavy text, approximate 1 rune per token.
	return len(runes)
}

type UpstreamHTTPResult struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

func (s *GeminiMessagesCompatService) handleNativeNonStreamingResponse(c *gin.Context, resp *http.Response, isOAuth bool, account *Account, upstreamRequestID string, observeGrounding func([]byte)) (*ClaudeUsage, error) {
	if s.cfg != nil && s.cfg.Gateway.GeminiDebugResponseHeaders {
		logger.LegacyPrintf("service.gemini_messages_compat", "[GeminiAPI] ========== Response Headers ==========")
		for key, values := range resp.Header {
			if strings.HasPrefix(strings.ToLower(key), "x-ratelimit") {
				logger.LegacyPrintf("service.gemini_messages_compat", "[GeminiAPI] %s: %v", key, values)
			}
		}
		logger.LegacyPrintf("service.gemini_messages_compat", "[GeminiAPI] ========================================")
	}

	respBody, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		return nil, err
	}

	if isOAuth {
		unwrappedBody, uwErr := unwrapGeminiResponse(respBody)
		if uwErr == nil {
			respBody = unwrappedBody
		}
	}
	observeGeminiResponseModel(c, respBody)
	if observeGrounding != nil {
		observeGrounding(respBody)
	}
	observeGeminiImageOutputs(c, respBody)
	if sig, ok := detectGeminiResponseSignalInBody(respBody); ok {
		s.markGeminiResponseSignal(c, account, sig, false, upstreamRequestID)
	} else if isGeminiEmptyResponseBody(respBody) {
		s.markGeminiEmptyResponse(c, account, false, upstreamRequestID)
	}

	responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}
	c.Data(resp.StatusCode, contentType, respBody)

	if u := extractGeminiUsage(respBody); u != nil {
		return u, nil
	}
	return &ClaudeUsage{}, nil
}

func (s *GeminiMessagesCompatService) handleNativeStreamingResponse(c *gin.Context, resp *http.Response, startTime time.Time, isOAuth bool, account *Account, upstreamRequestID string, observeGrounding func([]byte)) (*geminiNativeStreamResult, error) {
	if s.cfg != nil && s.cfg.Gateway.GeminiDebugResponseHeaders {
		logger.LegacyPrintf("service.gemini_messages_compat", "[GeminiAPI] ========== Streaming Response Headers ==========")
		for key, values := range resp.Header {
			if strings.HasPrefix(strings.ToLower(key), "x-ratelimit") {
				logger.LegacyPrintf("service.gemini_messages_compat", "[GeminiAPI] %s: %v", key, values)
			}
		}
		logger.LegacyPrintf("service.gemini_messages_compat", "[GeminiAPI] ====================================================")
	}

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}

	c.Status(resp.StatusCode)
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "text/event-stream; charset=utf-8"
	}
	c.Header("Content-Type", contentType)

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		return nil, errors.New("streaming not supported")
	}

	reader := bufio.NewReader(resp.Body)
	var counters geminiUsageCounters
	usage := &ClaudeUsage{}
	var firstTokenMs *int
	var best geminiResponseSignal
	sawDataEvent := false
	fallback := &geminiSSEFallbackBody{}
	readComplete := false
	clientDisconnect := false
	finished := false
	// 中途读失败仍保留已观测错误；取消导致的空读不能被误报为空响应。
	defer func() {
		if readComplete || best.Kind != geminiSignalNone {
			s.finalizeGeminiSSESignal(c, account, true, upstreamRequestID, best, sawDataEvent, fallback)
		}
	}()

	for {
		line, err := reader.ReadString('\n')
		// 中途读取失败的残行不参与计量，避免不完整用量覆盖此前已确认的累计值。
		if len(line) > 0 && (err == nil || errors.Is(err, io.EOF)) {
			trimmed := strings.TrimRight(line, "\r\n")
			if strings.HasPrefix(trimmed, "data:") {
				payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				// keepalive 和结束标记直接透传。
				if payload == "" || payload == "[DONE]" {
					_, _ = io.WriteString(c.Writer, line)
					flusher.Flush()
				} else {
					var rawToWrite string
					rawToWrite = payload

					rawBytes := []byte(payload)
					if isOAuth {
						innerBytes, err := unwrapGeminiResponse([]byte(payload))
						if err == nil {
							rawToWrite = string(innerBytes)
							rawBytes = innerBytes
						}
					} else {
						rawBytes = []byte(payload)
					}

					sawDataEvent = true
					if observeGrounding != nil {
						observeGrounding(rawBytes)
					}
					if sig, ok := detectGeminiResponseSignal(rawBytes); ok && sig.Kind > best.Kind {
						best = sig
					}
					if u := counters.observe(rawBytes); u != nil {
						usage = u
					}
					observeGeminiResponseModel(c, rawBytes)
					observeGeminiImageOutputs(c, rawBytes)
					if gjson.GetBytes(rawBytes, "candidates.0.finishReason").String() != "" {
						finished = true
					}

					if firstTokenMs == nil {
						ms := int(time.Since(startTime).Milliseconds())
						firstTokenMs = &ms
					}

					if isOAuth {
						// SSE 格式需要双换行分隔事件。
						_, _ = fmt.Fprintf(c.Writer, "data: %s\n\n", rawToWrite)
					} else {
						// AI Studio 响应直接透传。
						_, _ = io.WriteString(c.Writer, line)
					}
					flusher.Flush()
				}
			} else {
				if !sawDataEvent {
					fallback.AddLine(trimmed)
				}
				_, _ = io.WriteString(c.Writer, line)
				flusher.Flush()
			}
		}

		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if !geminiStreamAbortedWithBillableOutput(c, err, usage) {
				return nil, err
			}
			clientDisconnect = true
			logger.LegacyPrintf("service.gemini_messages_compat", "[GeminiAPI] Client disconnected during native stream (account=%d), billing collected usage: %v", account.ID, err)
			break
		}
	}

	readComplete = !clientDisconnect
	return &geminiNativeStreamResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnect, finished: finished}, nil
}

// unwrapGeminiResponse 解包 Gemini OAuth 响应中的 response 字段
// 使用 gjson 零拷贝提取，避免完整 Unmarshal+Marshal
func unwrapGeminiResponse(raw []byte) ([]byte, error) {
	result := gjson.GetBytes(raw, "response")
	if result.Exists() && result.Type == gjson.JSON {
		return []byte(result.Raw), nil
	}
	return raw, nil
}

func convertGeminiToClaudeMessage(geminiResp map[string]any, originalModel string, rawData []byte, includeInlineData bool) (map[string]any, *ClaudeUsage) {
	usage := extractGeminiUsage(rawData)
	if usage == nil {
		usage = &ClaudeUsage{}
	}

	contentBlocks := make([]any, 0)
	sawToolUse := false
	if candidates, ok := geminiResp["candidates"].([]any); ok && len(candidates) > 0 {
		if cand, ok := candidates[0].(map[string]any); ok {
			if content, ok := cand["content"].(map[string]any); ok {
				if parts, ok := content["parts"].([]any); ok {
					for _, part := range parts {
						pm, ok := part.(map[string]any)
						if !ok {
							continue
						}
						if text, ok := pm["text"].(string); ok && text != "" {
							if thought, _ := pm["thought"].(bool); thought {
								contentBlocks = append(contentBlocks, map[string]any{
									"type":     "thinking",
									"thinking": text,
								})
							} else {
								contentBlocks = append(contentBlocks, map[string]any{
									"type": "text",
									"text": text,
								})
							}
						}
						if inlineData, ok := pm["inlineData"].(map[string]any); includeInlineData && ok {
							mimeType, _ := inlineData["mimeType"].(string)
							data, _ := inlineData["data"].(string)
							if isGeminiInlineImageMIMEType(mimeType) && isValidBase64(data) {
								contentBlocks = append(contentBlocks, map[string]any{
									"type": "text",
									"text": fmt.Sprintf("![image](data:%s;base64,%s)", mimeType, data),
								})
							}
						}
						if fc, ok := pm["functionCall"].(map[string]any); ok {
							name, _ := fc["name"].(string)
							if strings.TrimSpace(name) == "" {
								name = "tool"
							}
							args := fc["args"]
							sawToolUse = true
							contentBlocks = append(contentBlocks, map[string]any{
								"type":  "tool_use",
								"id":    "toolu_" + randomHex(8),
								"name":  name,
								"input": args,
							})
						}
					}
				}
			}
		}
	}

	if groundingInfo := extractGeminiGroundingMetadata(geminiResp); groundingInfo != nil {
		if citations := geminiGroundingToAnthropicCitations(groundingInfo); len(citations) > 0 {
			for _, block := range contentBlocks {
				bm, ok := block.(map[string]any)
				if !ok || bm["type"] != "text" {
					continue
				}
				if text, _ := bm["text"].(string); strings.HasPrefix(text, "![image](data:") {
					continue
				}
				bm["citations"] = citations
				break
			}
		}
		if searchBlocks := geminiGroundingToAnthropicBlocks(groundingInfo); len(searchBlocks) > 0 {
			prefixed := make([]any, 0, len(searchBlocks)+len(contentBlocks))
			for _, sb := range searchBlocks {
				prefixed = append(prefixed, sb)
			}
			prefixed = append(prefixed, contentBlocks...)
			contentBlocks = prefixed
		}
	}

	stopReason := mapGeminiFinishReasonToClaudeStopReason(extractGeminiFinishReason(geminiResp))
	if sawToolUse {
		stopReason = "tool_use"
	}

	usageMap := map[string]any{
		"input_tokens":  usage.InputTokens,
		"output_tokens": usage.OutputTokens,
	}
	if usage.CacheReadInputTokens > 0 {
		usageMap["cache_read_input_tokens"] = usage.CacheReadInputTokens
	}

	resp := map[string]any{
		"id":            generateAnthropicMsgID(),
		"type":          "message",
		"role":          "assistant",
		"model":         originalModel,
		"content":       contentBlocks,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage":         usageMap,
	}

	return resp, usage
}

func isGeminiInlineImageMIMEType(mimeType string) bool {
	switch mimeType {
	case "image/gif", "image/jpeg", "image/png", "image/webp":
		return true
	default:
		return false
	}
}

func isValidBase64(data string) bool {
	if data == "" {
		return false
	}
	_, err := base64.StdEncoding.DecodeString(data)
	return err == nil
}

// 同时支持 REST 和 protobuf 字段，标准字段的显式零值优先。
func geminiUsageField(obj gjson.Result, fields ...string) gjson.Result {
	for _, name := range fields {
		if value := obj.Get(name); value.Type != gjson.Null {
			return value
		}
	}
	return gjson.Result{}
}

func extractGeminiUsage(data []byte) *ClaudeUsage {
	var counters geminiUsageCounters
	return counters.observe(data)
}

// 流中可能分多次报告累计计量，分别保存各项原值，避免重复累加或缺项归零。
type geminiUsageCounters struct {
	prompt, candidates, cached, thoughts, images int
}

func (c *geminiUsageCounters) observeEnvelope(payload []byte) *ClaudeUsage {
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return nil
	}
	inner, _ := unwrapGeminiResponse(payload)
	return c.observe(inner)
}

func (c *geminiUsageCounters) observe(data []byte) *ClaudeUsage {
	if len(data) == 0 || !gjson.ValidBytes(data) {
		return nil
	}
	usage := gjson.GetBytes(data, "usageMetadata")
	if usage.Type == gjson.Null {
		usage = gjson.GetBytes(data, "usage_metadata")
	}
	if !usage.IsObject() {
		return nil
	}
	prompt := geminiUsageField(usage, "promptTokenCount", "prompt_token_count")
	cand := geminiUsageField(usage, "candidatesTokenCount", "candidates_token_count")
	cached := geminiUsageField(usage, "cachedContentTokenCount", "cached_content_token_count")
	thoughts := geminiUsageField(usage, "thoughtsTokenCount", "thoughts_token_count")

	// 从 candidatesTokensDetails 提取 IMAGE 模态 token 数
	var imageTokens gjson.Result
	candidateDetails := geminiUsageField(usage, "candidatesTokensDetails", "candidates_tokens_details")
	if candidateDetails.IsArray() {
		candidateDetails.ForEach(func(_, detail gjson.Result) bool {
			if strings.EqualFold(strings.TrimSpace(detail.Get("modality").String()), "IMAGE") {
				imageTokens = geminiUsageField(detail, "tokenCount", "token_count")
				return imageTokens.Type == gjson.Null
			}
			return true
		})
	}

	return c.merge(prompt, cand, cached, thoughts, imageTokens)
}

func (c *geminiUsageCounters) merge(prompt, cand, cached, thoughts, imageTokens gjson.Result) *ClaudeUsage {
	// 空帧不应清空已经取得的使用量。
	if prompt.Type == gjson.Null && cand.Type == gjson.Null && cached.Type == gjson.Null &&
		thoughts.Type == gjson.Null && imageTokens.Type == gjson.Null {
		return nil
	}

	if prompt.Type != gjson.Null {
		c.prompt = int(prompt.Int())
	}
	if cand.Type != gjson.Null {
		c.candidates = int(cand.Int())
	}
	if cached.Type != gjson.Null {
		c.cached = int(cached.Int())
	}
	if thoughts.Type != gjson.Null {
		c.thoughts = int(thoughts.Int())
	}
	if imageTokens.Type != gjson.Null {
		c.images = int(imageTokens.Int())
	}

	// 注意：Gemini 的 promptTokenCount 包含 cachedContentTokenCount，
	// 但 Claude 的 input_tokens 不包含 cache_read_input_tokens，需要减去。
	// prompt 被拦截时上游可能只报 cachedContentTokenCount，差值下限为 0。
	return &ClaudeUsage{
		InputTokens:          max(c.prompt-c.cached, 0),
		OutputTokens:         c.candidates + c.thoughts,
		CacheReadInputTokens: c.cached,
		ImageOutputTokens:    c.images,
	}
}

func asInt(v any) (int, bool) {
	switch t := v.(type) {
	case float64:
		return int(t), true
	case int:
		return t, true
	case int64:
		return int(t), true
	case json.Number:
		i, err := t.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), true
	default:
		return 0, false
	}
}

func (s *GeminiMessagesCompatService) handleGeminiUpstreamError(ctx context.Context, account *Account, statusCode int, headers http.Header, body []byte) {
	// 遵守自定义错误码策略：未命中则跳过所有限流处理
	if !account.ShouldHandleErrorCode(statusCode) {
		return
	}
	if s.rateLimitService != nil && (statusCode == 401 || statusCode == 403 || statusCode == 529) {
		s.rateLimitService.HandleUpstreamError(ctx, account, statusCode, headers, body)
		return
	}
	if statusCode != 429 {
		return
	}
	// 池模式账号保留在上游账号池中，由请求级重试或切号消化 429；
	// 管理员显式配置的自定义错误策略优先，命中时仍允许写入账号状态。
	if account.IsPoolMode() && !account.IsCustomErrorCodesEnabled() {
		return
	}

	oauthType := account.GeminiOAuthType()
	tierID := account.GeminiTierID()
	projectID := strings.TrimSpace(account.GetCredential("project_id"))
	isCodeAssist := account.IsGeminiCodeAssist()

	if account.IsGeminiThirdPartyProvider() {
		// 保留本站显式第三方来源账号的既有冷却，不套用 Google 官方日配额文案。
		cooldown := 5 * time.Minute
		if s.rateLimitService != nil {
			cooldown = s.rateLimitService.GeminiCooldown(ctx, account)
		}
		ra := time.Now().Add(cooldown)
		_ = s.accountRepo.SetRateLimited(ctx, account.ID, ra)
		logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini 429] Account %d (third-party API Key) rate limited, cooldown=%v", account.ID, time.Until(ra).Truncate(time.Second))
		return
	}
	if account.IsGeminiThirdPartyAPIKey() {
		// 历史账号可能未声明第三方来源；按实际地址识别时使用秒级兜底，不能继承官方日配额。
		s.handleGeminiThirdParty429(ctx, account, body)
		return
	}

	resetAt := ParseGeminiRateLimitResetTime(body)
	if resetAt == nil && account.IsGemini() && account.Type == AccountTypeAPIKey {
		resetAt = parseGeminiSubsecondRetryResetTime(body)
	}
	if resetAt == nil {
		// 根据账号类型使用不同的默认重置时间
		var ra time.Time
		if isCodeAssist || oauthType == "google_one" {
			// Gemini CLI / Google One：按层级回退冷却时间
			cooldown := geminiCooldownForTier(tierID)
			if s.rateLimitService != nil {
				cooldown = s.rateLimitService.GeminiCooldown(ctx, account)
			}
			ra = time.Now().Add(cooldown)
			if isCodeAssist {
				logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini 429] Account %d (Code Assist, tier=%s, project=%s) rate limited, cooldown=%v", account.ID, tierID, projectID, time.Until(ra).Truncate(time.Second))
			} else {
				logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini 429] Account %d (Google One OAuth, tier=%s, project=%s) rate limited, cooldown=%v", account.ID, tierID, projectID, time.Until(ra).Truncate(time.Second))
			}
		} else if account.IsVertexServiceAccount() {
			// 共享容量耗尽不代表账号额度耗尽，仅请求内有界重试，保留账号可调度。
			if isVertexSharedCapacity429(body) {
				return
			}
			// Vertex 没有每日重置窗口，缺少有效上游提示时仅短冷却。
			ra = time.Now().Add(geminiVertexFallbackCooldown)
		} else {
			// API Key / AI Studio OAuth: PST 午夜
			if ts := nextGeminiDailyResetUnix(); ts != nil {
				ra = time.Unix(*ts, 0)
				logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini 429] Account %d (API Key/AI Studio, type=%s) rate limited, reset at PST midnight (%v)", account.ID, account.Type, ra)
			} else {
				// 兜底：5 分钟
				ra = time.Now().Add(5 * time.Minute)
				logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini 429] Account %d rate limited, fallback to 5min", account.ID)
			}
		}
		_ = s.accountRepo.SetRateLimited(ctx, account.ID, ra)
		return
	}

	// 使用解析到的重置时间
	resetTime := time.Unix(*resetAt, 0)
	_ = s.accountRepo.SetRateLimited(ctx, account.ID, resetTime)
	logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini 429] Account %d rate limited until %v (oauth_type=%s, tier=%s)",
		account.ID, resetTime, oauthType, tierID)
}

// handleGeminiThirdParty429 仅处理按实际地址识别的兼容中继，优先尊重明确重试时间。
// 没有有效时间时复用本站全局兜底设置，管理员关闭兜底后不写入默认限流。
func (s *GeminiMessagesCompatService) handleGeminiThirdParty429(ctx context.Context, account *Account, body []byte) {
	if resetAt := parseGeminiRetryDelayResetTime(body); resetAt != nil {
		_ = s.accountRepo.SetRateLimited(ctx, account.ID, time.Unix(*resetAt, 0))
		return
	}
	if s.rateLimitService != nil {
		s.rateLimitService.apply429FallbackRateLimit(ctx, account, "gemini_third_party_no_reset_time")
		return
	}
	_ = s.accountRepo.SetRateLimited(ctx, account.ID, time.Now().Add(defaultRateLimit429CooldownSeconds*time.Second))
}

// applyGeminiUpstreamErrorPolicy 统一 Gemini 三种协议入口的显式策略和默认状态处理。
// 池模式绕过时绝不能继续调用 handleGeminiUpstreamError，否则 429 会写入本地限流。
func (s *GeminiMessagesCompatService) applyGeminiUpstreamErrorPolicy(
	ctx context.Context,
	account *Account,
	statusCode int,
	headers http.Header,
	body []byte,
	mappedModel string,
	checkedPolicies ...*ErrorPolicyResult,
) UpstreamErrorDecision {
	decision := upstreamErrorDecisionWithoutPersistence(account, statusCode)
	if s == nil || account == nil {
		return decision
	}
	if isGeminiClientInvalidRequestError(statusCode, body) {
		return UpstreamErrorDecision{}
	}
	if headers != nil && headers.Get(geminiAppliedTempPolicyHeader) == "1" {
		headers.Del(geminiAppliedTempPolicyHeader)
		decision.Policy = ErrorPolicyTempUnscheduled
		decision.StopScheduling = true
		return decision
	}
	// 本响应的循环检查已完成持久化，避免重复触发401升级或自定义账号停调。
	checkExplicit := func() ErrorPolicyResult {
		if len(checkedPolicies) > 0 && checkedPolicies[0] != nil {
			return *checkedPolicies[0]
		}
		return s.rateLimitService.ApplyExplicitErrorPolicy(ctx, account, statusCode, body, mappedModel)
	}
	// 池模式显式规则和自定义错误码先执行，保留管理员配置的冷却时长及范围。
	explicitPolicyChecked := account.IsPoolMode() || account.IsCustomErrorCodesEnabled()
	if s.rateLimitService != nil && explicitPolicyChecked {
		decision.Policy = checkExplicit()
		decision.StopScheduling = decision.Policy == ErrorPolicyCustomMatched || decision.Policy == ErrorPolicyTempUnscheduled
	}
	switch decision.Policy {
	case ErrorPolicyCustomMatched, ErrorPolicyTempUnscheduled:
		decision.StopScheduling = true
		return decision
	case ErrorPolicyCustomSkipped:
		return decision
	}
	// Gemini 与 OpenAI 使用相同的模型级故障边界；池模式未命中显式规则仍立即换号。
	if !account.IsCustomErrorCodesEnabled() {
		modelMissing := isUpstreamModelNotFoundError(statusCode, body)
		if s.rateLimitService != nil {
			modelMissing = s.rateLimitService.HandleUpstreamModelNotFound(ctx, account, mappedModel, statusCode, body) || modelMissing
		}
		if modelMissing {
			return UpstreamErrorDecision{StopScheduling: true, ModelUnavailable: true}
		}
	}
	if decision.Policy == ErrorPolicyPoolBypassed {
		return decision
	}
	// 普通账号的宽泛临时规则继续排在精确模型隔离之后。
	if s.rateLimitService != nil && !explicitPolicyChecked {
		decision.Policy = checkExplicit()
		decision.StopScheduling = decision.Policy == ErrorPolicyCustomMatched || decision.Policy == ErrorPolicyTempUnscheduled
	}
	switch decision.Policy {
	case ErrorPolicyCustomMatched, ErrorPolicyTempUnscheduled:
		decision.StopScheduling = true
		return decision
	case ErrorPolicyCustomSkipped, ErrorPolicyPoolBypassed:
		return decision
	}
	s.handleGeminiUpstreamError(ctx, account, statusCode, headers, body)
	return decision
}

// ParseGeminiRateLimitResetTime 解析 Gemini 格式的 429 响应，返回重置时间的 Unix 时间戳
const (
	geminiRetryInfoTypeURL  = "type.googleapis.com/google.rpc.RetryInfo"
	geminiRetryInfoMaxDelay = 15 * time.Minute
	// Vertex 按量服务的限速为短窗口，没有可供推断的每日配额。
	geminiVertexFallbackCooldown = time.Minute
)

func ParseGeminiRateLimitResetTime(body []byte) *int64 {
	// 第一阶段：gjson 结构化提取
	errMsg := gjson.GetBytes(body, "error.message").String()
	if looksLikeGeminiDailyQuota(errMsg) {
		if ts := nextGeminiDailyResetUnix(); ts != nil {
			return ts
		}
	}
	return parseGeminiRetryDelayResetTime(body)
}

func parseGeminiSubsecondRetryResetTime(body []byte) *int64 {
	msg := gjson.GetBytes(body, "error.message")
	match := geminiSubsecondRetryRE.FindStringSubmatch(msg.Str)
	if match == nil {
		return nil
	}
	dur, err := time.ParseDuration(match[1])
	if err != nil || dur <= 0 {
		return nil
	}
	deadline := time.Now().Add(min(dur, geminiRetryInfoMaxDelay))
	ts := deadline.Unix()
	if deadline.Nanosecond() != 0 {
		ts++
	}
	return &ts
}

// parseGeminiRetryDelayResetTime 仅解析上游明确重试时长，不从每日配额文案推断重置时间。
func parseGeminiRetryDelayResetTime(body []byte) *int64 {
	// 遍历 error.details 查找 quotaResetDelay
	var found *int64
	gjson.GetBytes(body, "error.details").ForEach(func(_, detail gjson.Result) bool {
		v := detail.Get("metadata.quotaResetDelay").String()
		if v == "" {
			if detail.Get("@type").String() == geminiRetryInfoTypeURL {
				if dur, err := time.ParseDuration(detail.Get("retryDelay").String()); err == nil && dur > 0 {
					if dur > geminiRetryInfoMaxDelay {
						dur = geminiRetryInfoMaxDelay
					}
					ts := time.Now().Unix() + int64(math.Ceil(dur.Seconds()))
					found = &ts
					return false
				}
			}
			return true
		}
		if dur, err := time.ParseDuration(v); err == nil {
			// Use ceil to avoid undercounting fractional seconds (e.g. 10.1s should not become 10s),
			// which can affect scheduling decisions around thresholds (like 10s).
			ts := time.Now().Unix() + int64(math.Ceil(dur.Seconds()))
			found = &ts
			return false
		}
		return true
	})
	if found != nil {
		return found
	}

	// 第二阶段：regex 回退匹配 "Please retry in Xs"
	matches := retryInRegex.FindStringSubmatch(string(body))
	if len(matches) == 2 {
		if dur, err := time.ParseDuration(matches[1] + "s"); err == nil {
			ts := time.Now().Unix() + int64(math.Ceil(dur.Seconds()))
			return &ts
		}
	}

	return nil
}

func looksLikeGeminiDailyQuota(message string) bool {
	m := strings.ToLower(message)
	if strings.Contains(m, "per day") || strings.Contains(m, "requests per day") || strings.Contains(m, "quota") && strings.Contains(m, "per day") {
		return true
	}
	return false
}

func nextGeminiDailyResetUnix() *int64 {
	reset := geminiDailyResetTime(time.Now())
	ts := reset.Unix()
	return &ts
}

func ensureGeminiFunctionCallThoughtSignatures(body []byte) []byte {
	// Fast path: only run when functionCall is present.
	if !bytes.Contains(body, []byte(`"functionCall"`)) {
		return body
	}

	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return body
	}

	contentsAny, ok := payload["contents"].([]any)
	if !ok || len(contentsAny) == 0 {
		return body
	}

	modified := false
	for _, c := range contentsAny {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		partsAny, ok := cm["parts"].([]any)
		if !ok || len(partsAny) == 0 {
			continue
		}
		for _, p := range partsAny {
			pm, ok := p.(map[string]any)
			if !ok || pm == nil {
				continue
			}
			if fc, ok := pm["functionCall"].(map[string]any); !ok || fc == nil {
				continue
			}
			ts, _ := pm["thoughtSignature"].(string)
			if strings.TrimSpace(ts) == "" {
				pm["thoughtSignature"] = geminiDummyThoughtSignature
				modified = true
			}
		}
	}

	if !modified {
		return body
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return body
	}
	return b
}

func extractGeminiFinishReason(geminiResp map[string]any) string {
	if candidates, ok := geminiResp["candidates"].([]any); ok && len(candidates) > 0 {
		if cand, ok := candidates[0].(map[string]any); ok {
			if fr, ok := cand["finishReason"].(string); ok {
				return fr
			}
		}
	}
	return ""
}

func extractGeminiParts(geminiResp map[string]any) []map[string]any {
	if candidates, ok := geminiResp["candidates"].([]any); ok && len(candidates) > 0 {
		if cand, ok := candidates[0].(map[string]any); ok {
			if content, ok := cand["content"].(map[string]any); ok {
				if partsAny, ok := content["parts"].([]any); ok && len(partsAny) > 0 {
					out := make([]map[string]any, 0, len(partsAny))
					for _, p := range partsAny {
						pm, ok := p.(map[string]any)
						if !ok {
							continue
						}
						out = append(out, pm)
					}
					return out
				}
			}
		}
	}
	return nil
}

// geminiTextDelta 记录一个流式块已输出的文本。与原先的字符串拼接相比只改变存储方式：
// 追加是均摊的，增量模式的长流不再每个 chunk 都复制整段已输出前缀（原先为平方级）。
type geminiTextDelta struct {
	seen strings.Builder
}

// next 返回 incoming 中尚未输出的部分；累积、重复/回退与增量三种判定与原实现一致。
func (d *geminiTextDelta) next(incoming string) string {
	incoming = strings.TrimSuffix(incoming, "\u0000")
	if incoming == "" {
		return ""
	}
	seen := d.seen.String()

	// 累积模式：incoming 包含到目前为止的完整文本。
	if strings.HasPrefix(incoming, seen) {
		delta := incoming[len(seen):]
		_, _ = d.seen.WriteString(delta)
		return delta
	}
	// 重复或回退：忽略。
	if strings.HasPrefix(seen, incoming) {
		return ""
	}
	// 增量模式：incoming 是新增片段。
	_, _ = d.seen.WriteString(incoming)
	return incoming
}

// reset 在块结束时清空已输出文本。
func (d *geminiTextDelta) reset() {
	d.seen.Reset()
}

// computeGeminiTextDelta 保留原有纯函数接口（测试与对照使用），语义与 geminiTextDelta.next 相同。
func computeGeminiTextDelta(seen, incoming string) (delta, newSeen string) {
	var d geminiTextDelta
	_, _ = d.seen.WriteString(seen)
	delta = d.next(incoming)
	return delta, d.seen.String()
}

func mapGeminiFinishReasonToClaudeStopReason(finishReason string) string {
	switch strings.ToUpper(strings.TrimSpace(finishReason)) {
	case "MAX_TOKENS":
		return "max_tokens"
	case "STOP":
		return "end_turn"
	default:
		return "end_turn"
	}
}

func convertClaudeMessagesToGeminiGenerateContent(body []byte, models ...string) ([]byte, error) {
	model := gjson.GetBytes(body, "model").String()
	if len(models) > 0 {
		model = models[0]
	}
	return convertClaudeMessagesToGeminiRequest(body, model, false)
}

// convertClaudeMessagesToGeminiRequest 同 convertClaudeMessagesToGeminiGenerateContent；
// markedThinkingSignatures 见 convertClaudeMessagesToGeminiContents。
func convertClaudeMessagesToGeminiRequest(body []byte, model string, markedThinkingSignatures bool) ([]byte, error) {
	return buildGeminiGenerateContent(body, model, markedThinkingSignatures, stripClaudeBillingHeaderLine)
}

func buildGeminiGenerateContent(body []byte, model string, markedThinkingSignatures bool, filterSystemText func(string) string) ([]byte, error) {
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}

	toolUseIDToName := make(map[string]string)

	systemText := extractClaudeSystemText(req["system"], filterSystemText)
	contents, err := convertClaudeMessagesToGeminiContents(req["messages"], toolUseIDToName, gemini.SupportsMultimodalFunctionResponses(model), markedThinkingSignatures)
	if err != nil {
		return nil, err
	}

	out := make(map[string]any)
	if systemText != "" {
		out["systemInstruction"] = map[string]any{
			"parts": []any{map[string]any{"text": systemText}},
		}
	}
	out["contents"] = contents

	if tools := convertClaudeToolsToGeminiTools(req["tools"]); tools != nil {
		out["tools"] = tools
	}

	generationConfig := convertClaudeGenerationConfig(req)
	if generationConfig != nil {
		out["generationConfig"] = generationConfig
	}

	stripGeminiFunctionIDs(out)
	return json.Marshal(out)
}

func stripGeminiFunctionIDs(req map[string]any) {
	// Defensive cleanup: some upstreams reject unexpected `id` fields in functionCall/functionResponse.
	contents, ok := req["contents"].([]any)
	if !ok {
		return
	}
	for _, c := range contents {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		contentParts, ok := cm["parts"].([]any)
		if !ok {
			continue
		}
		for _, p := range contentParts {
			pm, ok := p.(map[string]any)
			if !ok {
				continue
			}
			if fc, ok := pm["functionCall"].(map[string]any); ok && fc != nil {
				delete(fc, "id")
			}
			if fr, ok := pm["functionResponse"].(map[string]any); ok && fr != nil {
				delete(fr, "id")
			}
		}
	}
}

func stripClaudeBillingHeaderLine(text string) string {
	if !strings.HasPrefix(text, claudeCodeBillingHeaderPrefix+": ") {
		return text
	}
	end := strings.IndexAny(text, "\r\n")
	if end < 0 {
		return ""
	}
	if strings.HasPrefix(text[end:], "\r\n") {
		end++
	}
	// Responses 合并相邻系统消息使用双换行。跳过元数据后的分隔空行，保留正文的空格和制表符。
	return strings.TrimLeft(text[end+1:], "\r\n")
}

func extractClaudeSystemText(system any, filter func(string) string) string {
	// 计费元数据后首行可能是缩进代码，移除元数据时不能顺带删除正文缩进。
	var parts []string
	keepFirstIndent := false
	appendPart := func(text string) {
		filtered := text
		if filter != nil {
			filtered = filter(text)
		}
		if strings.TrimSpace(filtered) == "" {
			return
		}
		if len(parts) == 0 {
			keepFirstIndent = filtered != text
		}
		parts = append(parts, filtered)
	}
	switch v := system.(type) {
	case string:
		appendPart(v)
	case []any:
		for _, p := range v {
			pm, ok := p.(map[string]any)
			if !ok || pm["type"] != "text" {
				continue
			}
			text, _ := pm["text"].(string)
			appendPart(text)
		}
	}
	joined := strings.Join(parts, "\n")
	if keepFirstIndent {
		return strings.TrimRight(joined, " \t\r\n")
	}
	return strings.TrimSpace(joined)
}

func convertClaudeMessagesToGeminiContents(messages any, toolUseIDToName map[string]string, multimodalToolResults, markedThinkingSignatures bool) ([]any, error) {
	arr, ok := messages.([]any)
	if !ok {
		return nil, errors.New("messages must be an array")
	}

	out := make([]any, 0, len(arr))
	var prevCallIDs []string
	for _, m := range arr {
		mm, ok := m.(map[string]any)
		if !ok {
			continue
		}
		role, _ := mm["role"].(string)
		role = strings.ToLower(strings.TrimSpace(role))
		gRole := "user"
		if role == "assistant" {
			gRole = "model"
		}

		parts := make([]any, 0)
		droppedThinking := false
		var callIDs []string
		switch content := mm["content"].(type) {
		case string:
			// 字符串形式的 content，保留所有内容（包括空白）
			parts = append(parts, map[string]any{"text": content})
		case []any:
			// 如果只有一个 block，不过滤空白（让上游 API 报错）
			singleBlock := len(content) == 1
			var toolImageParts []any
			// pendingSignature 是历史思考块携带的真实 thoughtSignature，只交给紧随其后的那个 part；
			// 该 part 自带签名时作废，并行的后续调用保留占位签名。carriedIndex 是收到它的文本 part。
			var pendingSignature string
			carriedIndex := -1
			var resultPositions []int
			var resultIDs []string

			for _, block := range content {
				bm, ok := block.(map[string]any)
				if !ok {
					continue
				}
				// 历史思考块不回传给 Gemini：Gemini 的思考连续性由 thoughtSignature 承载。
				if bt, _ := bm["type"].(string); bt == "thinking" || bt == "redacted_thinking" {
					droppedThinking = true
					if sig, ok := historyThinkingSignature(bm, markedThinkingSignatures); ok {
						// 只带签名的空思考块是 antigravity 为它前面的文本 part 补发的签名。
						if thinking, _ := bm["thinking"].(string); strings.TrimSpace(thinking) == "" && attachSignatureToTrailingText(parts, sig, carriedIndex) {
							continue
						}
						pendingSignature = sig
					}
					continue
				}
				bt, _ := bm["type"].(string)
				switch bt {
				case "text":
					if text, ok := bm["text"].(string); ok {
						// 单个 block 时保留所有内容（包括空白）
						// 多个 blocks 时过滤掉空白
						if singleBlock || strings.TrimSpace(text) != "" {
							part := map[string]any{"text": text}
							if pendingSignature != "" {
								part["thoughtSignature"] = pendingSignature
								pendingSignature = ""
								carriedIndex = len(parts)
							}
							parts = append(parts, part)
						}
					}
				case "tool_use":
					id, _ := bm["id"].(string)
					name, _ := bm["name"].(string)
					if strings.TrimSpace(id) != "" && strings.TrimSpace(name) != "" {
						toolUseIDToName[id] = name
					}
					callIDs = append(callIDs, id)
					signature, _ := bm["signature"].(string)
					signature = strings.TrimSpace(signature)
					if signature == "" {
						signature = pendingSignature
					}
					pendingSignature = ""
					if signature == "" {
						signature = geminiDummyThoughtSignature
					}
					parts = append(parts, map[string]any{
						"thoughtSignature": signature,
						"functionCall": map[string]any{
							"name": name,
							"args": bm["input"],
						},
					})
				case "tool_result":
					toolUseID, _ := bm["tool_use_id"].(string)
					name := toolUseIDToName[toolUseID]
					if name == "" {
						name = "tool"
					}
					text := extractClaudeContentText(bm["content"])
					media := extractClaudeToolResultMediaParts(bm["content"])
					var inlineResponseParts []any
					var trailingMediaParts []any
					hasNonImageTrailing := false
					for _, mediaPart := range media {
						// 函数结果内只允许图片，PDF 等文档作为同一用户轮次下的独立内联数据传递。
						if multimodalToolResults && isGeminiFunctionResponseInlineMediaPart(mediaPart) {
							inlineResponseParts = append(inlineResponseParts, mediaPart)
						} else {
							trailingMediaParts = append(trailingMediaParts, mediaPart)
							if !isGeminiFunctionResponseInlineMediaPart(mediaPart) {
								hasNonImageTrailing = true
							}
						}
					}
					if text == "" && len(trailingMediaParts) > 0 {
						if hasNonImageTrailing {
							text = "[document attached below]"
						} else {
							text = "[image attached below]"
						}
					}
					result := map[string]any{"content": text}
					if isError, _ := bm["is_error"].(bool); isError {
						result = map[string]any{"error": text}
					}
					response := map[string]any{
						"name":     name,
						"response": result,
					}
					if len(inlineResponseParts) > 0 {
						response["parts"] = inlineResponseParts
					}
					toolImageParts = append(toolImageParts, trailingMediaParts...)
					resultPositions = append(resultPositions, len(parts))
					resultIDs = append(resultIDs, toolUseID)
					parts = append(parts, map[string]any{"functionResponse": response})
				case "image":
					if src, ok := bm["source"].(map[string]any); ok {
						if srcType, _ := src["type"].(string); srcType == "base64" {
							mediaType, _ := src["media_type"].(string)
							data, _ := src["data"].(string)
							if mediaType != "" && data != "" {
								parts = append(parts, map[string]any{
									"inlineData": map[string]any{
										"mimeType": mediaType,
										"data":     data,
									},
								})
							}
						}
					}
				case "document":
					if part := claudeDocumentToGeminiPart(bm); part != nil {
						parts = append(parts, part)
					} else if b, err := json.Marshal(bm); err == nil {
						parts = append(parts, map[string]any{"text": string(b)})
					}
				default:
					// best-effort: preserve unknown blocks as text
					if b, err := json.Marshal(bm); err == nil {
						parts = append(parts, map[string]any{"text": string(b)})
					}
				}
			}
			orderGeminiFunctionResponsesByCalls(parts, resultPositions, resultIDs, prevCallIDs)
			parts = append(parts, toolImageParts...)
		default:
			// ignore
		}
		if gRole == "model" {
			prevCallIDs = callIDs
		}
		// 只含思考块的消息去掉思考后为空，整条跳过（Gemini 拒收空 parts）。
		if droppedThinking && len(parts) == 0 {
			continue
		}

		out = append(out, map[string]any{
			"role":  gRole,
			"parts": parts,
		})
	}
	// Gemini/Vertex 拒收「以 functionResponse 开头、后面还跟着其它 part」的最后一个 turn，
	// 报错文案是误导性的 "Requests ending with a model turn are not supported."。
	// 客户端在工具结果后紧跟一条 user 文本时（例如 ACP nudge），CC→Claude 的
	// mergeConsecutiveMessages 会把它并进同一个 user 消息，这里再把尾部的非
	// functionResponse part 拆成独立的一轮 user，语义顺序不变。
	if n := len(out); n > 0 {
		if last, ok := out[n-1].(map[string]any); ok {
			if parts, ok := last["parts"].([]any); ok {
				lastFR := -1
				for i, p := range parts {
					pm, ok := p.(map[string]any)
					if !ok {
						continue
					}
					if _, isFR := pm["functionResponse"]; isFR {
						lastFR = i
					}
				}
				if lastFR >= 0 && lastFR < len(parts)-1 {
					last["parts"] = parts[:lastFR+1]
					out = append(out, map[string]any{
						"role":  "user",
						"parts": parts[lastFR+1:],
					})
				}
			}
		}
	}
	return out, nil
}

func extractClaudeContentText(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		var sb strings.Builder
		for _, part := range t {
			pm, ok := part.(map[string]any)
			if !ok {
				continue
			}
			switch pm["type"] {
			case "text":
				if text, ok := pm["text"].(string); ok {
					_, _ = sb.WriteString(text)
				}
			case "document":
				if source, ok := pm["source"].(map[string]any); ok {
					if sourceType, _ := source["type"].(string); sourceType == "text" {
						if data, ok := source["data"].(string); ok && data != "" {
							if sb.Len() > 0 {
								_, _ = sb.WriteString("\n")
							}
							_, _ = sb.WriteString(data)
						}
					}
				}
			}
		}
		return sb.String()
	default:
		b, _ := json.Marshal(t)
		return string(b)
	}
}

// historyThinkingSignature 返回历史思考块上能回传给 Gemini 的签名。marked 为 true 时只认带
// geminiVertexThinkingSignatureMarker 的签名，并去掉标记。
func historyThinkingSignature(block map[string]any, marked bool) (string, bool) {
	signature, _ := block["signature"].(string)
	signature = strings.TrimSpace(signature)
	if marked {
		unmarked, found := strings.CutPrefix(signature, geminiVertexThinkingSignatureMarker)
		if !found {
			return "", false
		}
		signature = strings.TrimSpace(unmarked)
	}
	return signature, isRealGeminiThoughtSignature(signature)
}

// isRealGeminiThoughtSignature 判断历史块上的签名能否回传：空串与占位签名不算。
func isRealGeminiThoughtSignature(signature string) bool {
	signature = strings.TrimSpace(signature)
	return signature != "" && signature != geminiDummyThoughtSignature
}

// attachSignatureToTrailingText 把签名挂到 parts 末尾的文本 part 上，成功时返回 true。该 part 已有签名时，
// 只有签名是从前面思考块转来的（下标为 carriedIndex）才被覆盖：紧随文本的签名块才是这段文本自己的签名。
func attachSignatureToTrailingText(parts []any, signature string, carriedIndex int) bool {
	if len(parts) == 0 {
		return false
	}
	last, ok := parts[len(parts)-1].(map[string]any)
	if !ok {
		return false
	}
	if _, isText := last["text"]; !isText || (last["thoughtSignature"] != nil && carriedIndex != len(parts)-1) {
		return false
	}
	last["thoughtSignature"] = signature
	return true
}

// orderGeminiFunctionResponsesByCalls 把 user 消息里的 functionResponse 按上一条 model 消息的
// functionCall 顺序重排（按 tool_use_id 匹配），未知 id 的结果排在其后；其它 part 位置不变。
// 发往 Vertex v1 的 functionCall/functionResponse 不带 id，同名并行调用只能按位置对应。
func orderGeminiFunctionResponsesByCalls(parts []any, positions []int, resultIDs []string, callIDs []string) {
	if len(positions) < 2 || len(callIDs) == 0 {
		return
	}
	callOrder := make(map[string]int, len(callIDs))
	for i, id := range callIDs {
		if _, seen := callOrder[id]; !seen && id != "" {
			callOrder[id] = i
		}
	}
	order := make([]int, len(positions))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		rankA, knownA := callOrder[resultIDs[order[a]]]
		rankB, knownB := callOrder[resultIDs[order[b]]]
		if knownA != knownB {
			return knownA
		}
		return knownA && rankA < rankB
	})
	results := make([]any, len(positions))
	for i, pos := range positions {
		results[i] = parts[pos]
	}
	for i, pos := range positions {
		parts[pos] = results[order[i]]
	}
}

// claudeDocumentToGeminiPart 转换 document 块：base64 来源转为 inlineData，纯文本来源转为 text part；
// 其它来源返回 nil。
func claudeDocumentToGeminiPart(block map[string]any) map[string]any {
	source, ok := block["source"].(map[string]any)
	if !ok {
		return nil
	}
	data, _ := source["data"].(string)
	switch sourceType, _ := source["type"].(string); sourceType {
	case "base64":
		mediaType, _ := source["media_type"].(string)
		if mediaType == "" || data == "" {
			return nil
		}
		return map[string]any{"inlineData": map[string]any{"mimeType": mediaType, "data": data}}
	case "text":
		if data == "" {
			return nil
		}
		return map[string]any{"text": data}
	default:
		return nil
	}
}

// isGeminiFunctionResponseInlineMediaPart 报告 media part 是否适合放入 functionResponse.parts[]。
// Google 官方 /v1beta 的 functionResponse.parts[] 仅支持 image/*；application/pdf 等非图片文档
// 放进去会被官方报 400 Unsupported MIME type，必须作为 user turn 同级 inlineData part 传递。
func isGeminiFunctionResponseInlineMediaPart(part any) bool {
	pm, ok := part.(map[string]any)
	if !ok {
		return false
	}
	inlineData, ok := pm["inlineData"].(map[string]any)
	if !ok {
		return false
	}
	mimeType, _ := inlineData["mimeType"].(string)
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(mimeType)), "image/")
}

// extractClaudeToolResultMediaParts 取出 tool_result 里的图片与 base64 文档，按出现顺序。
func extractClaudeToolResultMediaParts(v any) []any {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}

	parts := make([]any, 0)
	for _, part := range arr {
		pm, ok := part.(map[string]any)
		if !ok {
			continue
		}
		if pm["type"] == "document" {
			if source, _ := pm["source"].(map[string]any); source["type"] == "base64" {
				if documentPart := claudeDocumentToGeminiPart(pm); documentPart != nil {
					parts = append(parts, documentPart)
				}
			}
			continue
		}
		if pm["type"] != "image" {
			continue
		}
		source, ok := pm["source"].(map[string]any)
		if !ok {
			continue
		}
		if sourceType, _ := source["type"].(string); sourceType != "base64" {
			continue
		}
		mediaType, _ := source["media_type"].(string)
		data, _ := source["data"].(string)
		if mediaType == "" || data == "" {
			continue
		}
		parts = append(parts, map[string]any{
			"inlineData": map[string]any{
				"mimeType": mediaType,
				"data":     data,
			},
		})
	}
	return parts
}

func convertClaudeToolsToGeminiTools(tools any) []any {
	arr, ok := tools.([]any)
	if !ok || len(arr) == 0 {
		return nil
	}

	hasWebSearch := false
	funcDecls := make([]any, 0, len(arr))
	for _, t := range arr {
		tm, ok := t.(map[string]any)
		if !ok {
			continue
		}
		if isClaudeWebSearchToolMap(tm) {
			hasWebSearch = true
			continue
		}

		var name, desc string
		var params any

		// 检查是否为 custom 类型工具 (MCP)
		toolType, _ := tm["type"].(string)
		if toolType == "custom" {
			// Custom 格式: 从 custom 字段获取 description 和 input_schema
			custom, ok := tm["custom"].(map[string]any)
			if !ok {
				continue
			}
			name, _ = tm["name"].(string)
			desc, _ = custom["description"].(string)
			params = custom["input_schema"]
		} else {
			// 标准格式: 从顶层字段获取
			name, _ = tm["name"].(string)
			desc, _ = tm["description"].(string)
			params = tm["input_schema"]
		}

		if name == "" {
			continue
		}

		// 为 nil params 提供默认值
		if params == nil {
			params = map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			}
		}
		// 清理 JSON Schema
		cleanedParams := cleanToolSchema(params)

		funcDecls = append(funcDecls, map[string]any{
			"name":        name,
			"description": desc,
			"parameters":  cleanedParams,
		})
	}

	out := make([]any, 0, 2)
	if len(funcDecls) > 0 {
		out = append(out, map[string]any{
			"functionDeclarations": funcDecls,
		})
	}
	if hasWebSearch {
		out = append(out, map[string]any{
			"googleSearch": map[string]any{},
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeGeminiRequestForAIStudio(body []byte) []byte {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return body
	}

	tools, ok := payload["tools"].([]any)
	if !ok || len(tools) == 0 {
		return body
	}

	modified := false
	for _, rawTool := range tools {
		tool, ok := rawTool.(map[string]any)
		if !ok {
			continue
		}
		googleSearch, ok := tool["googleSearch"]
		if !ok {
			continue
		}
		if _, exists := tool["google_search"]; exists {
			continue
		}
		tool["google_search"] = googleSearch
		delete(tool, "googleSearch")
		modified = true
	}

	if !modified {
		return body
	}

	normalized, err := json.Marshal(payload)
	if err != nil {
		return body
	}
	return normalized
}

func isClaudeWebSearchToolMap(tool map[string]any) bool {
	toolType, _ := tool["type"].(string)
	// 名为 web_search 的普通 function 仍属于客户端工具；Hermes 等 Chat Completions
	// 客户端会用普通 function 表示其内置运行时工具。只有显式声明为服务端搜索类型的
	// 工具才能提升为 Gemini 的 googleSearch 内置工具。
	return strings.HasPrefix(toolType, "web_search") || toolType == "google_search"
}

// cleanToolSchema 清理工具的 JSON Schema，移除 Gemini 不支持的字段
func cleanToolSchema(schema any) any {
	return cleanToolSchemaNode(schema, true)
}

// vertexSchemaFields 是 Vertex AI v1 Schema 类型的字段，其它关键字会被上游以 400 拒收
// （如 Unknown name "propertyNames"），见 https://docs.cloud.google.com/vertex-ai/docs/reference/rest/v1/Schema
var vertexSchemaFields = map[string]bool{
	"type": true, "format": true, "title": true, "description": true, "nullable": true, "default": true,
	"items": true, "minItems": true, "maxItems": true, "enum": true, "properties": true, "propertyOrdering": true,
	"required": true, "minProperties": true, "maxProperties": true, "minimum": true, "maximum": true,
	"minLength": true, "maxLength": true, "pattern": true, "example": true, "anyOf": true,
	"additionalProperties": true, "ref": true, "defs": true,
}

// vertexSchemaFormats 是同一参考页按类型列出的 format 取值。
var vertexSchemaFormats = map[string]map[string]bool{
	"STRING":  {"email": true, "byte": true, "date": true, "date-time": true, "password": true, "enum": true},
	"NUMBER":  {"float": true, "double": true},
	"INTEGER": {"int32": true, "int64": true},
}

func cleanToolSchemaNode(schema any, schemaNode bool) any {
	if schema == nil {
		return nil
	}

	switch v := schema.(type) {
	case map[string]any:
		if !schemaNode {
			cleaned := make(map[string]any, len(v))
			for key, value := range v {
				cleaned[key] = cleanToolSchemaNode(value, false)
			}
			return cleaned
		}

		cleaned := make(map[string]any)
		dropped := make(map[string]any)
		for key, value := range v {
			// 跳过不支持的字段
			if key == "$schema" || key == "$id" || key == "$ref" ||
				key == "$defs" || key == "definitions" ||
				key == "additionalProperties" || key == "patternProperties" || key == "minLength" ||
				key == "maxLength" || key == "minItems" || key == "maxItems" || key == "exclusiveMinimum" ||
				key == "deprecated" || key == "examples" {
				continue
			}
			// const 在下方折算为 enum。
			if key == "const" {
				continue
			}
			if key == "oneOf" {
				if _, hasAnyOf := v["anyOf"]; !hasAnyOf {
					key = "anyOf"
				}
			}
			if !vertexSchemaFields[key] {
				dropped[key] = value
				continue
			}

			switch key {
			case "properties", "defs":
				if propertySchemas, ok := value.(map[string]any); ok {
					cleanedProperties := make(map[string]any, len(propertySchemas))
					for propertyName, propertySchema := range propertySchemas {
						cleanedProperties[propertyName] = cleanToolSchemaNode(propertySchema, true)
					}
					cleaned[key] = cleanedProperties
				} else {
					cleaned[key] = cleanToolSchemaNode(value, false)
				}
			case "items":
				cleaned[key] = cleanToolSchemaNode(value, true)
			case "anyOf":
				if schemas, ok := value.([]any); ok {
					cleanedSchemas := make([]any, len(schemas))
					for i, childSchema := range schemas {
						cleanedSchemas[i] = cleanToolSchemaNode(childSchema, true)
					}
					cleaned[key] = cleanedSchemas
				} else {
					cleaned[key] = cleanToolSchemaNode(value, false)
				}
			default:
				cleaned[key] = cleanToolSchemaNode(value, false)
			}
		}
		if constValue, exists := v["const"]; exists {
			if stringValue, ok := constValue.(string); ok {
				if originalEnum, hasEnum := v["enum"].([]any); hasEnum {
					intersection := make([]any, 0, 1)
					for _, value := range originalEnum {
						if enumString, ok := value.(string); ok && enumString == stringValue {
							intersection = append(intersection, stringValue)
							break
						}
					}
					cleaned["enum"] = intersection
				} else {
					cleaned["enum"] = []any{stringValue}
				}
				if _, hasType := cleaned["type"]; !hasType {
					cleaned["type"] = "STRING"
				}
			}
			// 非字符串常量不受支持：移除常量并保留原类型，不字符串化或猜测类型。
			delete(cleaned, "const")
		}
		if enum, ok := cleaned["enum"].([]any); ok {
			if normalized, ok := normalizeGeminiEnum(enum); ok {
				cleaned["enum"] = normalized
			} else {
				delete(cleaned, "enum")
			}
		}
		// 规范化 type 字段为大写
		if typeVal, ok := cleaned["type"].(string); ok {
			cleaned["type"] = strings.ToUpper(typeVal)
		} else if typeValues, ok := cleaned["type"].([]any); ok {
			for _, typeValue := range typeValues {
				typeName, ok := typeValue.(string)
				if ok && !strings.EqualFold(typeName, "null") {
					cleaned["type"] = strings.ToUpper(typeName)
					break
				}
			}
			if _, ok := cleaned["type"].([]any); ok {
				delete(cleaned, "type")
			}
		}
		if cleaned["type"] == "INTEGER" {
			if minimum, ok := incrementIntegralSchemaBound(v["exclusiveMinimum"]); ok {
				if existing, exists := cleaned["minimum"]; !exists || schemaNumberLess(existing, minimum) {
					cleaned["minimum"] = minimum
				}
			}
		}
		if format, ok := cleaned["format"].(string); ok {
			typeName, _ := cleaned["type"].(string)
			if !vertexSchemaFormats[typeName][format] {
				dropped["format"] = format
				delete(cleaned, "format")
			}
		}
		// Gemini 要求 type=ARRAY 的 schema 必须带 items。prefixItems 被清理后，
		// 或 items 是数组形式/空对象时，补一个兜底的 items schema，否则上游报
		// `items: missing field`。数组形式的 items 同时记进 description。
		if cleaned["type"] == "ARRAY" {
			if items, ok := cleaned["items"].(map[string]any); !ok || len(items) == 0 {
				if tuple, isTuple := v["items"].([]any); isTuple {
					dropped["items"] = tuple
				}
				cleaned["items"] = map[string]any{"type": "STRING"}
			}
		}
		appendDroppedSchemaConstraints(cleaned, dropped)
		return cleaned
	case []any:
		cleaned := make([]any, len(v))
		for i, item := range v {
			cleaned[i] = cleanToolSchemaNode(item, schemaNode)
		}
		return cleaned
	default:
		return v
	}
}

// normalizeGeminiEnum 将 Gemini 要求的枚举值统一转换为字符串。
// appendDroppedSchemaConstraints 把删掉的关键字以提示写进 description 末尾，模型仍能读到这些约束。
// 按关键字排序，同一份 schema 每次得到相同的请求体。
func appendDroppedSchemaConstraints(schema map[string]any, dropped map[string]any) {
	keys := make([]string, 0, len(dropped))
	for key := range dropped {
		if !strings.HasPrefix(key, "$") {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return
	}
	sort.Strings(keys)
	hints := make([]string, 0, len(keys))
	for _, key := range keys {
		value, isString := dropped[key].(string)
		if !isString {
			encoded, err := json.Marshal(dropped[key])
			if err != nil {
				continue
			}
			value = string(encoded)
		}
		hints = append(hints, key+": "+value)
	}
	hint := "[Constraint: " + strings.Join(hints, ", ") + "]"
	if description, _ := schema["description"].(string); strings.TrimSpace(description) != "" {
		hint = description + " " + hint
	}
	schema["description"] = hint
}

func normalizeGeminiEnum(values []any) ([]any, bool) {
	normalized := make([]any, len(values))
	for i, value := range values {
		if stringValue, ok := value.(string); ok {
			normalized[i] = stringValue
			continue
		}

		switch value.(type) {
		case nil, bool, float32, float64, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, json.Number:
			encoded, err := json.Marshal(value)
			if err != nil {
				return nil, false
			}
			normalized[i] = string(encoded)
		default:
			return nil, false
		}
	}
	return normalized, true
}

// incrementIntegralSchemaBound 将整数独占下界安全地转换为包含下界。
func incrementIntegralSchemaBound(value any) (any, bool) {
	switch v := value.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v != math.Trunc(v) || v+1 <= v {
			return nil, false
		}
		return v + 1, true
	case int:
		if v == math.MaxInt {
			return nil, false
		}
		return v + 1, true
	case int64:
		if v == math.MaxInt64 {
			return nil, false
		}
		return v + 1, true
	case json.Number:
		i, err := v.Int64()
		if err != nil || i == math.MaxInt64 {
			return nil, false
		}
		return json.Number(fmt.Sprintf("%d", i+1)), true
	default:
		return nil, false
	}
}

// schemaNumberLess 比较 cleaner 支持的 JSON 数值表示。
func schemaNumberLess(left, right any) bool {
	leftNumber, leftOK := schemaNumberFloat64(left)
	rightNumber, rightOK := schemaNumberFloat64(right)
	return leftOK && rightOK && leftNumber < rightNumber
}

// schemaNumberFloat64 将 JSON schema 数值转换为可比较的有限浮点数。
func schemaNumberFloat64(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, !math.IsNaN(v) && !math.IsInf(v, 0)
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		n, err := v.Float64()
		return n, err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
	default:
		return 0, false
	}
}

func convertClaudeGenerationConfig(req map[string]any) map[string]any {
	out := make(map[string]any)
	if mt, ok := asInt(req["max_tokens"]); ok && mt > 0 {
		out["maxOutputTokens"] = mt
	}
	if temp, ok := req["temperature"].(float64); ok {
		out["temperature"] = temp
	}
	if topP, ok := req["top_p"].(float64); ok {
		out["topP"] = topP
	}
	if stopSeq, ok := req["stop_sequences"].([]any); ok && len(stopSeq) > 0 {
		out["stopSequences"] = stopSeq
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *GeminiMessagesCompatService) extractImageInputSize(body []byte) string {
	return extractGeminiImageInputSize(body)
}

// 提取原生生成与 Interactions 的图片尺寸，兼容两种命名方式和对象、数组格式。
func extractGeminiImageInputSize(body []byte) string {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return ""
	}
	root := gjson.ParseBytes(body)
	extractFromImageConfig := func(img gjson.Result) string {
		if !img.IsObject() {
			return ""
		}
		for _, sizeKey := range []string{"imageSize", "image_size", "resolution"} {
			if val := strings.TrimSpace(img.Get(sizeKey).String()); val != "" {
				return val
			}
		}
		return ""
	}
	extractFromResponseFormat := func(rf gjson.Result) string {
		if rf.IsObject() {
			return extractFromImageConfig(rf)
		}
		if rf.IsArray() {
			fallback := ""
			found := ""
			rf.ForEach(func(_, item gjson.Result) bool {
				val := extractFromImageConfig(item)
				if val == "" {
					return true
				}
				if strings.EqualFold(strings.TrimSpace(item.Get("type").String()), "image") {
					found = val
					return false
				}
				if fallback == "" {
					fallback = val
				}
				return true
			})
			if found != "" {
				return found
			}
			return fallback
		}
		return ""
	}
	for _, genKey := range []string{"generationConfig", "generation_config"} {
		gen := root.Get(genKey)
		if !gen.IsObject() {
			continue
		}
		for _, imgKey := range []string{"imageConfig", "image_config"} {
			if val := extractFromImageConfig(gen.Get(imgKey)); val != "" {
				return val
			}
		}
		for _, rfKey := range []string{"responseFormat", "response_format"} {
			if val := extractFromResponseFormat(gen.Get(rfKey)); val != "" {
				return val
			}
		}
	}
	for _, imgKey := range []string{"imageConfig", "image_config"} {
		if val := extractFromImageConfig(root.Get(imgKey)); val != "" {
			return val
		}
	}
	for _, rfKey := range []string{"responseFormat", "response_format"} {
		if val := extractFromResponseFormat(root.Get(rfKey)); val != "" {
			return val
		}
	}
	return ""
}

// isVertexSharedCapacity429 仅将无配额明细的共享容量错误识别为请求级退避。
func isVertexSharedCapacity429(body []byte) bool {
	errObj := gjson.GetBytes(body, "error")
	if !errObj.Exists() {
		errObj = gjson.GetBytes(body, "0.error")
	}
	if !errObj.IsObject() {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(errObj.Get("status").String()), "RESOURCE_EXHAUSTED") {
		return false
	}
	if len(errObj.Get("details").Array()) > 0 {
		return false
	}
	msg := strings.ToLower(errObj.Get("message").String())
	if !strings.Contains(msg, "resource exhausted") || !strings.Contains(msg, "try again later") {
		return false
	}
	return !strings.Contains(msg, "quota") && !strings.Contains(msg, "provisioned throughput")
}

// 两种 Gemini 原生入口共用自定义错误码、故障转移和日志策略。
func (s *GeminiMessagesCompatService) nativeUpstreamError(ctx context.Context, c *gin.Context, account *Account, resp *http.Response, respBody []byte, mappedModel, requestID string, checkedPolicy *ErrorPolicyResult, isOAuth bool) error {
	decision := s.applyGeminiUpstreamErrorPolicy(ctx, account, resp.StatusCode, resp.Header, respBody, mappedModel, checkedPolicy)
	if decision.Policy == ErrorPolicyCustomSkipped || decision.Policy == ErrorPolicyPoolBypassed {
		if failoverErr := s.skippedErrorPolicyFailoverError(c, account, resp.StatusCode, respBody, requestID); failoverErr != nil {
			return failoverErr
		}
		if decision.Policy == ErrorPolicyCustomSkipped {
			return s.writeGeminiCustomCodeSkippedError(c, account, resp.StatusCode, requestID, respBody, func() {
				_ = s.writeGoogleError(c, http.StatusInternalServerError, geminiCustomCodeSkippedClientMessage)
			})
		}
		return s.writeGeminiNativeUpstreamError(c, account, resp, respBody, requestID, isOAuth)
	}
	if decision.ShouldReturnGenericError() {
		MarkResponseCommitted(c)
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": gin.H{
				"code":    http.StatusInternalServerError,
				"message": "Upstream gateway error",
				"status":  "INTERNAL",
			},
		})
		return fmt.Errorf("gemini upstream error: %d (not in custom error codes)", resp.StatusCode)
	}
	msg400 := strings.ToLower(strings.TrimSpace(extractUpstreamErrorMessage(respBody)))
	googleConfigError := resp.StatusCode == http.StatusBadRequest && isGoogleProjectConfigError(msg400)
	defaultFailover := googleConfigError || isUpstreamModelNotFoundError(resp.StatusCode, respBody) || s.shouldFailoverGeminiUpstreamError(resp.StatusCode)
	if decision.ShouldFailover(account, resp.StatusCode, defaultFailover) {
		evBody := unwrapIfNeeded(isOAuth, respBody)
		upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(evBody))
		upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
		upstreamDetail := ""
		if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
			maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
			if maxBytes <= 0 {
				maxBytes = 2048
			}
			upstreamDetail = truncateString(string(evBody), maxBytes)
		}
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			Platform:           account.Platform,
			AccountID:          account.ID,
			AccountName:        account.Name,
			UpstreamStatusCode: resp.StatusCode,
			UpstreamRequestID:  requestID,
			Kind:               "failover",
			Message:            upstreamMsg,
			Detail:             upstreamDetail,
			Reason:             upstreamModelNotFoundEventReason(resp.StatusCode, respBody),
		})
		if googleConfigError {
			log.Printf("[Gemini] status=400 google_config_error failover=true upstream_message=%q account=%d", upstreamMsg, account.ID)
		}
		return &UpstreamFailoverError{
			StatusCode:             resp.StatusCode,
			ResponseBody:           evBody,
			RetryableOnSameAccount: decision.RetryableOnSameAccount(account, resp.StatusCode),
		}
	}

	return s.writeGeminiNativeUpstreamError(c, account, resp, respBody, requestID, isOAuth)
}
