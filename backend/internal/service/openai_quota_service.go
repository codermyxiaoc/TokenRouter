package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/model"
	infraerrors "github.com/TokenFlux/TokenRouter/internal/pkg/errors"
	"github.com/TokenFlux/TokenRouter/internal/pkg/tlsfingerprint"
)

// ErrSparkShadowResetNotSupported 表示不允许直接通过 spark 影子账号消耗母账号重置次数。
var ErrSparkShadowResetNotSupported = infraerrors.New(http.StatusConflict, "SPARK_SHADOW_RESET_NOT_SUPPORTED", "spark shadow account does not support credit reset; reset the parent account")

const (
	chatGPTUsagePath            = "/wham/usage"
	chatGPTRateLimitCreditsPath = "/wham/rate-limit-reset-credits"
	chatGPTRateLimitResetPath   = "/wham/rate-limit-reset-credits/consume"
	openaiQuotaUpstreamTimeout  = 20 * time.Second
	openaiQuotaCodexBeta        = "codex-1"
	openaiQuotaCodexOriginator  = "Codex Desktop"
	openaiQuotaCodexLanguageTag = "zh-CN"
	openaiQuotaSecFetchSite     = "none"
	openaiQuotaSecFetchMode     = "no-cors"
	openaiQuotaSecFetchDest     = "empty"
	openaiQuotaResetCreditsKey  = "codex_reset_credit_snapshot"
	openaiQuotaCreditsKey       = "codex_credits_snapshot"
)

// OpenAIRateLimitWindow 描述上游返回的单个限流窗口。
type OpenAIRateLimitWindow struct {
	UsedPercent        float64 `json:"used_percent"`
	LimitWindowSeconds int64   `json:"limit_window_seconds"`
	ResetAfterSeconds  int64   `json:"reset_after_seconds"`
	ResetAt            int64   `json:"reset_at"`
}

// OpenAIRateLimit 描述主窗口和可选的次级窗口限流状态。
type OpenAIRateLimit struct {
	Allowed         bool                   `json:"allowed"`
	LimitReached    bool                   `json:"limit_reached"`
	PrimaryWindow   *OpenAIRateLimitWindow `json:"primary_window,omitempty"`
	SecondaryWindow *OpenAIRateLimitWindow `json:"secondary_window,omitempty"`
}

// OpenAIAdditionalRateLimit 描述上游按功能返回的额外限流信息。
type OpenAIAdditionalRateLimit struct {
	LimitName      string           `json:"limit_name"`
	MeteredFeature string           `json:"metered_feature"`
	RateLimit      *OpenAIRateLimit `json:"rate_limit,omitempty"`
}

// OpenAIRateLimitResetCreditDetail 是暴露给前端的单个重置机会安全明细。
type OpenAIRateLimitResetCreditDetail struct {
	ExpiresAt string `json:"expires_at,omitempty"`
}

// OpenAIRateLimitResetCredits 描述当前可用的重置次数。
type OpenAIRateLimitResetCredits struct {
	AvailableCount int                                `json:"available_count"`
	Credits        []OpenAIRateLimitResetCreditDetail `json:"credits,omitempty"`
}

// OpenAICredits 保存可消费的 Codex 积分余额，独立于重置次数；字符串保留上游小数精度。
type OpenAICredits struct {
	HasCredits bool    `json:"has_credits"`
	Unlimited  bool    `json:"unlimited"`
	Balance    *string `json:"balance"`
}
type openAICreditsSnapshot struct {
	Credits   *OpenAICredits `json:"credits"`
	FetchedAt int64          `json:"fetched_at"`
}

// OpenAIQuotaUsage 是暴露给前端的 /wham/usage 精简结果。
type OpenAIQuotaUsage struct {
	// 仅供本进程定向消费，不把卡号或认证身份带入 DTO 与快照。
	autoResetCandidates   []openAIAutoResetCreditCandidate
	autoResetIdentity     string
	Credits               *OpenAICredits               `json:"credits,omitempty"`
	UserID                string                       `json:"user_id,omitempty"`
	AccountID             string                       `json:"account_id,omitempty"`
	Email                 string                       `json:"email,omitempty"`
	PlanType              string                       `json:"plan_type,omitempty"`
	RateLimit             *OpenAIRateLimit             `json:"rate_limit,omitempty"`
	AdditionalRateLimits  []OpenAIAdditionalRateLimit  `json:"additional_rate_limits,omitempty"`
	RateLimitResetCredits *OpenAIRateLimitResetCredits `json:"rate_limit_reset_credits,omitempty"`
	FetchedAt             int64                        `json:"fetched_at"`
}

// OpenAIQuotaResetCredit 描述被消耗的重置次数元信息。
type OpenAIQuotaResetCredit struct {
	ID              string `json:"id,omitempty"`
	ResetType       string `json:"reset_type,omitempty"`
	Status          string `json:"status,omitempty"`
	GrantedAt       string `json:"granted_at,omitempty"`
	ExpiresAt       string `json:"expires_at,omitempty"`
	RedeemStartedAt string `json:"redeem_started_at,omitempty"`
	RedeemedAt      string `json:"redeemed_at,omitempty"`
}

// OpenAIQuotaResetResult 是 /wham/rate-limit-reset-credits/consume 的精简结果。
type OpenAIQuotaResetResult struct {
	Code         string                  `json:"code"`
	Credit       *OpenAIQuotaResetCredit `json:"credit,omitempty"`
	WindowsReset int                     `json:"windows_reset"`
}

// Applied 仅确认已实际重置窗口的已知结果，不能把 HTTP 200 或无次数当作成功。
// @project-doc docs/interfaces/openai_upstream.md#openai_quota_reset
func (r *OpenAIQuotaResetResult) Applied() bool {
	if r == nil || r.WindowsReset <= 0 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(r.Code)) {
	case "reset", "success", "ok":
		return true
	default:
		return false
	}
}

// OpenAIQuotaService 查询和消耗 OpenAI OAuth 账号的 Codex 限流重置次数。
type OpenAIQuotaService struct {
	referralClient      OpenAIReferralClient
	adminService        AdminService
	httpUpstream        HTTPUpstream
	openAITokenProvider *OpenAITokenProvider
	tlsFPProfileService *TLSFingerprintProfileService
	tlsFPRouterReader   OpenAIOAuthTokenRouterReader
	accountRepo         AccountRepository
	agentIdentityTaskMu sync.Mutex
	agentIdentityWS     agentIdentityWSConnectionInvalidator
}

func NewOpenAIQuotaService(
	adminService AdminService,
	httpUpstream HTTPUpstream,
	openAITokenProvider *OpenAITokenProvider,
	tlsFPProfileService *TLSFingerprintProfileService,
	tlsFPRouterReader OpenAIOAuthTokenRouterReader,
) *OpenAIQuotaService {
	return &OpenAIQuotaService{
		adminService:        adminService,
		httpUpstream:        httpUpstream,
		openAITokenProvider: openAITokenProvider,
		tlsFPProfileService: tlsFPProfileService,
		tlsFPRouterReader:   tlsFPRouterReader,
	}
}

// QueryUsage 查询账号当前上游限流窗口和可用重置次数。
func (s *OpenAIQuotaService) QueryUsage(ctx context.Context, accountID int64) (*OpenAIQuotaUsage, error) {
	return s.queryUsage(ctx, accountID, false)
}

// RefreshUsage 仅管理员显式刷新允许把撤销的登录标记为异常，普通查询、自动用卡和后台探测保持只读。
func (s *OpenAIQuotaService) RefreshUsage(ctx context.Context, accountID int64) (*OpenAIQuotaUsage, error) {
	return s.queryUsage(ctx, accountID, true)
}

// 普通 401 可能只需刷新，只识别明确撤销的错误。
func quotaTokenRevoked(body []byte) bool {
	switch extractUpstreamErrorCode(body) {
	case "token_revoked", "token_invalidated":
		return true
	case "":
		return strings.HasPrefix(strings.ToLower(strings.TrimSpace(extractUpstreamErrorMessage(body))), "encountered invalidated oauth token")
	default:
		return false
	}
}

type openAIQuotaAuthErrorRepository interface {
	SetOpenAIOAuthErrorIfCredentialsUnchanged(ctx context.Context, id int64, credentials map[string]any, proxyID *int64, message string) (bool, error)
}

func (s *OpenAIQuotaService) quotaTokenRevokedError(ctx context.Context, owner *Account, accessToken string) error {
	const message = "Token revoked (401): OpenAI OAuth authorization is invalid. Please reauthorize this account."
	upstreamErr := infraerrors.New(http.StatusUnauthorized, "OPENAI_QUOTA_UPSTREAM_ERROR", message)
	// 缓存令牌可能已过期，写入时再原子核对网络请求前的凭据快照。
	if owner == nil || !owner.IsOpenAIOAuth() || owner.Status != StatusActive ||
		accessToken == "" || owner.GetOpenAIAccessToken() != accessToken {
		return upstreamErr
	}
	repo, ok := s.accountRepo.(openAIQuotaAuthErrorRepository)
	if !ok {
		slog.Warn("openai_quota_conditional_error_update_unavailable", "account_id", owner.ID)
		return upstreamErr
	}
	ctx, cancel := openAIAccountStateContext(ctx)
	defer cancel()
	applied, err := repo.SetOpenAIOAuthErrorIfCredentialsUnchanged(ctx, owner.ID, owner.Credentials, owner.ProxyID, message)
	if err != nil {
		slog.Warn("openai_quota_set_error_failed", "account_id", owner.ID, "error", err)
		return upstreamErr
	}
	if !applied {
		return upstreamErr
	}
	if provider := s.openAITokenProvider; provider != nil {
		if provider.runtimeBlocker != nil {
			provider.runtimeBlocker.BlockAccountScheduling(owner, time.Time{}, "token_revoked")
		}
		if provider.tokenCache != nil {
			_ = provider.tokenCache.DeleteAccessToken(ctx, OpenAITokenCacheKey(owner))
		}
	}
	return upstreamErr.WithMetadata(map[string]string{"account_error_id": strconv.FormatInt(owner.ID, 10)})
}

func (s *OpenAIQuotaService) queryUsage(ctx context.Context, accountID int64, refresh bool) (*OpenAIQuotaUsage, error) {
	accountCtx, err := s.prepareAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	accountCtx.refresh = refresh
	raw, err := s.getJSON(ctx, accountCtx, chatGPTUsagePath, map[string]string{
		"supports_rewardless_invites": codexInviteResetSupportsRewardless,
	})
	if err != nil {
		return nil, err
	}

	var usage OpenAIQuotaUsage
	if err := remarshalOpenAIQuotaPayload(raw, &usage); err != nil {
		return nil, err
	}
	usage.FetchedAt = time.Now().Unix()
	usage.autoResetIdentity = quotaAutoResetIdentity(accountCtx.account)
	details := s.queryResetCreditDetails(ctx, accountCtx)
	if details != nil {
		hasDetailCount := details.AvailableCount != nil
		if usage.RateLimitResetCredits == nil {
			usage.RateLimitResetCredits = &OpenAIRateLimitResetCredits{}
		}
		if details.CreditListPresent {
			if len(details.AutoResetCandidates) == details.AvailableCreditCount {
				usage.autoResetCandidates = details.AutoResetCandidates
			}
			usage.RateLimitResetCredits.Credits = details.Credits
		}
		switch {
		case hasDetailCount:
			usage.RateLimitResetCredits.AvailableCount = *details.AvailableCount
		case details.CreditListPresent:
			usage.RateLimitResetCredits.AvailableCount = details.AvailableCreditCount
		}
	}
	return &usage, nil
}

// CacheResetCreditsSnapshot 保存显式查询得到的完整重置次数快照。
// 正数次数必须附带到期明细，否则保留旧缓存，避免前端长期展示无法自然失效的次数。
func (s *OpenAIQuotaService) CacheResetCreditsSnapshot(ctx context.Context, accountID int64, credits *OpenAIRateLimitResetCredits) error {
	return s.cacheResetCreditsSnapshot(ctx, accountID, credits, nil)
}

// CachePostResetSnapshot 保存重置后观察到的 credits 与用量窗口。
func (s *OpenAIQuotaService) CachePostResetSnapshot(ctx context.Context, accountID int64, usage *OpenAIQuotaUsage) error {
	if usage == nil {
		return s.cacheResetCreditsSnapshot(ctx, accountID, nil, nil)
	}
	updates := buildOpenAIAutoResetUsageUpdates(usage, time.Now())
	if updates == nil {
		updates = make(map[string]any)
	}
	updates[openaiQuotaCreditsKey] = openAICreditsSnapshot{Credits: usage.Credits, FetchedAt: usage.FetchedAt}
	return s.cacheResetCreditsSnapshot(
		ctx,
		accountID,
		usage.RateLimitResetCredits,
		updates,
	)
}

// buildOpenAIAutoResetUsageUpdates 将重置后 5 小时/7 天窗口写入账号缓存，
// 使下一次列表查询直接展示新配额而无需再次访问上游。
func buildOpenAIAutoResetUsageUpdates(usage *OpenAIQuotaUsage, now time.Time) map[string]any {
	if usage == nil || usage.RateLimit == nil {
		return nil
	}
	snapshot := &OpenAICodexUsageSnapshot{UpdatedAt: now.UTC().Format(time.RFC3339)}
	applyWindow := func(window *OpenAIRateLimitWindow, primary bool) {
		if window == nil {
			return
		}
		used := window.UsedPercent
		resetAfter := int(window.ResetAfterSeconds)
		if window.ResetAt > 0 {
			resetAfter = max(0, int(window.ResetAt-now.Unix()))
		}
		windowMinutes := int(window.LimitWindowSeconds / 60)
		if primary {
			snapshot.PrimaryUsedPercent = &used
			snapshot.PrimaryResetAfterSeconds = &resetAfter
			snapshot.PrimaryWindowMinutes = &windowMinutes
		} else {
			snapshot.SecondaryUsedPercent = &used
			snapshot.SecondaryResetAfterSeconds = &resetAfter
			snapshot.SecondaryWindowMinutes = &windowMinutes
		}
	}
	applyWindow(usage.RateLimit.PrimaryWindow, true)
	applyWindow(usage.RateLimit.SecondaryWindow, false)
	return buildCodexUsageExtraUpdates(snapshot, now)
}

func (s *OpenAIQuotaService) cacheResetCreditsSnapshot(ctx context.Context, accountID int64, credits *OpenAIRateLimitResetCredits, updates map[string]any) error {
	if credits == nil || (credits.AvailableCount > 0 && len(credits.Credits) == 0) {
		return infraerrors.New(
			http.StatusBadGateway,
			"OPENAI_QUOTA_RESET_CREDITS_REFRESH_FAILED",
			"failed to refresh reset-credit expiration details; cached data was preserved",
		)
	}
	if s == nil || s.accountRepo == nil {
		return infraerrors.InternalServer("OPENAI_QUOTA_NOT_CONFIGURED", "openai quota cache repository is not configured")
	}
	if updates == nil {
		updates = make(map[string]any, 1)
	}
	updates[openaiQuotaResetCreditsKey] = credits
	if err := s.accountRepo.UpdateExtra(ctx, accountID, updates); err != nil {
		return infraerrors.New(
			http.StatusInternalServerError,
			"OPENAI_QUOTA_CACHE_WRITE_FAILED",
			"failed to cache reset-credit details",
		).WithCause(err)
	}
	return nil
}

func (s *OpenAIQuotaService) queryResetCreditDetails(ctx context.Context, accountCtx *openAIQuotaAccountContext) *openAIRateLimitResetCreditDetails {
	raw, err := s.getJSONRaw(ctx, accountCtx, chatGPTRateLimitCreditsPath, nil)
	if err != nil {
		slog.Warn("openai_quota_reset_credit_details_failed", "account_id", accountCtx.account.ID, "error", err)
		return nil
	}
	details, err := parseOpenAIRateLimitResetCreditDetails(raw)
	if err != nil {
		slog.Warn("openai_quota_reset_credit_details_parse_failed", "account_id", accountCtx.account.ID, "error", err)
		// 列表解析失败时只接受独立有效的可用次数，列表本身仍保持 fail-closed。
		if details.AvailableCount == nil {
			return nil
		}
	}
	if details.AvailableCount == nil && !details.CreditListPresent {
		return nil
	}
	return &details
}

// ResetCredit 消耗一次限流窗口重置次数。
func (s *OpenAIQuotaService) ResetCredit(ctx context.Context, accountID int64) (*OpenAIQuotaResetResult, error) {
	account, err := s.loadQuotaAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	// 影子账号共享母账号凭据和额度，重置次数必须显式在母账号上操作，避免误把影子操作扩散到全局额度。
	if account.IsShadow() {
		return nil, ErrSparkShadowResetNotSupported
	}
	accountCtx, err := s.prepareAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	redeemRequestID, err := generateOpenAIQuotaRedeemRequestID()
	if err != nil {
		return nil, infraerrors.Newf(http.StatusInternalServerError, "OPENAI_QUOTA_REDEEM_ID_FAILED", "failed to generate redeem id: %v", err)
	}

	payload := map[string]any{"redeem_request_id": redeemRequestID}
	// 明细齐全时优先消耗最早到期的卡；明细不可用时保留上游自动选择。
	if id := earliestOpenAIResetCreditID(s.queryResetCreditDetails(ctx, accountCtx)); id != "" {
		payload["credit_id"] = id
	}
	return s.consumeResetCredit(ctx, accountID, accountCtx, payload)
}

// 同一行可以重新授权到不同工作区，消费前比较本次额度查询使用的上游身份。
func quotaAutoResetIdentity(a *Account) string {
	if a == nil {
		return ""
	}
	return a.GetChatGPTAccountID() + "|" + a.GetCredential("organization_id")
}

// ResetCreditTargeted 仅供后台使用，丢失目标或授权时禁止回退为上游自选。
func (s *OpenAIQuotaService) ResetCreditTargeted(ctx context.Context, accountID int64, creditID, redeemRequestID string) (*OpenAIQuotaResetResult, error) {
	identity, ok := ctx.Value(openAIAutoResetContextKey{}).(string)
	if !ok || identity == "" || strings.TrimSpace(creditID) == "" || strings.TrimSpace(redeemRequestID) == "" {
		return nil, infraerrors.BadRequest("OPENAI_QUOTA_TARGETED_RESET_INVALID", "missing automatic reset target")
	}
	accountCtx, err := s.prepareAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	a := accountCtx.account
	if a.ID != accountID || !autoResetAccountActive(a) || !ResolveOpenAIAutoResetCreditConfig(a).Enabled || quotaAutoResetIdentity(a) != identity {
		return nil, infraerrors.Conflict("OPENAI_AUTO_RESET_DISABLED", "automatic reset account changed")
	}
	return s.consumeResetCredit(ctx, accountID, accountCtx, map[string]any{"credit_id": creditID, "redeem_request_id": redeemRequestID})
}

// 手动与自动兑换共用认证、路由、代理、上游协议和结果判定。
func (s *OpenAIQuotaService) consumeResetCredit(ctx context.Context, accountID int64, accountCtx *openAIQuotaAccountContext, payload map[string]any) (*OpenAIQuotaResetResult, error) {
	raw, err := s.postJSON(ctx, accountCtx, chatGPTRateLimitResetPath, payload)
	if err != nil {
		return nil, err
	}

	var result OpenAIQuotaResetResult
	if err := remarshalOpenAIQuotaPayload(raw, &result); err != nil {
		return nil, err
	}
	slog.Info("openai_quota_reset_result",
		"account_id", accountID,
		"code", result.Code,
		"windows_reset", result.WindowsReset,
		"applied", result.Applied(),
	)
	return &result, nil
}

type openAIQuotaAccountContext struct {
	refresh    bool
	account    *Account
	token      string
	proxyURL   string
	userAgent  string
	tlsProfile *tlsfingerprint.Profile
}

func (s *OpenAIQuotaService) prepareAccount(ctx context.Context, accountID int64) (*openAIQuotaAccountContext, error) {
	if s == nil || s.adminService == nil || s.httpUpstream == nil {
		return nil, infraerrors.InternalServer("OPENAI_QUOTA_NOT_CONFIGURED", "openai quota service is not configured")
	}
	account, err := s.loadQuotaAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if !account.IsOpenAIOAuth() {
		return nil, infraerrors.BadRequest("OPENAI_QUOTA_UNSUPPORTED_ACCOUNT", "only OpenAI OAuth accounts support quota reset")
	}

	if account.IsShadow() {
		parent, resolveErr := s.loadQuotaAccount(ctx, *account.ParentAccountID)
		if resolveErr != nil {
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_SHADOW_RESOLVE_FAILED", "failed to resolve shadow account: %v", resolveErr)
		}
		if parent.IsShadow() {
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_SHADOW_RESOLVE_FAILED", "spark shadow parent %d is itself a shadow", parent.ID)
		}
		if !parent.IsOpenAIOAuth() {
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_SHADOW_RESOLVE_FAILED", "spark shadow parent %d is not OpenAI OAuth", parent.ID)
		}
		account = parent
	}

	if strings.TrimSpace(account.GetChatGPTAccountID()) == "" && strings.TrimSpace(account.GetCredential("organization_id")) == "" {
		return nil, infraerrors.BadRequest("OPENAI_QUOTA_MISSING_ACCOUNT_ID", "chatgpt_account_id is missing; please re-authorize this account")
	}

	token := ""
	if !account.IsOpenAIAgentIdentity() && s.openAITokenProvider != nil {
		token, err = s.openAITokenProvider.GetAccessToken(ctx, account)
		if err != nil {
			return nil, err
		}
	}
	if !account.IsOpenAIAgentIdentity() && strings.TrimSpace(token) == "" {
		token = account.GetOpenAIAccessToken()
	}
	if !account.IsOpenAIAgentIdentity() && strings.TrimSpace(token) == "" {
		return nil, infraerrors.BadRequest("OPENAI_QUOTA_MISSING_TOKEN", "missing OpenAI OAuth access token")
	}

	proxyURL := ""
	if account.ProxyID != nil {
		proxy, proxyErr := s.adminService.GetProxy(ctx, *account.ProxyID)
		if proxyErr != nil {
			return nil, proxyErr
		}
		if proxy != nil {
			proxyURL = proxy.URL()
		}
	}

	router := s.resolveRuntimeRouter(account)
	return &openAIQuotaAccountContext{
		account:    account,
		token:      token,
		proxyURL:   proxyURL,
		userAgent:  s.resolveUserAgent(router),
		tlsProfile: s.resolveTLSProfile(account, router),
	}, nil
}

func (s *OpenAIQuotaService) loadQuotaAccount(ctx context.Context, accountID int64) (*Account, error) {
	if s == nil || s.adminService == nil {
		return nil, infraerrors.InternalServer("OPENAI_QUOTA_NOT_CONFIGURED", "openai quota service is not configured")
	}
	account, err := s.adminService.GetAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if account == nil {
		return nil, infraerrors.NotFound("ACCOUNT_NOT_FOUND", "account not found")
	}
	return account, nil
}

func (s *OpenAIQuotaService) resolveRuntimeRouter(account *Account) *model.TLSFingerprintRouter {
	if account == nil || s == nil || s.tlsFPRouterReader == nil {
		return nil
	}
	router := s.tlsFPRouterReader.GetRuntimeRouter(account.GetTLSFingerprintRouterID())
	if router == nil || !router.Enabled {
		return nil
	}
	return router
}

func (s *OpenAIQuotaService) resolveUserAgent(router *model.TLSFingerprintRouter) string {
	if router != nil {
		// 限流重置走 Codex Desktop 后台接口，复用邀请重置专用 UA 配置。
		if userAgent := strings.TrimSpace(router.CodexInviteResetUserAgent); userAgent != "" {
			return userAgent
		}
	}
	return codexInviteResetDefaultUserAgent
}

func (s *OpenAIQuotaService) resolveTLSProfile(account *Account, router *model.TLSFingerprintRouter) *tlsfingerprint.Profile {
	if s == nil || s.tlsFPProfileService == nil {
		return nil
	}
	if router != nil && router.CodexInviteResetTLSFingerprintProfileID != nil {
		if profile, ok := s.tlsFPProfileService.ResolveTokenTLSProfileByID(*router.CodexInviteResetTLSFingerprintProfileID); ok {
			return profile
		}
	}
	return s.tlsFPProfileService.ResolveTLSProfile(account)
}

func (s *OpenAIQuotaService) getJSON(ctx context.Context, accountCtx *openAIQuotaAccountContext, path string, query map[string]string) (map[string]any, error) {
	target, err := buildCodexInviteResetURL(path, query)
	if err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, openaiQuotaUpstreamTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	expectedTaskID, err := s.applyHeaders(req, accountCtx)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "failed to build upstream authentication: %v", err)
	}
	return s.doJSON(req, accountCtx, expectedTaskID)
}

// getJSONRaw 获取未经对象反序列化的 JSON，供明细接口兼容数组等顶层结构。
func (s *OpenAIQuotaService) getJSONRaw(ctx context.Context, accountCtx *openAIQuotaAccountContext, path string, query map[string]string) ([]byte, error) {
	target, err := buildCodexInviteResetURL(path, query)
	if err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, openaiQuotaUpstreamTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	expectedTaskID, err := s.applyHeaders(req, accountCtx)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "failed to build upstream authentication: %v", err)
	}
	return s.doJSONRaw(req, accountCtx, expectedTaskID)
}

func (s *OpenAIQuotaService) postJSON(ctx context.Context, accountCtx *openAIQuotaAccountContext, path string, body map[string]any) (map[string]any, error) {
	target, err := buildCodexInviteResetURL(path, nil)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, openaiQuotaUpstreamTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	expectedTaskID, err := s.applyHeaders(req, accountCtx)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "failed to build upstream authentication: %v", err)
	}
	return s.doJSON(req, accountCtx, expectedTaskID)
}

// applyHeaders 每次调用都重新生成 Agent Assertion，并返回签名实际使用的 task ID。
func (s *OpenAIQuotaService) applyHeaders(req *http.Request, accountCtx *openAIQuotaAccountContext) (string, error) {
	if req == nil || accountCtx == nil || accountCtx.account == nil {
		return "", errors.New("openai quota request context is unavailable")
	}
	*req = *req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
	req.Host = "chatgpt.com"
	expectedTaskID := ""
	if accountCtx.account.IsOpenAIAgentIdentity() {
		authHeaders, signedTaskID, err := buildAgentIdentityAuthenticationHeadersWithTask(req.Context(), s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, accountCtx.account)
		if err != nil {
			return "", err
		}
		expectedTaskID = signedTaskID
		req.Header.Set("Authorization", authHeaders.Get("Authorization"))
	} else {
		req.Header.Set("Authorization", "Bearer "+accountCtx.token)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("OpenAI-Beta", openaiQuotaCodexBeta)
	req.Header.Set("OAI-Language", openaiQuotaCodexLanguageTag)
	req.Header.Set("originator", openaiQuotaCodexOriginator)
	req.Header.Set("X-OpenAI-Attach-Auth", "1")
	req.Header.Set("X-OpenAI-Attach-Integrity-State", "1")
	req.Header.Set("User-Agent", accountCtx.userAgent)
	req.Header.Set("sec-fetch-site", openaiQuotaSecFetchSite)
	req.Header.Set("sec-fetch-mode", openaiQuotaSecFetchMode)
	req.Header.Set("sec-fetch-dest", openaiQuotaSecFetchDest)
	req.Header.Set("priority", "u=4, i")
	setOpenAIChatGPTAccountHeaders(req.Header, accountCtx.account)
	return expectedTaskID, nil
}

func (s *OpenAIQuotaService) doJSON(req *http.Request, accountCtx *openAIQuotaAccountContext, expectedTaskID string) (map[string]any, error) {
	body, err := s.doJSONRaw(req, accountCtx, expectedTaskID)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return map[string]any{}, nil
	}

	var result map[string]any
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decode openai quota response: %w", err)
	}
	return result, nil
}

// doJSONRaw 执行请求并保留原始响应；Agent task 失效时最多注册并重放一次。
func (s *OpenAIQuotaService) doJSONRaw(req *http.Request, accountCtx *openAIQuotaAccountContext, expectedTaskID string) ([]byte, error) {
	for recovered := false; ; {
		// Agent Identity 重新签发任务后的重试也要重新核对自动兑换授权。
		if identity, ok := req.Context().Value(openAIAutoResetContextKey{}).(string); ok && req.Method == http.MethodPost {
			current, readErr := s.loadQuotaAccount(req.Context(), accountCtx.account.ID)
			if readErr != nil {
				return nil, readErr
			}
			if !autoResetAccountActive(current) || !ResolveOpenAIAutoResetCreditConfig(current).Enabled || quotaAutoResetIdentity(current) != identity {
				return nil, infraerrors.Conflict("OPENAI_AUTO_RESET_DISABLED", "automatic reset account changed")
			}
		}
		resp, err := s.httpUpstream.DoWithTLS(req, accountCtx.proxyURL, accountCtx.account.ID, accountCtx.account.Concurrency, accountCtx.tlsProfile)
		if err != nil {
			return nil, err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, openAIUpstreamErrorBodyReadLimit))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
			return body, nil
		}
		if !recovered && accountCtx.account.IsOpenAIAgentIdentity() && isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, body) {
			if err := ensureAgentIdentityTaskForAccount(req.Context(), s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, accountCtx.account, expectedTaskID); err != nil {
				return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "agent identity task recovery failed: %v", err)
			}
			retryReq, err := cloneOpenAIQuotaRequest(req)
			if err != nil {
				return nil, err
			}
			refreshedTaskID, err := s.applyHeaders(retryReq, accountCtx)
			if err != nil {
				return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "failed to refresh upstream authentication: %v", err)
			}
			req = retryReq
			expectedTaskID = refreshedTaskID
			recovered = true
			continue
		}
		if resp.StatusCode == http.StatusUnauthorized && strings.HasSuffix(req.URL.Path, chatGPTUsagePath) && quotaTokenRevoked(body) {
			if accountCtx.refresh && !accountCtx.account.IsOpenAIAgentIdentity() {
				return nil, s.quotaTokenRevokedError(req.Context(), accountCtx.account, accountCtx.token)
			}
			return nil, infraerrors.New(http.StatusUnauthorized, "OPENAI_QUOTA_UPSTREAM_ERROR", "OpenAI OAuth authorization is invalid. Please reauthorize this account.")
		}
		redactedBody := redactAgentIdentitySensitiveBodyForAccount(req.Context(), s.accountRepo, accountCtx.account, body)
		message := strings.TrimSpace(string(redactedBody))
		if message == "" {
			message = http.StatusText(resp.StatusCode)
		}
		if ctxValue := req.Context().Value(openAIAutoResetContextKey{}); ctxValue != nil {
			// 自动查询和兑换不记录可能带卡号的上游原文。
			return nil, infraerrors.Newf(mapOpenAIQuotaUpstreamStatus(resp.StatusCode), "OPENAI_QUOTA_UPSTREAM_ERROR", "openai quota upstream returned %d", resp.StatusCode)
		}
		slog.Warn("openai_quota_upstream_failed", "account_id", accountCtx.account.ID, "status", resp.StatusCode, "body", truncate(message, 240))
		return nil, infraerrors.Newf(mapOpenAIQuotaUpstreamStatus(resp.StatusCode), "OPENAI_QUOTA_UPSTREAM_ERROR", "openai quota upstream returned %d: %s", resp.StatusCode, message)
	}
}

// cloneOpenAIQuotaRequest 为一次性恢复重放复制请求体和请求头。
func cloneOpenAIQuotaRequest(req *http.Request) (*http.Request, error) {
	if req == nil {
		return nil, errors.New("openai quota request is nil")
	}
	cloned := req.Clone(req.Context())
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, fmt.Errorf("clone openai quota request body: %w", err)
		}
		cloned.Body = body
	} else if req.Body != nil && req.Body != http.NoBody {
		return nil, errors.New("openai quota request body cannot be replayed")
	}
	return cloned, nil
}

func remarshalOpenAIQuotaPayload(raw map[string]any, target any) error {
	encoded, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(encoded, target)
}

func generateOpenAIQuotaRedeemRequestID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	hexStr := hex.EncodeToString(b)
	return fmt.Sprintf("%s-%s-%s-%s-%s", hexStr[0:8], hexStr[8:12], hexStr[12:16], hexStr[16:20], hexStr[20:]), nil
}

// buildCodexSparkWindowExtraUpdates 从 /wham/usage 的 additional_rate_limits 中提取 Codex Spark 窗口。
// 返回的 key 复用普通 codex_* 命名，影子账号自己的 Extra 可直接被调度层和前端读取。
func buildCodexSparkWindowExtraUpdates(usage *OpenAIQuotaUsage, now time.Time) map[string]any {
	if usage == nil {
		return nil
	}
	var spark *OpenAIRateLimit
	for i := range usage.AdditionalRateLimits {
		a := usage.AdditionalRateLimits[i]
		if a.MeteredFeature == "codex_bengalfox" {
			spark = a.RateLimit
			break
		}
	}
	if spark == nil {
		return nil
	}

	// 复用普通 Codex 探测的窗口归一化逻辑，保证 primary/secondary 到 5h/7d 的映射一致。
	snap := &OpenAICodexUsageSnapshot{}
	if w := spark.PrimaryWindow; w != nil {
		p := w.UsedPercent
		snap.PrimaryUsedPercent = &p
		ra := int(w.ResetAfterSeconds)
		snap.PrimaryResetAfterSeconds = &ra
		wm := int(w.LimitWindowSeconds / 60)
		snap.PrimaryWindowMinutes = &wm
	}
	if w := spark.SecondaryWindow; w != nil {
		p := w.UsedPercent
		snap.SecondaryUsedPercent = &p
		ra := int(w.ResetAfterSeconds)
		snap.SecondaryResetAfterSeconds = &ra
		wm := int(w.LimitWindowSeconds / 60)
		snap.SecondaryWindowMinutes = &wm
	}

	normalized := snap.Normalize()
	if normalized == nil {
		return nil
	}

	updates := make(map[string]any)
	if normalized.Used5hPercent != nil {
		updates["codex_5h_used_percent"] = *normalized.Used5hPercent
	}
	if normalized.Reset5hSeconds != nil {
		updates["codex_5h_reset_after_seconds"] = *normalized.Reset5hSeconds
	}
	if normalized.Window5hMinutes != nil {
		updates["codex_5h_window_minutes"] = *normalized.Window5hMinutes
	}
	if normalized.Used7dPercent != nil {
		updates["codex_7d_used_percent"] = *normalized.Used7dPercent
	}
	if normalized.Reset7dSeconds != nil {
		updates["codex_7d_reset_after_seconds"] = *normalized.Reset7dSeconds
	}
	if normalized.Window7dMinutes != nil {
		updates["codex_7d_window_minutes"] = *normalized.Window7dMinutes
	}
	if r := codexResetAtRFC3339(now, normalized.Reset5hSeconds); r != nil {
		updates["codex_5h_reset_at"] = *r
	}
	if r := codexResetAtRFC3339(now, normalized.Reset7dSeconds); r != nil {
		updates["codex_7d_reset_at"] = *r
	}
	if len(updates) == 0 {
		return nil
	}
	updates["codex_usage_updated_at"] = now.Format(time.RFC3339)
	return updates
}

func mapOpenAIQuotaUpstreamStatus(status int) int {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return status
	case status == http.StatusTooManyRequests:
		return http.StatusTooManyRequests
	case status >= 400 && status < 500:
		return http.StatusBadGateway
	case status >= 500:
		return http.StatusBadGateway
	default:
		return http.StatusBadGateway
	}
}

// CacheCreditsSnapshot 保存当前查询行的积分；上游未提供时明确清除旧余额，不能伪造零。
func (s *OpenAIQuotaService) CacheCreditsSnapshot(ctx context.Context, accountID int64, usage *OpenAIQuotaUsage) error {
	if usage == nil {
		return infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_EMPTY_USAGE", "openai quota query returned an empty result")
	}
	updates := map[string]any{openaiQuotaCreditsKey: openAICreditsSnapshot{Credits: usage.Credits, FetchedAt: usage.FetchedAt}}
	if s.accountRepo != nil {
		return s.accountRepo.UpdateExtra(ctx, accountID, updates)
	}
	if s.adminService != nil {
		return s.adminService.UpdateAccountExtra(ctx, accountID, updates)
	}
	return infraerrors.New(http.StatusServiceUnavailable, "OPENAI_QUOTA_NOT_CONFIGURED", "quota service is unavailable")
}
