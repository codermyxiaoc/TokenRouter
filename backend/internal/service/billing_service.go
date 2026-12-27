package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/TokenFlux/TokenRouter/internal/pkg/claude"
	"github.com/TokenFlux/TokenRouter/internal/pkg/timezone"
	"github.com/TokenFlux/TokenRouter/internal/pkg/xai"
)

// APIKeyRateLimitCacheData holds rate limit usage data cached in Redis.
type APIKeyRateLimitCacheData struct {
	Usage5h  float64 `json:"usage_5h"`
	Usage1d  float64 `json:"usage_1d"`
	Usage7d  float64 `json:"usage_7d"`
	Window5h int64   `json:"window_5h"` // unix timestamp, 0 = not started
	Window1d int64   `json:"window_1d"`
	Window7d int64   `json:"window_7d"`
}

// UserPlatformQuotaKey 标识一个 user×platform，用于脏集出入与批量读。
type UserPlatformQuotaKey struct {
	UserID   int64
	Platform string
}

// UserPlatformQuotaCacheEntry Redis hash 反序列化结果。
//
// SchemaVersion 用于向后兼容：
//   - 0（旧 entry，无 SchemaVersion 字段）→ 视为 cache MISS，强制 refresh
//   - 1（当前版本）→ 包含 limits 和 window_start，可免 DB 查询
//
// limit 字段为 nil 表示"无限额"（DB 中对应列为 NULL）。
const UserPlatformQuotaCacheSchemaV1 = int64(1)

type UserPlatformQuotaCacheEntry struct {
	DailyUsageUSD   float64
	WeeklyUsageUSD  float64
	MonthlyUsageUSD float64
	Version         int64
	SchemaVersion   int64

	// 以下字段仅在 SchemaVersion >= 1 时有效
	DailyLimitUSD   *float64
	WeeklyLimitUSD  *float64
	MonthlyLimitUSD *float64

	DailyWindowStart   *time.Time
	WeeklyWindowStart  *time.Time
	MonthlyWindowStart *time.Time
}

// BillingCache defines cache operations for billing service
type BillingCache interface {
	// Balance operations
	GetUserBalance(ctx context.Context, userID int64) (float64, error)
	SetUserBalance(ctx context.Context, userID int64, balance float64) error
	DeductUserBalance(ctx context.Context, userID int64, amount float64) error
	InvalidateUserBalance(ctx context.Context, userID int64) error

	// API Key rate limit operations
	GetAPIKeyRateLimit(ctx context.Context, keyID int64) (*APIKeyRateLimitCacheData, error)
	SetAPIKeyRateLimit(ctx context.Context, keyID int64, data *APIKeyRateLimitCacheData) error
	UpdateAPIKeyRateLimitUsage(ctx context.Context, keyID int64, cost float64) error
	InvalidateAPIKeyRateLimit(ctx context.Context, keyID int64) error

	// user × platform quota 缓存
	GetUserPlatformQuotaCache(ctx context.Context, userID int64, platform string) (*UserPlatformQuotaCacheEntry, bool, error)
	SetUserPlatformQuotaCache(ctx context.Context, userID int64, platform string, entry *UserPlatformQuotaCacheEntry, ttl time.Duration) error
	DeleteUserPlatformQuotaCache(ctx context.Context, userID int64, platform string) error
	// IncrUserPlatformQuotaUsageCache 在缓存命中时累加用量；缓存未命中（key 不存在）静默返回 nil。
	// markDirty=true 时将该 key 的 member 写入 Redis 脏集，供 flusher 批量回写 DB。
	IncrUserPlatformQuotaUsageCache(ctx context.Context, userID int64, platform string, cost float64, ttl time.Duration, markDirty bool) error

	// 脏集读写，供 flusher 使用。
	PopDirtyUserPlatformQuotaKeys(ctx context.Context, n int) ([]UserPlatformQuotaKey, error)
	ReaddDirtyUserPlatformQuotaKeys(ctx context.Context, keys []UserPlatformQuotaKey) error
	BatchGetUserPlatformQuotaCache(ctx context.Context, keys []UserPlatformQuotaKey) ([]*UserPlatformQuotaCacheEntry, error)
}

// ModelPricing 模型价格配置（per-token价格，与LiteLLM格式一致）
type ModelPricing struct {
	aliasTarget                        string  // 目录别名的计费目标，渠道价不使用此字段。
	UltrafastMultiplier                float64 // 模型专属 Ultrafast 倍率，不复用渠道普通 Fast 倍率。
	InputPricePerToken                 float64 // 每token输入价格 (USD)
	InputPricePerTokenPriority         float64 // priority service tier 下每token输入价格 (USD)
	ImageInputPricePerToken            float64 // 图片输入 token 价格 (USD)，为 0 时回退到普通输入价格
	ImageCacheReadPricePerToken        float64 // 图片缓存输入价格；无独立价格时沿用缓存读取价。
	OutputPricePerToken                float64 // 每token输出价格 (USD)
	OutputPricePerTokenPriority        float64 // priority service tier 下每token输出价格 (USD)
	CacheCreationPricePerToken         float64 // 缓存创建每token价格 (USD)
	CacheCreationPricePerTokenPriority float64 // priority service tier 下缓存创建每token价格 (USD)
	CacheCreationPriceExplicit         bool    // 运营者显式设置的统一写入价，也适用于未单独定价的 12h 写入。
	// 目录中的普通写入价可为零，但不会取消模型的 12h 定价规则。
	catalogCacheWritePriceExplicit bool
	// priceOverrides 保留 override_file 的字段来源，供模型价格策略使用。
	priceOverrides                 tokenPriceOverrides
	cacheCreationPriorityDerived   bool    // priority 缓存写价是否由 Fast 兜底策略推导
	CacheReadPricePerToken         float64 // 缓存读取每token价格 (USD)
	CacheReadPricePerTokenPriority float64 // priority service tier 下缓存读取每token价格 (USD)
	// 新型号目录允许显式设置免费的 Fast 档，不能按未配置回退到普通价。
	InputPricePerTokenPriorityExplicit         bool
	OutputPricePerTokenPriorityExplicit        bool
	CacheCreationPricePerTokenPriorityExplicit bool
	CacheReadPricePerTokenPriorityExplicit     bool
	CacheCreation5mPrice                       float64  // 5分钟缓存创建每token价格 (USD)
	CacheCreation1hPrice                       float64  // 1小时缓存创建每token价格 (USD)
	SupportsCacheBreakdown                     bool     // 是否支持详细的缓存分类
	SupportsServiceTier                        bool     // 是否支持 service_tier（Fast/Flex）
	FastModeMultiplier                         *float64 // 渠道配置的 Fast 模式收费倍率；nil 表示沿用模型默认 Fast 定价
	FastMultiplier                             *float64 // 新版渠道 Fast/priority 倍率
	FlexMultiplier                             *float64 // 渠道配置的 Flex 倍率
	UltrafastMultiplierOverride                *float64 // 渠道显式 Ultra Fast 倍率；nil 时沿用模型默认倍率
	// MaxReasoningEffortMultiplier 仅在最终推理档位为 max 时应用。
	MaxReasoningEffortMultiplier *float64
	// ReasoningEffortMultipliers 仅用于 token 成本；未配置档位沿用旧默认。
	ReasoningEffortMultipliers    map[string]float64
	LongContextInputThreshold     int     // 超过阈值后按整次会话提升输入价格
	LongContextThresholdInclusive bool    // 达到阈值即应用（xAI）；默认严格大于以兼容既有模型
	LongContextInputMultiplier    float64 // 长上下文整次会话输入倍率
	LongContextOutputMultiplier   float64 // 长上下文整次会话输出倍率
	ImageOutputPricePerToken      float64 // 图片输出 token 价格 (USD)
	ImageOutputPriceExplicit      bool    // 是否由渠道定价显式设定，显式设定后不再回退
	// CacheCreation12hPricePerToken 是 OpenAI 12 小时缓存写入单价；nil 表示沿用通用缓存写入价（保持已有运营者价卡不变）。
	CacheCreation12hPricePerToken *float64
}

// pricingWithPriorityMultiplier 按统一倍率派生 priority 档各项单价，返回副本不修改入参。
func pricingWithPriorityMultiplier(base *ModelPricing, multiplier float64) *ModelPricing {
	if base == nil {
		return nil
	}
	cloned := *base
	cloned.InputPricePerTokenPriority = cloned.InputPricePerToken * multiplier
	cloned.OutputPricePerTokenPriority = cloned.OutputPricePerToken * multiplier
	cloned.CacheCreationPricePerTokenPriority = cloned.CacheCreationPricePerToken * multiplier
	cloned.CacheReadPricePerTokenPriority = cloned.CacheReadPricePerToken * multiplier
	return &cloned
}

func normalizeBillingServiceTier(serviceTier string) string {
	return strings.ToLower(strings.TrimSpace(serviceTier))
}

func usePriorityServiceTierPricing(serviceTier string, pricing *ModelPricing) bool {
	if pricing == nil {
		return false
	}
	tier := normalizeBillingServiceTier(serviceTier)
	if tier != "priority" && tier != "fast" {
		return false
	}
	if pricing.FastModeMultiplier != nil || pricing.FastMultiplier != nil {
		return false
	}
	return pricing.InputPricePerTokenPriority > 0 || pricing.OutputPricePerTokenPriority > 0 ||
		pricing.CacheCreationPricePerTokenPriority > 0 || pricing.CacheReadPricePerTokenPriority > 0 ||
		pricing.InputPricePerTokenPriorityExplicit || pricing.OutputPricePerTokenPriorityExplicit ||
		pricing.CacheCreationPricePerTokenPriorityExplicit || pricing.CacheReadPricePerTokenPriorityExplicit
}

func serviceTierCostMultiplier(serviceTier string) float64 {
	switch normalizeBillingServiceTier(serviceTier) {
	case "priority", "fast", OpenAIFastTierUltrafast:
		return 2.0
	case "flex":
		return 0.5
	default:
		return 1.0
	}
}

// normalizedFastModeMultiplier 返回渠道 Fast 倍率；负值按 0 防御处理。
func normalizedFastModeMultiplier(pricing *ModelPricing) (float64, bool) {
	if pricing == nil {
		return 1, false
	}
	configured := pricing.FastModeMultiplier
	if configured == nil {
		configured = pricing.FastMultiplier
	}
	if configured == nil {
		return 1, false
	}
	if *configured < 0 {
		return 0, true
	}
	return *configured, true
}

// configuredServiceTierMultiplier 返回渠道显式层级倍率；未配置时沿用官方默认倍率。
func configuredServiceTierMultiplier(serviceTier string, pricing *ModelPricing) float64 {
	if pricing != nil {
		switch normalizeBillingServiceTier(serviceTier) {
		case OpenAIFastTierUltrafast:
			// 渠道显式配置优先；未配置时沿用模型默认 Ultrafast 倍率。
			if pricing.UltrafastMultiplierOverride != nil {
				return *pricing.UltrafastMultiplierOverride
			}
			if pricing.UltrafastMultiplier > 0 {
				return pricing.UltrafastMultiplier
			}
		case "priority", "fast":
			if multiplier, configured := normalizedFastModeMultiplier(pricing); configured {
				return multiplier
			}
		case "flex":
			if pricing.FlexMultiplier != nil {
				return *pricing.FlexMultiplier
			}
		}
	}
	return serviceTierCostMultiplier(serviceTier)
}

// applyChannelFastModeMultiplier 将渠道 Fast 倍率写入最终定价元数据。
func applyChannelFastModeMultiplier(pricing *ModelPricing, channelPricing *ChannelModelPricing) {
	if pricing == nil || channelPricing == nil {
		return
	}
	multiplierPtr := channelPricing.FastMultiplier
	if multiplierPtr == nil {
		multiplierPtr = channelPricing.FastModeMultiplier
	}
	if multiplierPtr == nil {
		return
	}
	multiplier := *multiplierPtr
	if multiplier < 0 {
		multiplier = 0
	}
	pricing.FastModeMultiplier = &multiplier
	pricing.FastMultiplier = &multiplier
}

func applyChannelFlexMultiplier(pricing *ModelPricing, channelPricing *ChannelModelPricing) {
	if pricing == nil || channelPricing == nil {
		return
	}
	// Ultra Fast 倍率与 Flex 倍率同为渠道层级倍率，在同一处写入最终定价元数据。
	if channelPricing.UltrafastMultiplier != nil {
		multiplier := *channelPricing.UltrafastMultiplier
		pricing.UltrafastMultiplierOverride = &multiplier
	}
	if channelPricing.FlexMultiplier == nil {
		return
	}
	multiplier := *channelPricing.FlexMultiplier
	if multiplier < 0 {
		multiplier = 0
	}
	pricing.FlexMultiplier = &multiplier
}

// UsageTokens 使用的token数量
type UsageTokens struct {
	InputTokens           int
	ImageInputTokens      int
	ImageCacheReadTokens  int
	OutputTokens          int
	CacheCreationTokens   int
	CacheReadTokens       int
	CacheCreation5mTokens int
	CacheCreation1hTokens int
	// OpenAI 30m/12h 缓存写入拆分；与 Anthropic 5m/1h 互斥，不能重复计入。
	CacheCreation30mTokens int
	CacheCreation12hTokens int
	ImageOutputTokens      int
}

// CostBreakdown 费用明细
type CostBreakdown struct {
	InputCost                 float64 // 文本输入费用（不含图片输入，图片输入单独记入 ImageInputCost）
	ImageInputCost            float64 // 图片输入 token 费用（如 gpt-image-2 图片编辑）
	OutputCost                float64
	ImageOutputCost           float64
	CacheCreationCost         float64
	CacheReadCost             float64
	TotalCost                 float64
	ActualCost                float64 // 应用倍率后的实际费用
	BillingMode               string  // 计费模式（"token"/"per_request"/"image"），由 CalculateCostUnified 填充
	LongContextBillingApplied bool    // 长上下文规则是否实际增加费用
}

// applyCostBreakdownMultiplier 将渠道分时倍率应用到所有 token 费用桶。
func applyCostBreakdownMultiplier(cost *CostBreakdown, multiplier float64) {
	if cost == nil || multiplier == 1 {
		return
	}
	cost.InputCost *= multiplier
	cost.ImageInputCost *= multiplier
	cost.OutputCost *= multiplier
	cost.ImageOutputCost *= multiplier
	cost.CacheCreationCost *= multiplier
	cost.CacheReadCost *= multiplier
	cost.TotalCost *= multiplier
	cost.ActualCost *= multiplier
}

const claudeFable51MaxReasoningEffortMultiplier = 3.0

// isClaudeFable51Model 判断模型是否属于 Fable 5.1，允许常见的分隔符写法。
func isClaudeFable51Model(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	for _, marker := range []string{"fable-5-1", "fable-5.1", "fable5.1", "fable51"} {
		if at := strings.Index(model, marker); at >= 0 {
			after := at + len(marker)
			if after == len(model) || model[after] < '0' || model[after] > '9' {
				return true
			}
		}
	}
	return false
}

func defaultMaxReasoningEffortMultiplier(model string) *float64 {
	if !isClaudeFable51Model(model) {
		return nil
	}
	multiplier := claudeFable51MaxReasoningEffortMultiplier
	return &multiplier
}

// maxReasoningEffortBillingMultiplier 返回 max 档位的模型/渠道倍率。
func maxReasoningEffortBillingMultiplier(model, effort string, pricing *ModelPricing) float64 {
	if NormalizeClaudeOutputEffort(effort) == nil || !strings.EqualFold(strings.TrimSpace(effort), "max") {
		return 1
	}
	if pricing != nil && pricing.MaxReasoningEffortMultiplier != nil && *pricing.MaxReasoningEffortMultiplier > 0 {
		return *pricing.MaxReasoningEffortMultiplier
	}
	if multiplier := defaultMaxReasoningEffortMultiplier(model); multiplier != nil {
		return *multiplier
	}
	return 1
}

func resolvedChannelTimeMultiplier(resolved *ResolvedPricing, at time.Time) float64 {
	if resolved == nil || resolved.Source != PricingSourceChannel || resolved.channelPricing == nil {
		return 1
	}
	return resolved.channelPricing.TimePricing.MultiplierAt(at)
}

// ErrModelPricingUnavailable 表示当前所有定价来源都无法为请求模型提供价格。
var ErrModelPricingUnavailable = errors.New("pricing not found")

// DeepSeek 官方价卡以美元/token 表示；2026-09-15 核验官方仍保留 Pro 独立价格，
// 不采用上游 v0.2.5 曾设定的 9 月 14 日自动切到 Flash 价规则。
// 来源：https://api-docs.deepseek.com/quick_start/pricing/
// 峰值时段为工作日 UTC 01:00–04:00
// 与 06:00–10:00，峰值价格是低谷价格的 2 倍。
const (
	deepseekFlashOffPeakInputPrice  = 1.5e-7
	deepseekFlashOffPeakOutputPrice = 6.0e-7
	deepseekFlashOffPeakCacheRead   = 3e-9
	deepseekProOffPeakInputPrice    = 6.6e-7
	deepseekProOffPeakOutputPrice   = 1.98e-6
	deepseekProOffPeakCacheRead     = 2.2e-8
)

// isDeepSeekModel 判断模型名是否属于 DeepSeek 系列，未知后缀也按 Flash 价卡处理。
func isDeepSeekModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "deepseek-")
}

// deepseekPeakMultiplierAt 返回 DeepSeek 官方峰谷倍率。周末按北京时间判断，
// 其余日期按 UTC 窗口判断，避免服务器时区影响计费结果。
func deepseekPeakMultiplierAt(now time.Time) float64 {
	beijing := now.In(time.FixedZone("Asia/Shanghai", 8*3600))
	if beijing.Weekday() == time.Saturday || beijing.Weekday() == time.Sunday {
		return 1
	}
	hour := now.UTC().Hour()
	if (hour >= 1 && hour < 4) || (hour >= 6 && hour < 10) {
		return 2
	}
	return 1
}

// applyDeepSeekOfficialPricing 用官方低谷价覆盖远端或旧的 DeepSeek 价卡，
// 保留其它能力字段，确保渠道/分组显式价格不会经过此函数。
func applyDeepSeekOfficialPricing(model string, pricing *ModelPricing) *ModelPricing {
	if pricing == nil || !isDeepSeekModel(model) {
		return pricing
	}
	cloned := *pricing
	inputPrice, outputPrice, cacheReadPrice := deepseekFlashOffPeakInputPrice, deepseekFlashOffPeakOutputPrice, deepseekFlashOffPeakCacheRead
	if strings.Contains(strings.ToLower(strings.TrimSpace(model)), "deepseek-v4-pro") {
		inputPrice, outputPrice, cacheReadPrice = deepseekProOffPeakInputPrice, deepseekProOffPeakOutputPrice, deepseekProOffPeakCacheRead
	}
	// override_file 显式给出的字段（含 0）视为运营者最终价，不被官方低谷价覆盖。
	if !cloned.priceOverrides.input {
		cloned.InputPricePerToken = inputPrice
	}
	if !cloned.priceOverrides.output {
		cloned.OutputPricePerToken = outputPrice
	}
	if !cloned.priceOverrides.cacheRead {
		cloned.CacheReadPricePerToken = cacheReadPrice
	}
	return &cloned
}

// applyDeepSeekPeakPricing 在默认模型价卡上叠加官方峰值倍率；自定义价格不应调用。
func applyDeepSeekPeakPricing(model string, pricing *ModelPricing, pricingAt time.Time) *ModelPricing {
	if pricing == nil || !isDeepSeekModel(model) {
		return pricing
	}
	if pricingAt.IsZero() {
		pricingAt = timezone.Now()
	}
	multiplier := deepseekPeakMultiplierAt(pricingAt)
	if multiplier <= 1 {
		return pricing
	}
	cloned := *pricing
	// override_file 显式覆盖的字段不叠加峰值倍率。
	if !cloned.priceOverrides.input {
		cloned.InputPricePerToken *= multiplier
	}
	if !cloned.priceOverrides.output {
		cloned.OutputPricePerToken *= multiplier
	}
	if !cloned.priceOverrides.cacheRead {
		cloned.CacheReadPricePerToken *= multiplier
	}
	return &cloned
}

// BillingService 计费服务
type BillingService struct {
	cfg            *config.Config
	pricingService *PricingService
	fallbackPrices map[string]*ModelPricing // 硬编码回退价格

	// fallbackWarnSeen 记录已输出 fallback pricing 警告的模型名，避免热路径每次请求重复刷日志。
	fallbackWarnSeen sync.Map
}

// NewBillingService 创建计费服务实例
func NewBillingService(cfg *config.Config, pricingService *PricingService) *BillingService {
	s := &BillingService{
		cfg:            cfg,
		pricingService: pricingService,
		fallbackPrices: make(map[string]*ModelPricing),
	}

	// 初始化硬编码回退价格（当动态价格不可用时使用）
	s.initFallbackPricing()

	return s
}

// initFallbackPricing 初始化硬编码回退价格（当动态价格不可用时使用）
// 价格单位：USD per token（与LiteLLM格式一致）
func (s *BillingService) initFallbackPricing() {
	// Claude 4.5 Opus
	s.fallbackPrices["claude-opus-4.5"] = &ModelPricing{
		InputPricePerToken:         5e-6,    // $5 per MTok
		OutputPricePerToken:        25e-6,   // $25 per MTok
		CacheCreationPricePerToken: 6.25e-6, // $6.25 per MTok
		CacheReadPricePerToken:     0.5e-6,  // $0.50 per MTok
		SupportsCacheBreakdown:     false,
	}

	// Claude 4 Sonnet
	s.fallbackPrices["claude-sonnet-4"] = &ModelPricing{
		InputPricePerToken:         3e-6,    // $3 per MTok
		OutputPricePerToken:        15e-6,   // $15 per MTok
		CacheCreationPricePerToken: 3.75e-6, // $3.75 per MTok
		CacheReadPricePerToken:     0.3e-6,  // $0.30 per MTok
		SupportsCacheBreakdown:     false,
	}

	// Claude 3.5 Sonnet
	s.fallbackPrices["claude-3-5-sonnet"] = &ModelPricing{
		InputPricePerToken:         3e-6,    // $3 per MTok
		OutputPricePerToken:        15e-6,   // $15 per MTok
		CacheCreationPricePerToken: 3.75e-6, // $3.75 per MTok
		CacheReadPricePerToken:     0.3e-6,  // $0.30 per MTok
		SupportsCacheBreakdown:     false,
	}

	// Claude 3.5 Haiku
	s.fallbackPrices["claude-3-5-haiku"] = &ModelPricing{
		InputPricePerToken:         1e-6,    // $1 per MTok
		OutputPricePerToken:        5e-6,    // $5 per MTok
		CacheCreationPricePerToken: 1.25e-6, // $1.25 per MTok
		CacheReadPricePerToken:     0.1e-6,  // $0.10 per MTok
		SupportsCacheBreakdown:     false,
	}

	// Claude 3 Opus
	s.fallbackPrices["claude-3-opus"] = &ModelPricing{
		InputPricePerToken:         15e-6,    // $15 per MTok
		OutputPricePerToken:        75e-6,    // $75 per MTok
		CacheCreationPricePerToken: 18.75e-6, // $18.75 per MTok
		CacheReadPricePerToken:     1.5e-6,   // $1.50 per MTok
		SupportsCacheBreakdown:     false,
	}

	// Claude 3 Haiku
	s.fallbackPrices["claude-3-haiku"] = &ModelPricing{
		InputPricePerToken:         0.25e-6, // $0.25 per MTok
		OutputPricePerToken:        1.25e-6, // $1.25 per MTok
		CacheCreationPricePerToken: 0.3e-6,  // $0.30 per MTok
		CacheReadPricePerToken:     0.03e-6, // $0.03 per MTok
		SupportsCacheBreakdown:     false,
	}

	// Claude 4.6 Opus (与4.5同价)
	s.fallbackPrices["claude-opus-4.6"] = s.fallbackPrices["claude-opus-4.5"]

	// Claude 4.7 Opus (暂与4.6同价，待官方定价更新)
	s.fallbackPrices["claude-opus-4.7"] = s.fallbackPrices["claude-opus-4.6"]

	// Claude 4.8 Opus（官方常规定价 $5/$25 per MTok，Fast mode 为 2 倍）
	s.fallbackPrices["claude-opus-4.8"] = &ModelPricing{
		InputPricePerToken:         5e-6,    // 每百万 token $5
		OutputPricePerToken:        25e-6,   // 每百万 token $25
		CacheCreationPricePerToken: 6.25e-6, // 默认按 5 分钟缓存写入价
		CacheReadPricePerToken:     0.5e-6,  // 每百万 token $0.50
		CacheCreation5mPrice:       6.25e-6,
		CacheCreation1hPrice:       10e-6,
		SupportsCacheBreakdown:     true,
		SupportsServiceTier:        true,
	}
	s.fallbackPrices["claude-opus-5"] = s.fallbackPrices["claude-opus-4.8"]
	// Opus 5.5 为独立价卡，缓存读取为每百万 token $0.20，长上下文不加价。
	s.fallbackPrices["claude-opus-5-5"] = &ModelPricing{
		InputPricePerToken: 4e-6, OutputPricePerToken: 20e-6,
		CacheCreationPricePerToken: 5e-6, CacheReadPricePerToken: 0.2e-6,
		CacheCreation5mPrice: 5e-6, CacheCreation1hPrice: 8e-6,
		SupportsCacheBreakdown: true, SupportsServiceTier: true,
	}

	// Claude Fable 5.x 的输入/输出和缓存写入价格相同；5.1 的缓存读取价降为每百万 token 0.25 美元。
	s.fallbackPrices["claude-fable-5"] = &ModelPricing{
		InputPricePerToken:         10e-6,
		OutputPricePerToken:        50e-6,
		CacheCreationPricePerToken: 12.5e-6,
		CacheCreation5mPrice:       12.5e-6,
		CacheCreation1hPrice:       20e-6,
		CacheReadPricePerToken:     1e-6,
		SupportsCacheBreakdown:     true,
	}
	// Claude Fable/Mythos 5.2 官方价：输入 $8 / 输出 $40，缓存写 5m $10 / 1h $16，缓存读 $0.2 每 MTok，
	// 无长上下文加价，Fast 模式沿用标准 2 倍档位。
	for _, model := range []string{"claude-fable-5-2", "claude-mythos-5-2"} {
		s.fallbackPrices[model] = &ModelPricing{
			InputPricePerToken:         8e-6,
			OutputPricePerToken:        40e-6,
			CacheCreationPricePerToken: 10e-6,
			CacheCreation5mPrice:       10e-6,
			CacheCreation1hPrice:       16e-6,
			CacheReadPricePerToken:     0.2e-6,
			SupportsCacheBreakdown:     true,
		}
	}
	s.fallbackPrices["claude-fable-5-1"] = &ModelPricing{
		InputPricePerToken:         10e-6,
		OutputPricePerToken:        50e-6,
		CacheCreationPricePerToken: 12.5e-6,
		CacheCreation5mPrice:       12.5e-6,
		CacheCreation1hPrice:       20e-6,
		CacheReadPricePerToken:     0.25e-6,
		SupportsCacheBreakdown:     true,
	}

	// Gemini 3.1 Pro
	// 离线价与随包目录保持一致，优先档使用相同倍率。
	s.fallbackPrices["gemini-helium"] = pricingWithPriorityMultiplier(&ModelPricing{
		InputPricePerToken:     1.5e-6,
		OutputPricePerToken:    7.5e-6,
		CacheReadPricePerToken: 0.075e-6,
	}, 1.8)
	s.fallbackPrices["gemini-4-neon"] = pricingWithPriorityMultiplier(&ModelPricing{
		InputPricePerToken:     3e-6,
		OutputPricePerToken:    15e-6,
		CacheReadPricePerToken: 0.15e-6,
	}, 1.8)
	s.fallbackPrices["gemini-3.5-flash-lite"] = pricingWithPriorityMultiplier(&ModelPricing{
		InputPricePerToken:     0.3e-6,
		OutputPricePerToken:    2.5e-6,
		CacheReadPricePerToken: 0.03e-6,
	}, 1.8)

	s.fallbackPrices["gemini-3.1-pro"] = &ModelPricing{
		InputPricePerToken:         2e-6,   // $2 per MTok
		OutputPricePerToken:        12e-6,  // $12 per MTok
		CacheCreationPricePerToken: 2e-6,   // $2 per MTok
		CacheReadPricePerToken:     0.2e-6, // $0.20 per MTok
		SupportsCacheBreakdown:     false,
	}

	// Gemini 3.5 Flash（Google AI 定价：输入 $1.50、输出 $9、缓存输入 $0.15/百万 token）
	s.fallbackPrices["gemini-3.5-flash"] = &ModelPricing{
		InputPricePerToken:     1.5e-6,
		OutputPricePerToken:    9e-6,
		CacheReadPricePerToken: 0.15e-6,
		SupportsCacheBreakdown: false,
	}

	// Haiku 5.5 采用独立兜底价，避免退回旧 Haiku 的单价。
	s.fallbackPrices["claude-haiku-5-5"] = &ModelPricing{
		InputPricePerToken: 1e-7, OutputPricePerToken: 5e-7,
		CacheCreationPricePerToken: 1.25e-7, CacheReadPricePerToken: 1e-8,
		CacheCreation5mPrice: 1.25e-7, CacheCreation1hPrice: 2e-7, SupportsCacheBreakdown: true,
		LongContextInputThreshold: 100000, LongContextInputMultiplier: 5, LongContextOutputMultiplier: 5,
	}
	// Gemini 3.6 Flash 采用当前促销价；兼容分档别名，避免离线时漏记费用。
	s.fallbackPrices["gemini-3.6-flash"] = &ModelPricing{
		InputPricePerToken:     0.75e-6,
		OutputPricePerToken:    3.75e-6,
		CacheReadPricePerToken: 0.075e-6,
		SupportsCacheBreakdown: false,
	}

	// Gemini 3.7/3.8 Flash 使用上游 v0.2.5 的回退价快照：输入 $0.75、
	// 输出 $3.75、缓存输入 $0.075/百万 token。显式价格仍优先，既有模型费率不变。
	// 此处为静态回退价格；上游注明优惠截至 2026-12-31，后续调价需更新价格配置。
	for _, model := range []string{"gemini-3.7-flash", "gemini-3.8-flash"} {
		s.fallbackPrices[model] = &ModelPricing{
			InputPricePerToken:     0.75e-6,
			OutputPricePerToken:    3.75e-6,
			CacheReadPricePerToken: 0.075e-6,
			SupportsCacheBreakdown: false,
		}
	}

	// Argon、Carbon 和 Argon Cyber 使用常规价和 1.8 倍 Priority。渠道显式价格优先。
	for _, id := range []string{"gemini-4-argon", "gemini-4-carbon", "gemini-4-argon-cyber-permissive"} {
		s.fallbackPrices[id] = pricingWithPriorityMultiplier(&ModelPricing{
			InputPricePerToken: 4e-6, OutputPricePerToken: 20e-6, CacheReadPricePerToken: 0.2e-6,
		}, 1.8)
	}

	// Gemini 4 Hydrogen（Google AI 定价：输入 $1.50 / 输出 $7.50 / 缓存读 $0.075 每 MTok，
	// Priority 为 1.8 倍），所有提示长度同一档价格（同步上游 v0.2.22）。
	s.fallbackPrices["gemini-4-hydrogen"] = pricingWithPriorityMultiplier(&ModelPricing{
		InputPricePerToken:     1.5e-6,
		OutputPricePerToken:    7.5e-6,
		CacheReadPricePerToken: 0.075e-6,
		SupportsCacheBreakdown: false,
	}, 1.8)

	// OpenAI GPT-5.4（业务指定价格）
	s.fallbackPrices["gpt-5.4"] = &ModelPricing{
		InputPricePerToken:             2.5e-6,  // $2.5 per MTok
		InputPricePerTokenPriority:     5e-6,    // $5 per MTok
		OutputPricePerToken:            15e-6,   // $15 per MTok
		OutputPricePerTokenPriority:    30e-6,   // $30 per MTok
		CacheCreationPricePerToken:     2.5e-6,  // $2.5 per MTok
		CacheReadPricePerToken:         0.25e-6, // $0.25 per MTok
		CacheReadPricePerTokenPriority: 0.5e-6,  // $0.5 per MTok
		SupportsCacheBreakdown:         false,
	}
	// OpenAI GPT-5.5（按官方发布价格兜底）
	s.fallbackPrices["gpt-5.5"] = &ModelPricing{
		InputPricePerToken:             5e-6,    // $5 per MTok
		InputPricePerTokenPriority:     12.5e-6, // $12.5 per MTok
		OutputPricePerToken:            30e-6,   // $30 per MTok
		OutputPricePerTokenPriority:    75e-6,   // $75 per MTok
		CacheCreationPricePerToken:     5e-6,    // $5 per MTok
		CacheReadPricePerToken:         0.5e-6,  // $0.5 per MTok
		CacheReadPricePerTokenPriority: 1.25e-6, // $1.25 per MTok
		SupportsCacheBreakdown:         false,
	}
	// OpenAI GPT-5.5 Pro（按官方发布价格兜底）
	s.fallbackPrices["gpt-5.5-pro"] = &ModelPricing{
		InputPricePerToken:             30e-6,  // $30 per MTok
		InputPricePerTokenPriority:     75e-6,  // $75 per MTok
		OutputPricePerToken:            180e-6, // $180 per MTok
		OutputPricePerTokenPriority:    450e-6, // $450 per MTok
		CacheCreationPricePerToken:     30e-6,  // $30 per MTok
		CacheReadPricePerToken:         3e-6,   // $3 per MTok
		CacheReadPricePerTokenPriority: 7.5e-6, // $7.5 per MTok
		SupportsCacheBreakdown:         false,
	}

	// OpenAI GPT-6 Astra 官方标准价格（USD/token）。
	s.fallbackPrices["gpt-6-astra"] = &ModelPricing{
		InputPricePerToken:         10e-6,
		OutputPricePerToken:        50e-6,
		CacheCreationPricePerToken: 12.5e-6,
		CacheReadPricePerToken:     1e-6,
		SupportsServiceTier:        true,
	}
	// Sol/Luna 共用官方 272K 边界和 Fast 2 倍策略，但保留各自价格。
	// GPT-6.2 Sol 与 6.1 Sol 公布价相同；GPT-6.2 Astra 使用独立价卡。
	for model, price := range map[string]*LiteLLMModelPricing{
		"gpt-6.3-astra": openAIGPT62AstraPricing, "gpt-6.2-sol": openAIGPT61SolPricing, "gpt-6.2-astra": openAIGPT62AstraPricing,
		"gpt-6.1-sol": openAIGPT61SolPricing, "gpt-6.1-terra": openAIGPT61TerraPricing, "gpt-6-sol": openAIGPT6SolPricing, "gpt-6-luna": openAIGPT6LunaPricing,
	} {
		s.fallbackPrices[model] = &ModelPricing{
			InputPricePerToken: price.InputCostPerToken, OutputPricePerToken: price.OutputCostPerToken,
			CacheCreationPricePerToken: price.CacheCreationInputTokenCost, CacheReadPricePerToken: price.CacheReadInputTokenCost,
			InputPricePerTokenPriority: price.InputCostPerTokenPriority, OutputPricePerTokenPriority: price.OutputCostPerTokenPriority,
			CacheCreationPricePerTokenPriority: price.CacheCreationInputTokenCostPriority, CacheReadPricePerTokenPriority: price.CacheReadInputTokenCostPriority,
			LongContextInputThreshold:  price.LongContextInputTokenThreshold,
			LongContextInputMultiplier: price.LongContextInputCostMultiplier, LongContextOutputMultiplier: price.LongContextOutputCostMultiplier,
			SupportsServiceTier: true,
		}
	}
	// OpenCode Zen Jev System One 官方价卡：Jev 1.13 输入 $0.042/M、输出免费；
	// Free 版本输入和输出均免费。显式渠道定价仍优先于此回退价格。
	s.fallbackPrices["jev-1.13"] = &ModelPricing{
		InputPricePerToken: 0.042e-6,
	}
	s.fallbackPrices["jev-1.13-free"] = &ModelPricing{}
	// TypeSafe 独立端点仅按输入 Token 计费，保留 Zen 原有 Jev 免费价格。
	s.fallbackPrices[DefaultTypeSafeModel] = &ModelPricing{InputPricePerToken: 0.042 / 1_000_000}

	// OpenAI GPT-5.6 官方价格（USD/token）。缓存写入为输入价的 1.25 倍。
	s.fallbackPrices["gpt-5.6-sol"] = &ModelPricing{
		InputPricePerToken:                 5e-6,
		InputPricePerTokenPriority:         10e-6,
		OutputPricePerToken:                30e-6,
		OutputPricePerTokenPriority:        60e-6,
		CacheCreationPricePerToken:         6.25e-6,
		CacheCreationPricePerTokenPriority: 12.5e-6,
		CacheReadPricePerToken:             0.5e-6,
		CacheReadPricePerTokenPriority:     1e-6,
		SupportsServiceTier:                true,
	}
	s.fallbackPrices["gpt-5.6-terra"] = &ModelPricing{
		InputPricePerToken:                 2e-6,
		InputPricePerTokenPriority:         4e-6,
		OutputPricePerToken:                12e-6,
		OutputPricePerTokenPriority:        24e-6,
		CacheCreationPricePerToken:         2.5e-6,
		CacheCreationPricePerTokenPriority: 5e-6,
		CacheReadPricePerToken:             0.2e-6,
		CacheReadPricePerTokenPriority:     0.4e-6,
		SupportsServiceTier:                true,
	}
	s.fallbackPrices["gpt-5.6-luna"] = &ModelPricing{
		InputPricePerToken:                 0.2e-6,
		InputPricePerTokenPriority:         0.4e-6,
		OutputPricePerToken:                1.2e-6,
		OutputPricePerTokenPriority:        2.4e-6,
		CacheCreationPricePerToken:         0.25e-6,
		CacheCreationPricePerTokenPriority: 0.5e-6,
		CacheReadPricePerToken:             0.02e-6,
		CacheReadPricePerTokenPriority:     0.04e-6,
		SupportsServiceTier:                true,
	}

	s.fallbackPrices["gpt-5.4-mini"] = &ModelPricing{
		InputPricePerToken:     7.5e-7,
		OutputPricePerToken:    4.5e-6,
		CacheReadPricePerToken: 7.5e-8,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["gpt-5.4-nano"] = &ModelPricing{
		InputPricePerToken:     2e-7,
		OutputPricePerToken:    1.25e-6,
		CacheReadPricePerToken: 2e-8,
		SupportsCacheBreakdown: false,
	}
	// OpenAI GPT-5.2（本地兜底）
	s.fallbackPrices["gpt-5.2"] = &ModelPricing{
		InputPricePerToken:             1.75e-6,
		InputPricePerTokenPriority:     3.5e-6,
		OutputPricePerToken:            14e-6,
		OutputPricePerTokenPriority:    28e-6,
		CacheCreationPricePerToken:     1.75e-6,
		CacheReadPricePerToken:         0.175e-6,
		CacheReadPricePerTokenPriority: 0.35e-6,
		SupportsCacheBreakdown:         false,
	}
	// Codex 族兜底统一按 GPT-5.3 Codex 价格计费
	s.fallbackPrices["gpt-5.3-codex"] = &ModelPricing{
		InputPricePerToken:             1.5e-6, // $1.5 per MTok
		InputPricePerTokenPriority:     3e-6,   // $3 per MTok
		OutputPricePerToken:            12e-6,  // $12 per MTok
		OutputPricePerTokenPriority:    24e-6,  // $24 per MTok
		CacheCreationPricePerToken:     1.5e-6, // $1.5 per MTok
		CacheReadPricePerToken:         0.15e-6,
		CacheReadPricePerTokenPriority: 0.3e-6,
		SupportsCacheBreakdown:         false,
	}

	// ============================================================
	// 国产大模型兜底定价（数据源：各家官方定价页，美元口径）
	// 顺序：DeepSeek → 智谱 GLM → 月之暗面 Kimi → MiniMax → 豆包 Embedding
	// 覆盖逻辑见同文件 getFallbackPricing()
	// ============================================================

	// ---- DeepSeek 系列 ----
	// 资料来源：https://api-docs.deepseek.com/quick_start/pricing
	// 下面存储官方低谷价；高峰倍率由 applyDeepSeekPeakPricing 按请求时刻计算。
	s.fallbackPrices["deepseek-v4-pro"] = &ModelPricing{
		InputPricePerToken:     deepseekProOffPeakInputPrice,
		OutputPricePerToken:    deepseekProOffPeakOutputPrice,
		CacheReadPricePerToken: deepseekProOffPeakCacheRead,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["deepseek-v4-flash"] = &ModelPricing{
		InputPricePerToken:     deepseekFlashOffPeakInputPrice,
		OutputPricePerToken:    deepseekFlashOffPeakOutputPrice,
		CacheReadPricePerToken: deepseekFlashOffPeakCacheRead,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["deepseek-v4-flash-vision-exp"] = &ModelPricing{
		InputPricePerToken:     deepseekFlashOffPeakInputPrice,
		OutputPricePerToken:    deepseekFlashOffPeakOutputPrice,
		CacheReadPricePerToken: deepseekFlashOffPeakCacheRead,
		SupportsCacheBreakdown: false,
	}

	// ---- 智谱 GLM（Z.AI）----
	// 资料来源：https://docs.z.ai/guides/overview/pricing（美元/百万 token）
	// CacheReadPricePerToken 对应缓存命中价；未公开缓存写入价时按 0 处理。
	// 智谱新版与视觉型号独立计价，防止系列匹配覆盖免费和低价型号。
	s.fallbackPrices["glm-5.4"] = &ModelPricing{InputPricePerToken: 1.4e-6, OutputPricePerToken: 4.4e-6, CacheReadPricePerToken: 0.26e-6}
	s.fallbackPrices["glm-5.3"] = s.fallbackPrices["glm-5.4"]
	s.fallbackPrices["glm-5.3-flashx"] = &ModelPricing{InputPricePerToken: 0.37e-6, OutputPricePerToken: 1.25e-6, CacheReadPricePerToken: 0.075e-6}
	s.fallbackPrices["glm-5.3-flash"] = &ModelPricing{InputPricePerToken: 0.15e-6, OutputPricePerToken: 0.5e-6, CacheReadPricePerToken: 0.03e-6}
	s.fallbackPrices["glm-4.6v"] = &ModelPricing{InputPricePerToken: 0.30e-6, OutputPricePerToken: 0.90e-6, CacheReadPricePerToken: 0.05e-6}
	s.fallbackPrices["glm-4.6v-flashx"] = &ModelPricing{InputPricePerToken: 0.04e-6, OutputPricePerToken: 0.40e-6, CacheReadPricePerToken: 0.004e-6}
	s.fallbackPrices["glm-4.6v-flash"] = &ModelPricing{}
	s.fallbackPrices["glm-4.5v"] = &ModelPricing{InputPricePerToken: 0.60e-6, OutputPricePerToken: 1.8e-6, CacheReadPricePerToken: 0.11e-6}
	// GLM-5.2 与 GLM-5.1 的公开价格一致。
	s.fallbackPrices["glm-5.2"] = &ModelPricing{
		InputPricePerToken:     1.4e-6,
		OutputPricePerToken:    4.4e-6,
		CacheReadPricePerToken: 0.26e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-5.1"] = &ModelPricing{
		InputPricePerToken:     1.4e-6,
		OutputPricePerToken:    4.4e-6,
		CacheReadPricePerToken: 0.26e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-5"] = &ModelPricing{
		InputPricePerToken:     1e-6,
		OutputPricePerToken:    3.2e-6,
		CacheReadPricePerToken: 0.2e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-5-turbo"] = &ModelPricing{
		InputPricePerToken:     1.2e-6,
		OutputPricePerToken:    4e-6,
		CacheReadPricePerToken: 0.24e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-4.7"] = &ModelPricing{
		InputPricePerToken:     0.6e-6,
		OutputPricePerToken:    2.2e-6,
		CacheReadPricePerToken: 0.11e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-4.7-flashx"] = &ModelPricing{
		InputPricePerToken:     0.07e-6,
		OutputPricePerToken:    0.4e-6,
		CacheReadPricePerToken: 0.01e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-4.6"] = &ModelPricing{
		InputPricePerToken:     0.6e-6,
		OutputPricePerToken:    2.2e-6,
		CacheReadPricePerToken: 0.11e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-4.5"] = &ModelPricing{
		InputPricePerToken:     0.6e-6,
		OutputPricePerToken:    2.2e-6,
		CacheReadPricePerToken: 0.11e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-4.5-x"] = &ModelPricing{
		InputPricePerToken:     2.2e-6,
		OutputPricePerToken:    8.9e-6,
		CacheReadPricePerToken: 0.45e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-4.5-air"] = &ModelPricing{
		InputPricePerToken:     0.2e-6,
		OutputPricePerToken:    1.1e-6,
		CacheReadPricePerToken: 0.03e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-4.5-airx"] = &ModelPricing{
		InputPricePerToken:     1.1e-6,
		OutputPricePerToken:    4.5e-6,
		CacheReadPricePerToken: 0.22e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-4-32b-0414-128k"] = &ModelPricing{
		InputPricePerToken:     0.1e-6,
		OutputPricePerToken:    0.1e-6,
		SupportsCacheBreakdown: false,
	}
	// GLM Flash 在 z.ai 上免费，保留零价条目防止未知别名误计费。
	s.fallbackPrices["glm-4.5-flash"] = &ModelPricing{
		InputPricePerToken:     0,
		OutputPricePerToken:    0,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["glm-4.7-flash"] = &ModelPricing{
		InputPricePerToken:     0,
		OutputPricePerToken:    0,
		SupportsCacheBreakdown: false,
	}

	// ---- 月之暗面 Kimi（K 系列）----
	// 资料来源：https://platform.moonshot.cn/docs/pricing/overview
	// Moonshot V1 与旧 K2 型号未保留清晰美元价，不做宽泛回退。
	// K3.1 两个版本的缓存读取单价相同，写入和生成价格独立。
	s.fallbackPrices["k3.1-pro"] = &ModelPricing{InputPricePerToken: 2e-6, OutputPricePerToken: 10e-6, CacheReadPricePerToken: 0.2e-6, CacheCreationPricePerToken: 2e-6, CacheCreation5mPrice: 2e-6, CacheCreation1hPrice: 4e-6, SupportsCacheBreakdown: true}
	s.fallbackPrices["k3.1-pro-highspeed"] = &ModelPricing{InputPricePerToken: 4e-6, OutputPricePerToken: 20e-6, CacheReadPricePerToken: 0.2e-6, CacheCreationPricePerToken: 4e-6, CacheCreation5mPrice: 4e-6, CacheCreation1hPrice: 8e-6, SupportsCacheBreakdown: true}
	s.fallbackPrices["minimax-m4"] = &ModelPricing{InputPricePerToken: 0.80e-6, OutputPricePerToken: 3.10e-6, CacheReadPricePerToken: 0.05e-6}
	s.fallbackPrices["minimax-m4-highspeed"] = &ModelPricing{InputPricePerToken: 1.60e-6, OutputPricePerToken: 6.20e-6, CacheReadPricePerToken: 0.10e-6}
	s.fallbackPrices["kimi-k2.7-code"] = &ModelPricing{InputPricePerToken: 0.95e-6, OutputPricePerToken: 4e-6, CacheReadPricePerToken: 0.19e-6}
	s.fallbackPrices["kimi-k2.7-code-highspeed"] = &ModelPricing{InputPricePerToken: 1.9e-6, OutputPricePerToken: 8e-6, CacheReadPricePerToken: 0.38e-6}
	s.fallbackPrices["kimi-k3"] = &ModelPricing{
		InputPricePerToken:         3e-6,
		OutputPricePerToken:        15e-6,
		CacheReadPricePerToken:     0.30e-6,
		CacheCreationPricePerToken: 3e-6, CacheCreation5mPrice: 3e-6, CacheCreation1hPrice: 6e-6, SupportsCacheBreakdown: true,
	}
	s.fallbackPrices["kimi-k2.6"] = &ModelPricing{
		InputPricePerToken:     0.95e-6,
		OutputPricePerToken:    4e-6,
		CacheReadPricePerToken: 0.16e-6,
		SupportsCacheBreakdown: false,
	}
	// kimi-for-coding 走 Kimi Coding 接口，按当前 K2.6 coding 档位兜底计费。
	s.fallbackPrices["kimi-for-coding"] = &ModelPricing{
		InputPricePerToken:     0.95e-6,
		OutputPricePerToken:    4e-6,
		CacheReadPricePerToken: 0.15e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["kimi-k2.5"] = &ModelPricing{
		InputPricePerToken:     0.60e-6,
		OutputPricePerToken:    3e-6,
		CacheReadPricePerToken: 0.098e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["kimi-k2-thinking"] = &ModelPricing{
		InputPricePerToken:     0.56e-6,
		OutputPricePerToken:    2.24e-6,
		CacheReadPricePerToken: 0.14e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["kimi-k2"] = &ModelPricing{
		InputPricePerToken:     0.56e-6,
		OutputPricePerToken:    2.24e-6,
		CacheReadPricePerToken: 0.14e-6,
		SupportsCacheBreakdown: false,
	}

	// ---- MiniMax M 系列 ----
	// 资料来源：https://platform.minimax.io/docs/guides/pricing-paygo
	// M3 长上下文高价档不在兜底中拆分，沿用标准档以避免高估。
	s.fallbackPrices["minimax-m3"] = &ModelPricing{
		InputPricePerToken:     0.60e-6,
		OutputPricePerToken:    2.40e-6,
		CacheReadPricePerToken: 0.12e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["minimax-m2.7"] = &ModelPricing{
		InputPricePerToken:     0.30e-6,
		OutputPricePerToken:    1.20e-6,
		CacheReadPricePerToken: 0.06e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["minimax-m2.7-highspeed"] = &ModelPricing{
		InputPricePerToken:     0.60e-6,
		OutputPricePerToken:    2.40e-6,
		CacheReadPricePerToken: 0.06e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["minimax-m2.5"] = &ModelPricing{
		InputPricePerToken:     0.30e-6,
		OutputPricePerToken:    1.20e-6,
		CacheReadPricePerToken: 0.03e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["minimax-m2.1"] = &ModelPricing{
		InputPricePerToken:     0.30e-6,
		OutputPricePerToken:    1.20e-6,
		CacheReadPricePerToken: 0.03e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["minimax-m2"] = &ModelPricing{
		InputPricePerToken:     0.30e-6,
		OutputPricePerToken:    1.20e-6,
		CacheReadPricePerToken: 0.03e-6,
		SupportsCacheBreakdown: false,
	}

	// ---- 硅基流动 Qwen3-Embedding 系列（纯文本向量化）----
	// /v1/embeddings 只按输入计费，输出价为 0。国际站 USD 官方价（2026-09-23 读取）：
	// 8B $0.04/MTok、4B $0.02/MTok、0.6B $0.01/MTok；国内站参考价 ¥0.28/¥0.14/¥0.07。
	s.fallbackPrices["qwen3-embedding-8b"] = &ModelPricing{InputPricePerToken: 0.04e-6}
	s.fallbackPrices["qwen3-embedding-4b"] = &ModelPricing{InputPricePerToken: 0.02e-6}
	s.fallbackPrices["qwen3-embedding-0.6b"] = &ModelPricing{InputPricePerToken: 0.01e-6}

	// ---- 硅基流动 Qwen3-Reranker 系列（文本重排序）----
	// 仅按输入计费。8B $0.04/MTok、0.6B $0.01/MTok；4B 国际站未上架，按国内站 ¥0.14
	// 以家族隐含汇率（¥7≈$1）折算 $0.02/MTok（2026-09-25 读取）。
	s.fallbackPrices["qwen3-reranker-8b"] = &ModelPricing{InputPricePerToken: 0.04e-6}
	s.fallbackPrices["qwen3-reranker-4b"] = &ModelPricing{InputPricePerToken: 0.02e-6}
	s.fallbackPrices["qwen3-reranker-0.6b"] = &ModelPricing{InputPricePerToken: 0.01e-6}

	// ---- 火山方舟 豆包 Embedding（多模态向量化）----
	// doubao-embedding-vision 回传图文 token 拆分，文本与图片输入按不同价计费。
	s.fallbackPrices["doubao-embedding-vision"] = &ModelPricing{
		InputPricePerToken:      0.098e-6, // ¥0.7/MTok ≈ $0.098
		ImageInputPricePerToken: 0.252e-6, // ¥1.8/MTok ≈ $0.252
		OutputPricePerToken:     0,
		SupportsCacheBreakdown:  false,
	}

	// xAI Grok 4.5：20 万 token 以下每百万输入 $2、缓存输入 $0.30、输出 $6。
	s.fallbackPrices["grok-4.5"] = &ModelPricing{
		InputPricePerToken:            2e-6,
		OutputPricePerToken:           6e-6,
		CacheReadPricePerToken:        0.3e-6,
		SupportsCacheBreakdown:        false,
		LongContextInputThreshold:     200000,
		LongContextThresholdInclusive: true,
		LongContextInputMultiplier:    2,
		LongContextOutputMultiplier:   2,
	}

	// xAI Grok 4.6：20 万 token 以下每百万输入 $2、缓存输入 $0.50、输出 $6；
	// 达到 20 万后输入、缓存输入和输出均按 2 倍结算。
	s.fallbackPrices["grok-4.6"] = &ModelPricing{
		InputPricePerToken:            2e-6,
		OutputPricePerToken:           6e-6,
		CacheReadPricePerToken:        0.5e-6,
		SupportsCacheBreakdown:        false,
		LongContextInputThreshold:     200000,
		LongContextThresholdInclusive: true,
		LongContextInputMultiplier:    2,
		LongContextOutputMultiplier:   2,
	}

	// Grok 4.7 使用独立价格项，避免别名落入旧默认模型的自定义价格。
	s.fallbackPrices["grok-4.7"] = &ModelPricing{
		InputPricePerToken:            2e-6,
		OutputPricePerToken:           6e-6,
		CacheReadPricePerToken:        0.5e-6,
		SupportsCacheBreakdown:        false,
		LongContextInputThreshold:     200000,
		LongContextThresholdInclusive: true,
		LongContextInputMultiplier:    2,
		LongContextOutputMultiplier:   2,
	}

	// Grok 4.7 fast 使用独立精确价格项，避免影响标准版与未知后缀的回退行为。
	s.fallbackPrices["grok-4.7-fast"] = &ModelPricing{
		InputPricePerToken: 4e-6, OutputPricePerToken: 12e-6, CacheReadPricePerToken: 1e-6,
		LongContextInputThreshold: 200000, LongContextThresholdInclusive: true,
		LongContextInputMultiplier: 1.5, LongContextOutputMultiplier: 1.5,
	}

	// xAI Grok 4.3：20 万 token 以下每百万输入 $1.25、缓存输入 $0.20、输出 $2.50。
	s.fallbackPrices["grok-4.3"] = &ModelPricing{
		InputPricePerToken:            1.25e-6,
		OutputPricePerToken:           2.5e-6,
		CacheReadPricePerToken:        0.2e-6,
		SupportsCacheBreakdown:        false,
		LongContextInputThreshold:     200000,
		LongContextThresholdInclusive: true,
		LongContextInputMultiplier:    2,
		LongContextOutputMultiplier:   2,
	}
	// Grok 4.20 variants share the official $1.25 / $0.20 / $2.50 card
	// (and $2.50 / $0.40 / $5 long-context rates) with Grok 4.3.
	s.fallbackPrices["grok-4.20"] = &ModelPricing{
		InputPricePerToken:            1.25e-6,
		OutputPricePerToken:           2.5e-6,
		CacheReadPricePerToken:        0.2e-6,
		SupportsCacheBreakdown:        false,
		LongContextInputThreshold:     200000,
		LongContextThresholdInclusive: true,
		LongContextInputMultiplier:    2,
		LongContextOutputMultiplier:   2,
	}

	// Grok 3 Mini 保留独立历史价格，避免按 Grok 4.5 通用回退价计费。
	s.fallbackPrices["grok-3-mini"] = &ModelPricing{
		InputPricePerToken:     0.30e-6,
		OutputPricePerToken:    0.50e-6,
		CacheReadPricePerToken: 0.075e-6,
		SupportsCacheBreakdown: false,
	}
	s.fallbackPrices["grok-3-mini-fast"] = &ModelPricing{
		InputPricePerToken:     0.60e-6,
		OutputPricePerToken:    4e-6,
		CacheReadPricePerToken: 0.15e-6,
		SupportsCacheBreakdown: false,
	}
	// xAI Grok Build 0.1 官方价格为输入 $1、缓存输入 $0.20、输出 $2/百万 token。
	// Composer 仅通过 Grok Build 提供且没有独立公开价格，因此其别名沿用该编程模型价格，
	// 避免被静默按零费用结算。
	s.fallbackPrices["grok-build-0.1"] = &ModelPricing{
		InputPricePerToken:            1e-6,
		OutputPricePerToken:           2e-6,
		CacheReadPricePerToken:        0.2e-6,
		SupportsCacheBreakdown:        false,
		LongContextInputThreshold:     200000,
		LongContextThresholdInclusive: true,
		LongContextInputMultiplier:    2,
		LongContextOutputMultiplier:   2,
	}
}

// 只识别完整的两段或三段数字版本，免费版、私有别名和带供应商前缀的名称不套用正式版价格。
var jevReleaseModel = regexp.MustCompile(`^jev-[0-9]+\.[0-9]+(\.[0-9]+)?$`)

// getFallbackPricing 根据模型系列获取回退价格
func (s *BillingService) getFallbackPricing(model string) *ModelPricing {
	modelLower := strings.ToLower(model)
	// 公开型号的价格兜底不改写模型名，保留 OpenCode Zen 的独立 Jev 1.13 价目。
	// @project-doc docs/interfaces/aggregator_upstreams.md#provider_protocols
	if id := strings.TrimSpace(modelLower); strings.HasPrefix(id, "jev-") {
		switch {
		case id == "jev-1.13", id == "jev-1.13-free":
			return s.fallbackPrices[id]
		case id == DefaultTypeSafeModel, id == "jev-preview", jevReleaseModel.MatchString(id):
			return s.fallbackPrices[DefaultTypeSafeModel]
		default:
			return nil
		}
	}
	modelLower = normalizeAntigravityClaudeTierAlias(modelLower)
	// GPT Image 2.6 与 2.5 官方 token 费率相同；动态价格服务不可用时也不能借用旧图片模型价格。
	if isGPTImage26Model(modelLower) {
		p := openAIGPTImage25FallbackPricing
		return &ModelPricing{
			InputPricePerToken: p.InputCostPerToken, CacheReadPricePerToken: p.CacheReadInputTokenCost,
			ImageInputPricePerToken: p.InputCostPerImageToken, ImageCacheReadPricePerToken: p.CacheReadInputImageTokenCost,
			ImageOutputPricePerToken: p.OutputCostPerImageToken,
		}
	}
	// Sonnet 5.5 缓存读取为输入价 $2/MTok 的 5%（同步上游 v0.2.22）。
	if claude.IsSonnet55Model(modelLower) || claude.Claude56ModelID(modelLower) == "claude-sonnet-5-6" {
		return &ModelPricing{InputPricePerToken: 2e-6, OutputPricePerToken: 10e-6, CacheCreationPricePerToken: 2.5e-6, CacheReadPricePerToken: 0.1e-6, CacheCreation5mPrice: 2.5e-6, CacheCreation1hPrice: 4e-6, SupportsCacheBreakdown: true}
	}
	if claude.IsOpus55Model(modelLower) || claude.Claude56ModelID(modelLower) == "claude-opus-5-6" {
		return s.fallbackPrices["claude-opus-5-5"]
	}

	// Fable/Mythos 5.2 必须先于宽泛的 fable-5 匹配，否则会落入 Fable 5 的 $10 档。
	if claude.IsFable52Model(modelLower) {
		return s.fallbackPrices["claude-fable-5-2"]
	}
	if claude.IsMythos52Model(modelLower) {
		return s.fallbackPrices["claude-mythos-5-2"]
	}

	// 按模型系列匹配
	// Fable 5.1 的别名必须先于 Fable 5，避免降级到旧缓存读取价。
	if strings.Contains(modelLower, "fable-5-1") || strings.Contains(modelLower, "fable-5.1") ||
		strings.Contains(modelLower, "fable5.1") || strings.Contains(modelLower, "fable51") {
		return s.fallbackPrices["claude-fable-5-1"]
	}
	if strings.Contains(modelLower, "fable-5") || strings.Contains(modelLower, "fable5") {
		return s.fallbackPrices["claude-fable-5"]
	}
	if claude.IsHaiku55Model(modelLower) {
		return s.fallbackPrices["claude-haiku-5-5"]
	}
	if strings.Contains(modelLower, "opus") {
		if strings.Contains(modelLower, "opus-5") || strings.Contains(modelLower, "opus5") {
			return s.fallbackPrices["claude-opus-5"]
		}
		if strings.Contains(modelLower, "4.8") || strings.Contains(modelLower, "4-8") {
			return s.fallbackPrices["claude-opus-4.8"]
		}
		if strings.Contains(modelLower, "4.7") || strings.Contains(modelLower, "4-7") {
			return s.fallbackPrices["claude-opus-4.7"]
		}
		if strings.Contains(modelLower, "4.6") || strings.Contains(modelLower, "4-6") {
			return s.fallbackPrices["claude-opus-4.6"]
		}
		if strings.Contains(modelLower, "4.5") || strings.Contains(modelLower, "4-5") {
			return s.fallbackPrices["claude-opus-4.5"]
		}
		return s.fallbackPrices["claude-3-opus"]
	}
	if strings.Contains(modelLower, "sonnet") {
		if strings.Contains(modelLower, "4") && !strings.Contains(modelLower, "3") {
			return s.fallbackPrices["claude-sonnet-4"]
		}
		return s.fallbackPrices["claude-3-5-sonnet"]
	}
	if strings.Contains(modelLower, "haiku") {
		if strings.Contains(modelLower, "3-5") || strings.Contains(modelLower, "3.5") {
			return s.fallbackPrices["claude-3-5-haiku"]
		}
		return s.fallbackPrices["claude-3-haiku"]
	}
	// Claude 未知型号统一回退到 Sonnet，避免计费中断。
	if strings.Contains(modelLower, "claude") {
		return s.fallbackPrices["claude-sonnet-4"]
	}
	// Flash Lite 必须先于 Flash 通用回退，防止离线时按另一型号收费。
	geminiModel := normalizeGeminiThinkingTierAlias(lastSegment(strings.TrimSpace(modelLower)))
	if base := geminiRoutePriceModel(geminiModel); base != "" {
		geminiModel = base
	}
	switch geminiModel {
	case "gemini-4-carbon", "gemini-4-neon", "gemini-helium", "gemini-3.5-flash-lite":
		return s.fallbackPrices[geminiModel]
	case "gemini-3.1-pro-preview":
		return s.fallbackPrices["gemini-3.1-pro"]
	}
	if strings.Contains(modelLower, "gemini-3.1-pro") || strings.Contains(modelLower, "gemini-3-1-pro") {
		return s.fallbackPrices["gemini-3.1-pro"]
	}
	if strings.Contains(modelLower, "gemini-3.5-flash") || strings.Contains(modelLower, "gemini-3-5-flash") {
		return s.fallbackPrices["gemini-3.5-flash"]
	}
	if strings.Contains(modelLower, "gemini-3.6-flash") || strings.Contains(modelLower, "gemini-3-6-flash") {
		return s.fallbackPrices["gemini-3.6-flash"]
	}
	if strings.Contains(modelLower, "gemini-3.7-flash") || strings.Contains(modelLower, "gemini-3-7-flash") {
		return s.fallbackPrices["gemini-3.7-flash"]
	}
	if strings.Contains(modelLower, "gemini-3.8-flash") || strings.Contains(modelLower, "gemini-3-8-flash") {
		return s.fallbackPrices["gemini-3.8-flash"]
	}

	// 更具体的Cyber变体必须先于基础Argon匹配，防止低估费用。
	if strings.Contains(modelLower, "gemini-4-argon-cyber") {
		return s.fallbackPrices["gemini-4-argon-cyber-permissive"]
	}
	if strings.Contains(modelLower, "gemini-4-argon") {
		return s.fallbackPrices["gemini-4-argon"]
	}
	if strings.Contains(modelLower, "gemini-4-hydrogen") {
		return s.fallbackPrices["gemini-4-hydrogen"]
	}
	// Carbon 含档位后缀（-low/-high 等）时归一到基名；推广价截止后自动切换为官方标准价。
	if normalizeGeminiThinkingTierAlias(lastSegment(strings.TrimSpace(modelLower))) == "gemini-4-carbon" {
		return s.fallbackPrices["gemini-4-carbon"]
	}

	// DeepSeek 官方模型按专属价卡，版本化名称和其它 deepseek-* 按 Flash 价卡兜底。
	if strings.Contains(modelLower, "deepseek-v4-flash-vision-exp") {
		return s.fallbackPrices["deepseek-v4-flash-vision-exp"]
	}
	if strings.Contains(modelLower, "deepseek-v4-flash") {
		return s.fallbackPrices["deepseek-v4-flash"]
	}
	if strings.Contains(modelLower, "deepseek-v4-pro") {
		return s.fallbackPrices["deepseek-v4-pro"]
	}
	if strings.HasSuffix(modelLower, "/jev-1.13") {
		return s.fallbackPrices["jev-1.13"]
	}
	if strings.HasSuffix(modelLower, "/jev-1.13-free") {
		return s.fallbackPrices["jev-1.13-free"]
	}
	if strings.HasPrefix(modelLower, "deepseek-") {
		return s.fallbackPrices["deepseek-v4-flash"]
	}
	id := lastOpenAIModelSegment(modelLower)
	switch id {
	case "glm-4.6v", "glm-4.6v-flash", "glm-4.6v-flashx", "glm-4.5v", "kimi-k2.7-code", "kimi-k2.7-code-highspeed", "minimax-m4-highspeed":
		return s.fallbackPrices[id]
	case "kimi-for-coding-highspeed":
		return s.fallbackPrices["kimi-k2.7-code-highspeed"]
	}
	for _, version := range []string{"glm-5.4", "glm-5.3-flashx", "glm-5.3-flash", "glm-5.3"} {
		if id == version || strings.HasPrefix(id, version+"-") {
			return s.fallbackPrices[version]
		}
	}
	if id == "glm-5.3flashx" {
		return s.fallbackPrices["glm-5.3-flashx"]
	}
	// 带小数点的具体型号必须先于裸 glm-5 匹配，避免被子串规则抢走。
	if strings.Contains(modelLower, "glm-5.2") {
		return s.fallbackPrices["glm-5.2"]
	}
	if strings.Contains(modelLower, "glm-5.1") {
		return s.fallbackPrices["glm-5.1"]
	}
	if strings.Contains(modelLower, "glm-5-turbo") || strings.Contains(modelLower, "glm-5turbo") {
		return s.fallbackPrices["glm-5-turbo"]
	}
	if strings.Contains(modelLower, "glm-5") {
		return s.fallbackPrices["glm-5"]
	}
	if strings.Contains(modelLower, "glm-4.7-flashx") {
		return s.fallbackPrices["glm-4.7-flashx"]
	}
	if strings.Contains(modelLower, "glm-4.7-flash") {
		return s.fallbackPrices["glm-4.7-flash"]
	}
	if strings.Contains(modelLower, "glm-4.7") {
		return s.fallbackPrices["glm-4.7"]
	}
	if strings.Contains(modelLower, "glm-4.6") {
		return s.fallbackPrices["glm-4.6"]
	}
	if strings.Contains(modelLower, "glm-4.5-flash") {
		return s.fallbackPrices["glm-4.5-flash"]
	}
	if strings.Contains(modelLower, "glm-4.5-x") || strings.Contains(modelLower, "glm-4.5x") {
		return s.fallbackPrices["glm-4.5-x"]
	}
	if strings.Contains(modelLower, "glm-4.5-airx") || strings.Contains(modelLower, "glm-4.5airx") {
		return s.fallbackPrices["glm-4.5-airx"]
	}
	if strings.Contains(modelLower, "glm-4.5-air") || strings.Contains(modelLower, "glm-4.5air") {
		return s.fallbackPrices["glm-4.5-air"]
	}
	if strings.Contains(modelLower, "glm-4.5") {
		return s.fallbackPrices["glm-4.5"]
	}
	if strings.Contains(modelLower, "glm-4-32b") {
		return s.fallbackPrices["glm-4-32b-0414-128k"]
	}
	if strings.Contains(modelLower, "kimi-for-coding") {
		return s.fallbackPrices["kimi-for-coding"]
	}
	// Kimi Code 使用无厂商前缀的 bare ID；这里只做完整 ID 或路径尾段匹配，
	// 避免把客户端上下文语法 kimi-k3[1m] 和其他近似名称误计为 K3。
	if isKimiK31Model(modelLower) || lastOpenAIModelSegment(modelLower) == "minimax-m4" {
		return s.fallbackPrices[strings.TrimPrefix(lastOpenAIModelSegment(modelLower), "kimi-")]
	}
	if modelLower == "kimi-k3" || strings.HasSuffix(modelLower, "/kimi-k3") ||
		modelLower == "k3" || modelLower == "k3-256k" ||
		strings.HasSuffix(modelLower, "/k3") || strings.HasSuffix(modelLower, "/k3-256k") {
		return s.fallbackPrices["kimi-k3"]
	}
	if strings.Contains(modelLower, "kimi-k2.6") || strings.Contains(modelLower, "kimi-k2-6") {
		return s.fallbackPrices["kimi-k2.6"]
	}
	if strings.Contains(modelLower, "kimi-k2.5") || strings.Contains(modelLower, "kimi-k2-5") {
		return s.fallbackPrices["kimi-k2.5"]
	}
	if strings.Contains(modelLower, "kimi-k2-thinking") {
		return s.fallbackPrices["kimi-k2-thinking"]
	}
	if strings.Contains(modelLower, "kimi-k2") || strings.Contains(modelLower, "kimi/k2") {
		return s.fallbackPrices["kimi-k2"]
	}
	if strings.Contains(modelLower, "minimax-m3") {
		return s.fallbackPrices["minimax-m3"]
	}
	if strings.Contains(modelLower, "minimax-m2.7-highspeed") || strings.Contains(modelLower, "minimax-m2-7-highspeed") {
		return s.fallbackPrices["minimax-m2.7-highspeed"]
	}
	if strings.Contains(modelLower, "minimax-m2.7") || strings.Contains(modelLower, "minimax-m2-7") {
		return s.fallbackPrices["minimax-m2.7"]
	}
	if strings.Contains(modelLower, "minimax-m2.5") || strings.Contains(modelLower, "minimax-m2-5") {
		return s.fallbackPrices["minimax-m2.5"]
	}
	if strings.Contains(modelLower, "minimax-m2.1") || strings.Contains(modelLower, "minimax-m2-1") {
		return s.fallbackPrices["minimax-m2.1"]
	}
	if strings.Contains(modelLower, "minimax-m2") || strings.Contains(modelLower, "minimax-m-2") {
		return s.fallbackPrices["minimax-m2"]
	}
	// 硅基流动 Qwen3 Embedding / Reranker：只白名单 8b/4b/0.6b 三个已知档位，
	// 未知档位不猜测计价；qwen3-vl-reranker-8b 不含 qwen3-reranker-8b 子串，不会误命中。
	for _, family := range []string{"qwen3-embedding", "qwen3-reranker"} {
		if strings.Contains(modelLower, family+"-8b") {
			return s.fallbackPrices[family+"-8b"]
		}
		if strings.Contains(modelLower, family+"-4b") {
			return s.fallbackPrices[family+"-4b"]
		}
		if strings.Contains(modelLower, family+"-0.6b") || strings.Contains(modelLower, family+"-0-6b") {
			return s.fallbackPrices[family+"-0.6b"]
		}
	}

	if strings.Contains(modelLower, "doubao-embedding-vision") {
		return s.fallbackPrices["doubao-embedding-vision"]
	}

	// OpenAI 仅匹配已知 GPT/Codex 族，避免未知 OpenAI 型号误计价。
	if normalized := normalizeKnownOpenAICodexModel(modelLower); normalized != "" {
		switch normalized {
		case "gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-sol", "gpt-6-luna":
			return s.fallbackPrices[normalized]
		case "gpt-6-astra":
			return s.fallbackPrices["gpt-6-astra"]
		case "gpt-5.6-sol":
			return s.fallbackPrices["gpt-5.6-sol"]
		case "gpt-5.6-terra":
			return s.fallbackPrices["gpt-5.6-terra"]
		case "gpt-5.6-luna":
			return s.fallbackPrices["gpt-5.6-luna"]
		case "gpt-5.5-pro":
			return s.fallbackPrices["gpt-5.5-pro"]
		case "gpt-5.5":
			return s.fallbackPrices["gpt-5.5"]
		case "gpt-5.4-mini":
			return s.fallbackPrices["gpt-5.4-mini"]
		case "gpt-5.4-nano":
			return s.fallbackPrices["gpt-5.4-nano"]
		case "gpt-5.4":
			return s.fallbackPrices["gpt-5.4"]
		case "gpt-5.2":
			return s.fallbackPrices["gpt-5.2"]
		case "gpt-5.3-codex", "gpt-5.3-codex-spark":
			return s.fallbackPrices["gpt-5.3-codex"]
		}
	}

	// 供应商前缀不改变同一 Fast 型号的价格，但未知后缀仍走原有未知型号回退。
	switch strings.ToLower(strings.TrimSpace(xai.StripGrokProviderPrefix(model))) {
	case "grok-4.7-fast", "grok-4.7-build-fast":
		return s.fallbackPrices["grok-4.7-fast"]
	}

	switch modelLower {
	case "grok", "grok-latest", "grok-4.6", "grok-4.6-latest":
		return s.fallbackPrices["grok-4.6"]
	case "grok-4.7", "grok-4.7-latest":
		return s.fallbackPrices["grok-4.7"]
	case "grok-4.5", "grok-4.5-latest":
		return s.fallbackPrices["grok-4.5"]
	case "grok-3-mini":
		return s.fallbackPrices["grok-3-mini"]
	case "grok-3-mini-fast":
		return s.fallbackPrices["grok-3-mini-fast"]
	case "grok-4.3":
		return s.fallbackPrices["grok-4.3"]
	case "grok-4.20-0309-reasoning",
		"grok-4.20-0309-non-reasoning",
		"grok-4.20-multi-agent-0309",
		"grok-4.20-reasoning",
		"grok-4.20-non-reasoning":
		return s.fallbackPrices["grok-4.20"]
	case "grok-build", "grok-build-latest", "grok-build-0.1", "grok-composer", "grok-composer-2.5-fast", "composer-2.5":
		return s.fallbackPrices["grok-build-0.1"]
	}

	// 未知 Grok 文本模型（如 grok-5、日期快照或带供应商前缀的名称）沿用当前默认文本价，
	// 避免新模型上线后被静默按零费用结算。
	if pricing := s.grokUnknownTextFamilyFallback(modelLower); pricing != nil {
		return pricing
	}

	return nil
}

func (s *BillingService) grokUnknownTextFamilyFallback(model string) *ModelPricing {
	if s == nil || !isGrokUnknownTextFamilyModel(model) {
		return nil
	}
	return s.fallbackPrices["grok-4.6"]
}

func isGrokUnknownTextFamilyModel(model string) bool {
	native := strings.ToLower(strings.TrimSpace(xai.StripGrokProviderPrefix(model)))
	if isGrokMediaFamilyModel(native) {
		return false
	}
	switch {
	case native == "grok", native == "grok-latest":
		return true
	case strings.HasPrefix(native, "grok-build"),
		strings.HasPrefix(native, "grok-composer"),
		strings.HasPrefix(native, "composer-"):
		return true
	case len(native) > 5 && strings.HasPrefix(native, "grok-"):
		rest := native[len("grok-"):]
		return rest[0] >= '0' && rest[0] <= '9'
	default:
		return false
	}
}

// isGrokMediaFamilyModel 判断模型 ID 是否属于按图片、视频或音频单位计费的媒体族。
// 带版本号的媒体 ID 不能进入未知文本兜底；vision 多模态对话仍按 token 计费。
func isGrokMediaFamilyModel(native string) bool {
	for _, marker := range []string{"imagine", "image", "video", "audio", "speech", "tts", "transcribe", "realtime"} {
		if strings.Contains(native, marker) {
			return true
		}
	}
	return false
}

// GetModelPricing 获取模型价格配置
func (s *BillingService) GetModelPricing(model string) (*ModelPricing, error) {
	// 标准化模型名称（转小写）
	model = strings.ToLower(model)

	// 1. 优先从动态价格服务获取
	if s.pricingService != nil {
		litellmPricing := s.pricingService.GetModelPricing(model)
		// 仅有图片价、无 token 价的条目（如 LiteLLM 的 imagen 类模型）不能用于
		// token 计费：直接返回会把 token 流量按 $0 计费。跳过后走 fallback，
		// 无 fallback 则 fail-closed（ErrModelPricingUnavailable）。
		// 图片计费路径（getDefaultImagePrice / getImageUnitPrice）直接读
		// PricingService，不受影响。
		if litellmPricing != nil && litellmPricing.TokenPricingAbsent {
			litellmPricing = nil
		}
		if litellmPricing != nil {
			if litellmPricing.aliasTarget != "" {
				model = litellmPricing.aliasTarget
			}
			// 启用 5m/1h 分类计费的条件：
			// 1. 存在 1h 价格
			// 2. 1h 价格 > 5m 价格（防止 LiteLLM 数据错误导致少收费）
			price5m := litellmPricing.CacheCreationInputTokenCost
			price1h := litellmPricing.CacheCreationInputTokenCostAbove1hr
			enableBreakdown := price1h > 0 && price1h > price5m
			// 只为新 Sol/Luna 保留目录字段来源，旧 GPT 的已部署补价策略保持原样。
			preserveCatalogPrices := openAIAstraOrSolModelID(model) != "" || isOpenAIGPT61SolModel(model) || isOpenAIGPT61TerraModel(model) || isOpenAIGPT6SolModel(model) || isOpenAIGPT6LunaModel(model)
			return s.applyModelSpecificPricingPolicy(model, &ModelPricing{
				priceOverrides:                             litellmPricing.priceOverrides,
				aliasTarget:                                litellmPricing.aliasTarget,
				InputPricePerToken:                         litellmPricing.InputCostPerToken,
				InputPricePerTokenPriority:                 litellmPricing.InputCostPerTokenPriority,
				OutputPricePerToken:                        litellmPricing.OutputCostPerToken,
				OutputPricePerTokenPriority:                litellmPricing.OutputCostPerTokenPriority,
				CacheCreationPricePerToken:                 litellmPricing.CacheCreationInputTokenCost,
				CacheCreationPricePerTokenPriority:         litellmPricing.CacheCreationInputTokenCostPriority,
				CacheReadPricePerToken:                     litellmPricing.CacheReadInputTokenCost,
				CacheReadPricePerTokenPriority:             litellmPricing.CacheReadInputTokenCostPriority,
				catalogCacheWritePriceExplicit:             preserveCatalogPrices && litellmPricing.CacheCreationInputTokenCostExplicit,
				CacheCreationPriceExplicit:                 preserveCatalogPrices && litellmPricing.priceOverrides.cacheWrite,
				InputPricePerTokenPriorityExplicit:         preserveCatalogPrices && litellmPricing.InputCostPerTokenPriorityExplicit,
				OutputPricePerTokenPriorityExplicit:        preserveCatalogPrices && litellmPricing.OutputCostPerTokenPriorityExplicit,
				CacheCreationPricePerTokenPriorityExplicit: preserveCatalogPrices && litellmPricing.CacheCreationInputTokenCostPriorityExplicit,
				CacheReadPricePerTokenPriorityExplicit:     preserveCatalogPrices && litellmPricing.CacheReadInputTokenCostPriorityExplicit,
				CacheCreation5mPrice:                       price5m,
				CacheCreation1hPrice:                       price1h,
				SupportsCacheBreakdown:                     enableBreakdown,
				SupportsServiceTier:                        litellmPricing.SupportsServiceTier,
				// xAI 的目录语义是达到阈值即进入高档，其他提供商保持严格大于。
				LongContextThresholdInclusive: strings.EqualFold(litellmPricing.LiteLLMProvider, "xai"),
				LongContextInputThreshold:     litellmPricing.LongContextInputTokenThreshold,
				LongContextInputMultiplier:    litellmPricing.LongContextInputCostMultiplier,
				LongContextOutputMultiplier:   litellmPricing.LongContextOutputCostMultiplier,
				ImageInputPricePerToken:       litellmPricing.InputCostPerImageToken,
				ImageCacheReadPricePerToken:   litellmPricing.CacheReadInputImageTokenCost,
				ImageOutputPricePerToken:      litellmPricing.OutputCostPerImageToken,
				MaxReasoningEffortMultiplier:  defaultMaxReasoningEffortMultiplier(model),
			}), nil
		}
	}

	// 2. 使用硬编码回退价格
	fallback := s.getFallbackPricing(model)
	if fallback != nil {
		if _, seen := s.fallbackWarnSeen.LoadOrStore(model, struct{}{}); !seen {
			log.Printf("[Billing] Using fallback pricing for model: %s", model)
		}
		cloned := *fallback
		if cloned.MaxReasoningEffortMultiplier == nil {
			cloned.MaxReasoningEffortMultiplier = defaultMaxReasoningEffortMultiplier(model)
		}
		return s.applyModelSpecificPricingPolicy(model, &cloned), nil
	}

	return nil, fmt.Errorf("%w for model: %s", ErrModelPricingUnavailable, model)
}

// channelTierOverridePrice 根据模型目录中的层级比例推导渠道层级价格。
// 渠道只覆盖普通价时，不能把 priority/Fast 价格也压成普通价。
func channelTierOverridePrice(baseStandard, baseTier, channelStandard float64) float64 {
	if baseStandard > 0 && baseTier > 0 {
		return channelStandard * (baseTier / baseStandard)
	}
	return 0
}

// applyChannelTokenPriceOverrides 应用渠道 token 价格，同时保留模型内置层级比例。
func applyChannelTokenPriceOverrides(pricing *ModelPricing, channelPricing *ChannelModelPricing) {
	if pricing == nil || channelPricing == nil {
		return
	}
	if channelPricing.InputPrice != nil {
		priority := channelTierOverridePrice(pricing.InputPricePerToken, pricing.InputPricePerTokenPriority, *channelPricing.InputPrice)
		pricing.InputPricePerToken = *channelPricing.InputPrice
		pricing.InputPricePerTokenPriority = priority
	}
	if channelPricing.OutputPrice != nil {
		priority := channelTierOverridePrice(pricing.OutputPricePerToken, pricing.OutputPricePerTokenPriority, *channelPricing.OutputPrice)
		pricing.OutputPricePerToken = *channelPricing.OutputPrice
		pricing.OutputPricePerTokenPriority = priority
	}
	if channelPricing.CacheWritePrice != nil {
		basePriority := pricing.CacheCreationPricePerTokenPriority
		if pricing.cacheCreationPriorityDerived {
			// 兜底推导的 priority 价不代表模型原生目录配置；渠道显式
			// 覆盖缓存写价时，应继续保持“未配置 priority”的 fork 语义。
			basePriority = 0
		}
		priority := channelTierOverridePrice(pricing.CacheCreationPricePerToken, basePriority, *channelPricing.CacheWritePrice)
		pricing.CacheCreationPricePerToken = *channelPricing.CacheWritePrice
		pricing.CacheCreationPricePerTokenPriority = priority
		pricing.CacheCreationPriceExplicit = true
		pricing.cacheCreationPriorityDerived = false
		pricing.CacheCreation5mPrice = *channelPricing.CacheWritePrice
		if channelPricing.CacheWrite1hPrice == nil {
			// 兼容旧配置：未拆分时继续让 cache_write_price 覆盖两个 TTL 档位。
			pricing.CacheCreation1hPrice = *channelPricing.CacheWritePrice
		}
	}
	if channelPricing.CacheWrite1hPrice != nil {
		pricing.CacheCreation1hPrice = *channelPricing.CacheWrite1hPrice
		pricing.SupportsCacheBreakdown = true
	}
	// 12h 写入价：显式配置时使用；只配置统一写入价的已有运营者价卡保持统一价，不套用目录 12h 价。
	if channelPricing.CacheWrite12hPrice != nil {
		price := *channelPricing.CacheWrite12hPrice
		pricing.CacheCreation12hPricePerToken = &price
	} else if channelPricing.CacheWritePrice != nil {
		pricing.CacheCreation12hPricePerToken = nil
	}
	if channelPricing.CacheReadPrice != nil {
		priority := channelTierOverridePrice(pricing.CacheReadPricePerToken, pricing.CacheReadPricePerTokenPriority, *channelPricing.CacheReadPrice)
		pricing.CacheReadPricePerToken = *channelPricing.CacheReadPrice
		pricing.CacheReadPricePerTokenPriority = priority
		// 渠道已明确设置统一缓存价，图片缓存也遵循此价格及显式免费配置。
		pricing.ImageCacheReadPricePerToken = 0
	}
}

// GetModelPricingWithChannel 获取模型定价，渠道配置的价格覆盖默认值。
// 渠道存在时，未配置的图片输出价格归零，不回退到默认定价。
func (s *BillingService) GetModelPricingWithChannel(model string, channelPricing *ChannelModelPricing) (*ModelPricing, error) {
	pricing, err := s.GetModelPricing(model)
	if err != nil {
		return nil, err
	}
	if channelPricing == nil {
		return pricing, nil
	}
	// 防止修改 fallbackPrices 中的共享指针
	cloned := *pricing
	pricing = &cloned
	applyChannelTokenPriceOverrides(pricing, channelPricing)
	if channelPricing.ImageOutputPrice != nil {
		pricing.ImageOutputPricePerToken = *channelPricing.ImageOutputPrice
	} else {
		pricing.ImageOutputPricePerToken = 0
	}
	pricing.ImageOutputPriceExplicit = true
	applyChannelImageInputPrice(channelPricing, pricing)
	multiplier, configured := normalizedPriceMultiplier(channelPricing)
	if configured {
		pricing = multiplyModelPricing(pricing, multiplier)
	}
	applyChannelFastModeMultiplier(pricing, channelPricing)
	applyChannelFlexMultiplier(pricing, channelPricing)
	if channelPricing.MaxReasoningEffortMultiplier != nil {
		pricing.MaxReasoningEffortMultiplier = channelPricing.MaxReasoningEffortMultiplier
	}
	pricing.ReasoningEffortMultipliers = cloneReasoningEffortMultipliers(channelPricing.ReasoningEffortMultipliers)
	return pricing, nil
}

// --- 统一计费入口 ---

// CostInput 统一计费输入
type CostInput struct {
	Ctx                      context.Context
	Model                    string
	GroupID                  *int64 // 用于渠道定价查找
	Group                    *Group
	Tokens                   UsageTokens
	RequestCount             int     // 按次计费时使用
	UsageUnits               float64 // 音频等连续计量单位（分钟/小时/百万字符）
	SizeTier                 string  // 按次/图片模式的层级标签（"1K","2K","4K","HD" 等）
	VideoResolution          string  // 视频专用分辨率，不使用图片或聊天上下文档位
	HasReferenceVideo        bool
	VideoTokens              *int64 // nil 表示缺少可信用量，显式零值可以结算为免费
	VideoReferenceImageCount *int   // 仅视频固定附加费使用，未知图片数量不能作为零张收费
	RateMultiplier           float64
	PricingAt                time.Time             // 渠道分时定价使用的计费时刻
	ServiceTier              string                // "priority","flex","" 等
	ReasoningEffort          string                // 最终转发的推理档位，按已配置档位倍率及旧 Max 回退结算
	Resolver                 *ModelPricingResolver // 定价解析器
	Resolved                 *ResolvedPricing      // 可选：预解析的定价结果（避免重复 Resolve 调用）
}

// CalculateCostUnified 统一计费入口，支持三种计费模式。
// 使用 ModelPricingResolver 解析定价，然后根据 BillingMode 分发计算。
func (s *BillingService) CalculateCostUnified(input CostInput) (*CostBreakdown, error) {
	if input.Resolver == nil {
		// 无 Resolver，回退到旧路径；沿用请求计费时点（GPT-6.2 Ultrafast 倍率按时点切换）。
		breakdown, err := s.calculateCostInternalAt(input.Model, input.Tokens, input.RateMultiplier, input.ServiceTier, nil, input.PricingAt)
		if err == nil {
			applyCostBreakdownMultiplier(breakdown, maxReasoningEffortBillingMultiplier(input.Model, input.ReasoningEffort, nil))
		}
		return breakdown, err
	}

	// 优先使用预解析结果，避免重复 Resolve 调用
	resolved := input.Resolved
	if resolved == nil {
		resolved = input.Resolver.Resolve(input.Ctx, PricingInput{
			Model:   input.Model,
			GroupID: input.GroupID,
			Group:   input.Group,
		})
	}

	// 保存时强制 > 0；若仍有负数泄漏（缓存/迁移残留），按 0 处理避免按 1x 误扣。
	if input.RateMultiplier < 0 {
		input.RateMultiplier = 0
	}

	var breakdown *CostBreakdown
	var err error
	switch resolved.Mode {
	case BillingModeVideoToken, BillingModeVideoPerRequest:
		breakdown, err = calculateVideoMatrixCost(input, resolved)
	case BillingModeVideo:
		if resolved.channelPricing != nil && (len(resolved.channelPricing.VideoPrices) > 0 || resolved.channelPricing.VideoImageInputPricing != nil || resolved.channelPricing.VideoFallbackPrice != nil) {
			breakdown, err = calculateVideoMatrixCost(input, resolved)
		} else {
			breakdown, err = s.calculatePerRequestCost(resolved, input)
		}
	case BillingModePerRequest, BillingModeImage:
		breakdown, err = s.calculatePerRequestCost(resolved, input)
	default: // BillingModeToken
		breakdown, err = s.calculateTokenCost(resolved, input)
	}
	if err == nil && breakdown != nil {
		breakdown.BillingMode = string(resolved.Mode)
		if breakdown.BillingMode == "" {
			breakdown.BillingMode = string(BillingModeToken)
		}
	}
	return breakdown, err
}

// calculateTokenCost 按 token 区间计费
func (s *BillingService) calculateTokenCost(resolved *ResolvedPricing, input CostInput) (*CostBreakdown, error) {
	totalContext := input.Tokens.InputTokens + input.Tokens.CacheCreationTokens + input.Tokens.CacheReadTokens

	pricing := input.Resolver.GetIntervalPricing(resolved, totalContext)
	if pricing == nil {
		return nil, fmt.Errorf("no pricing available for model: %s: %w", input.Model, ErrModelPricingUnavailable)
	}

	// 同一次计算固定峰谷时点，沿用请求的 PricingAt。
	pricingAt := input.PricingAt
	if pricingAt.IsZero() {
		pricingAt = timezone.Now()
	}
	policyModel := input.Model
	if resolved.Source == PricingSourceLiteLLM && pricing.aliasTarget != "" {
		policyModel = pricing.aliasTarget
	}
	pricing = s.applyModelSpecificPricingPolicyAt(policyModel, pricing, resolved.Source == PricingSourceLiteLLM || resolved.Source == PricingSourceFallback, pricingAt)
	if resolved.Source == PricingSourceLiteLLM || resolved.Source == PricingSourceFallback {
		pricing = applyDeepSeekPeakPricing(policyModel, pricing, pricingAt)
	}

	// 长上下文定价仅在无区间定价且分组允许时应用（区间定价已包含上下文分层）。
	applyLongCtx := len(resolved.Intervals) == 0 && resolved.longContextPricingEnabled

	breakdown := s.computeTokenBreakdown(pricing, input.Tokens, input.RateMultiplier, input.ServiceTier, applyLongCtx)
	applyCostBreakdownMultiplier(breakdown, resolvedChannelTimeMultiplier(resolved, input.PricingAt))
	applyCostBreakdownMultiplier(breakdown, reasoningEffortBillingMultiplier(input.Model, input.ReasoningEffort, pricing))
	return breakdown, nil
}

// computeTokenBreakdown 是 token 计费的核心逻辑，由 calculateTokenCost 和 calculateCostInternal 共用。
// applyLongCtx 控制是否检查长上下文定价（区间定价已自含上下文分层，不需要额外应用）。
func (s *BillingService) computeTokenBreakdown(
	pricing *ModelPricing, tokens UsageTokens,
	rateMultiplier float64, serviceTier string,
	applyLongCtx bool,
) *CostBreakdown {
	// 保存时强制 > 0；若仍有负数泄漏，按 0 处理避免按 1x 误扣。
	if rateMultiplier < 0 {
		rateMultiplier = 0
	}

	inputPrice := pricing.InputPricePerToken
	outputPrice := pricing.OutputPricePerToken
	cacheReadPrice := pricing.CacheReadPricePerToken
	cacheCreationPrice := pricing.CacheCreationPricePerToken
	// cacheCreationPricing 在 priority 档位下携带按比例换算后的 12h 写入价，其余字段与 pricing 一致。
	cacheCreationPricing := pricing
	cacheCreationMultiplier := 1.0
	tierMultiplier := 1.0

	tier := normalizeBillingServiceTier(serviceTier)
	if tier == "priority" || tier == "fast" {
		if fastMultiplier, configured := normalizedFastModeMultiplier(pricing); configured {
			// 渠道显式倍率以普通模式最终价为基准，避免和模型内置 priority 价重复叠乘。
			tierMultiplier = fastMultiplier
		} else if usePriorityServiceTierPricing(serviceTier, pricing) {
			if pricing.InputPricePerTokenPriority > 0 || pricing.InputPricePerTokenPriorityExplicit {
				inputPrice = pricing.InputPricePerTokenPriority
			}
			if pricing.OutputPricePerTokenPriority > 0 || pricing.OutputPricePerTokenPriorityExplicit {
				outputPrice = pricing.OutputPricePerTokenPriority
			}
			if pricing.CacheReadPricePerTokenPriority > 0 || pricing.CacheReadPricePerTokenPriorityExplicit {
				cacheReadPrice = pricing.CacheReadPricePerTokenPriority
			}
			if pricing.CacheCreationPricePerTokenPriority > 0 || pricing.CacheCreationPricePerTokenPriorityExplicit {
				cacheCreationPrice = pricing.CacheCreationPricePerTokenPriority
			}
			// 12h 写入价按普通缓存写入价→priority 价的比例换算；普通写入价为 0 时退回输入价比例，
			// 二者都无法推导（免费短写入与免费输入）时使用档位倍率。
			if pricing.CacheCreation12hPricePerToken != nil {
				ratio := configuredServiceTierMultiplier(serviceTier, pricing)
				if pricing.CacheCreationPricePerToken > 0 {
					ratio = cacheCreationPrice / pricing.CacheCreationPricePerToken
				} else if pricing.InputPricePerToken > 0 {
					ratio = inputPrice / pricing.InputPricePerToken
				}
				cloned := *pricing
				price := *pricing.CacheCreation12hPricePerToken * ratio
				cloned.CacheCreation12hPricePerToken = &price
				cacheCreationPricing = &cloned
			}
		} else {
			tierMultiplier = serviceTierCostMultiplier(serviceTier)
		}
	} else {
		tierMultiplier = configuredServiceTierMultiplier(serviceTier, pricing)
	}

	longContextPricingEligible := applyLongCtx && s.shouldApplySessionLongContextPricing(tokens, pricing)
	var baselineCost *CostBreakdown
	if longContextPricingEligible {
		baselineCost = s.computeTokenBreakdown(pricing, tokens, rateMultiplier, serviceTier, false)
		// 未配置的一侧倍率按 1 计，避免部分覆盖条目把对应分项算成免费。
		longContextInputMultiplier := longContextMultiplierOrOne(pricing.LongContextInputMultiplier)
		inputPrice *= longContextInputMultiplier
		outputPrice *= longContextMultiplierOrOne(pricing.LongContextOutputMultiplier)
		// 缓存读取本质上是输入侧的复用，应与 input 一同应用长上下文倍率；
		// 否则 cache hit 越多，少计的费用越多（见 #2293）。
		cacheReadPrice *= longContextInputMultiplier
		// 缓存创建（cache_write）也是输入侧操作，三档价格（标准 / 5m / 1h）
		// 都通过 computeCacheCreationCost 直接读取 pricing.*，不会经过这里
		// 的倍率修改，因此显式向下传一个倍率，避免长上下文场景下被漏乘。
		cacheCreationMultiplier = longContextInputMultiplier
	}

	bd := &CostBreakdown{}
	// 分离图片输入 token 与文本输入 token（多模态 embedding、图片编辑等图文不同价场景）。
	// InputCost 仅计文本输入，图片输入费用单独记入 ImageInputCost，便于对账；总额不变。
	// ImageInputTokens 为 0 时（绝大多数 chat/vision 流量）走原始单价路径，行为不变。
	if tokens.ImageInputTokens > 0 {
		imageInputTokens := tokens.ImageInputTokens
		textInputTokens := tokens.InputTokens - imageInputTokens
		if textInputTokens < 0 {
			textInputTokens = 0
			imageInputTokens = tokens.InputTokens
		}
		imageInputPrice := pricing.ImageInputPricePerToken
		if imageInputPrice == 0 {
			imageInputPrice = inputPrice
		}
		bd.InputCost = float64(textInputTokens) * inputPrice
		bd.ImageInputCost = float64(imageInputTokens) * imageInputPrice
	} else {
		bd.InputCost = float64(tokens.InputTokens) * inputPrice
	}

	// 分离图片输出 token 与文本输出 token
	textOutputTokens := tokens.OutputTokens - tokens.ImageOutputTokens
	if textOutputTokens < 0 {
		textOutputTokens = 0
	}
	bd.OutputCost = float64(textOutputTokens) * outputPrice

	// 图片输出 token 费用（独立费率）
	if tokens.ImageOutputTokens > 0 {
		imgPrice := pricing.ImageOutputPricePerToken
		if imgPrice == 0 && !pricing.ImageOutputPriceExplicit {
			imgPrice = outputPrice
		}
		bd.ImageOutputCost = float64(tokens.ImageOutputTokens) * imgPrice
	}

	// 缓存创建费用
	bd.CacheCreationCost = s.computeCacheCreationCost(cacheCreationPricing, tokens, cacheCreationPrice, cacheCreationMultiplier)

	bd.CacheReadCost = float64(tokens.CacheReadTokens) * cacheReadPrice
	// 图片缓存已包含在总缓存 token 内，只替换其价格，不重复累加数量。
	if imageCached := min(max(tokens.ImageCacheReadTokens, 0), max(tokens.CacheReadTokens, 0)); imageCached > 0 && pricing.ImageCacheReadPricePerToken > 0 {
		bd.CacheReadCost = float64(tokens.CacheReadTokens-imageCached)*cacheReadPrice + float64(imageCached)*pricing.ImageCacheReadPricePerToken
	}

	if tierMultiplier != 1.0 {
		bd.InputCost *= tierMultiplier
		bd.ImageInputCost *= tierMultiplier
		bd.OutputCost *= tierMultiplier
		bd.ImageOutputCost *= tierMultiplier
		bd.CacheCreationCost *= tierMultiplier
		bd.CacheReadCost *= tierMultiplier
	}

	bd.TotalCost = bd.InputCost + bd.ImageInputCost + bd.OutputCost + bd.ImageOutputCost +
		bd.CacheCreationCost + bd.CacheReadCost
	bd.ActualCost = bd.TotalCost * rateMultiplier
	bd.LongContextBillingApplied = baselineCost != nil && bd.ActualCost > baselineCost.ActualCost

	return bd
}

// computeCacheCreationCost 计算缓存创建费用（支持 5m/1h 分类或标准计费）。
// multiplier 用于长上下文等场景下的整体价格缩放（普通调用传 1.0 即可）。
func (s *BillingService) computeCacheCreationCost(pricing *ModelPricing, tokens UsageTokens, price, multiplier float64) float64 {
	// OpenAI 30m/12h 写入优先：两档互斥且覆盖总量，不再叠加总量或复用 Anthropic 5m/1h 分档。
	if cost, ok := openAICacheCreationTTLCost(tokens, price, pricing.CacheCreation12hPricePerToken); ok {
		return cost * multiplier
	}
	if pricing.SupportsCacheBreakdown && (pricing.CacheCreation5mPrice > 0 || pricing.CacheCreation1hPrice > 0) {
		// 分时长价格同样遵循已选服务档的缓存写入倍率，避免 Fast 仍按普通价结算。
		multiplier *= cacheCreationSelectedPriceMultiplier(pricing, price)
		cacheCreation5mTokens, cacheCreation1hTokens := allocateCacheCreationBillingTokens(tokens)
		return float64(cacheCreation5mTokens)*pricing.CacheCreation5mPrice*multiplier +
			float64(cacheCreation1hTokens)*pricing.CacheCreation1hPrice*multiplier
	}
	return float64(tokens.CacheCreationTokens) * price * multiplier
}

func allocateCacheCreationBillingTokens(tokens UsageTokens) (int, int) {
	cacheCreation5mTokens, cacheCreation1hTokens := normalizeCacheCreationBreakdown(tokens)
	if tokens.CacheCreationTokens > 0 {
		cacheCreation5mTokens += tokens.CacheCreationTokens - cacheCreation5mTokens - cacheCreation1hTokens
	}
	return cacheCreation5mTokens, cacheCreation1hTokens
}

// openAICacheCreationTTLCost 计算 OpenAI 30m/12h 拆分写入费用：30m 按普通缓存写入价，
// 12h 按 12h 单价（未配置时沿用普通价）。拆分无效或缺失时返回 false，交回原有计价。
func openAICacheCreationTTLCost(tokens UsageTokens, shortPrice float64, longPrice *float64) (float64, bool) {
	a, b := tokens.CacheCreation30mTokens, tokens.CacheCreation12hTokens
	if tokens.CacheCreationTokens <= 0 || a < 0 || b < 0 || a > tokens.CacheCreationTokens || b != tokens.CacheCreationTokens-a {
		return 0, false
	}
	p := shortPrice
	if longPrice != nil {
		p = *longPrice
	}
	return float64(a)*shortPrice + float64(b)*p, true
}

// cacheCreationSelectedPriceMultiplier 让缓存时长明细和聚合单价使用相同的服务档比例。
// 普通缓存价为零时无法推导比例，保留显式 TTL 定价，由外层统一倍率处理。
func cacheCreationSelectedPriceMultiplier(pricing *ModelPricing, selectedPrice float64) float64 {
	if pricing.CacheCreationPricePerToken > 0 {
		return selectedPrice / pricing.CacheCreationPricePerToken
	}
	return 1
}

// normalizeCacheCreationBreakdown 在聚合值为正且 TTL 明细相互矛盾时封顶明细，
// 并在整数 token 约束下尽量保留上游报告的比例。
func normalizeCacheCreationBreakdown(tokens UsageTokens) (int, int) {
	cacheCreation5mTokens := tokens.CacheCreation5mTokens
	cacheCreation1hTokens := tokens.CacheCreation1hTokens
	aggregate := tokens.CacheCreationTokens
	if cacheCreation5mTokens < 0 {
		cacheCreation5mTokens = 0
	}
	if cacheCreation1hTokens < 0 {
		cacheCreation1hTokens = 0
	}
	if aggregate <= 0 || (cacheCreation5mTokens <= aggregate && cacheCreation1hTokens <= aggregate-cacheCreation5mTokens) {
		return cacheCreation5mTokens, cacheCreation1hTokens
	}

	detailTotal := float64(cacheCreation5mTokens) + float64(cacheCreation1hTokens)
	normalized5mTokens := math.Round(float64(aggregate) * float64(cacheCreation5mTokens) / detailTotal)
	if normalized5mTokens >= float64(aggregate) {
		cacheCreation5mTokens = aggregate
	} else {
		cacheCreation5mTokens = int(normalized5mTokens)
	}
	return cacheCreation5mTokens, aggregate - cacheCreation5mTokens
}

// calculatePerRequestCost 按次/图片计费
func (s *BillingService) calculatePerRequestCost(resolved *ResolvedPricing, input CostInput) (*CostBreakdown, error) {
	units := input.UsageUnits
	if units <= 0 {
		count := input.RequestCount
		if count <= 0 {
			count = 1
		}
		units = float64(count)
	}

	var unitPrice float64
	var priceFound bool

	if input.SizeTier != "" {
		unitPrice, priceFound = input.Resolver.GetRequestTierPriceValue(resolved, input.SizeTier)
	}

	if !priceFound {
		totalContext := input.Tokens.InputTokens + input.Tokens.CacheCreationTokens + input.Tokens.CacheReadTokens
		unitPrice, priceFound = input.Resolver.GetRequestTierPriceByContextValue(resolved, totalContext)
	}

	// 回退到默认按次价格
	if !priceFound {
		unitPrice = resolved.DefaultPerRequestPrice
	}

	totalCost := unitPrice * units
	actualCost := totalCost * input.RateMultiplier

	return &CostBreakdown{
		TotalCost:  totalCost,
		ActualCost: actualCost,
	}, nil
}

// CalculateCost 计算使用费用
func (s *BillingService) CalculateCost(model string, tokens UsageTokens, rateMultiplier float64) (*CostBreakdown, error) {
	return s.calculateCostInternal(model, tokens, rateMultiplier, "", nil)
}

func (s *BillingService) CalculateCostWithServiceTier(model string, tokens UsageTokens, rateMultiplier float64, serviceTier string) (*CostBreakdown, error) {
	return s.calculateCostInternal(model, tokens, rateMultiplier, serviceTier, nil)
}

func (s *BillingService) calculateCostInternal(model string, tokens UsageTokens, rateMultiplier float64, serviceTier string, channelPricing *ChannelModelPricing) (*CostBreakdown, error) {
	return s.calculateCostInternalAt(model, tokens, rateMultiplier, serviceTier, channelPricing, time.Time{})
}

// calculateCostInternalAt 与 calculateCostInternal 相同，但按指定计费时点（零值为当前时刻）
// 重新确定随时点变化的 Ultrafast 倍率。
func (s *BillingService) calculateCostInternalAt(model string, tokens UsageTokens, rateMultiplier float64, serviceTier string, channelPricing *ChannelModelPricing, pricingAt time.Time) (*CostBreakdown, error) {
	var pricing *ModelPricing
	var err error
	if channelPricing != nil {
		pricing, err = s.GetModelPricingWithChannel(model, channelPricing)
	} else {
		pricing, err = s.GetModelPricing(model)
	}
	if err != nil {
		return nil, err
	}
	if channelPricing == nil {
		pricing = applyDeepSeekPeakPricing(model, pricing, time.Time{})
	}
	// 取价时已按当前时刻写入 Ultrafast 倍率；指定了计费时点时按该时点重算，克隆避免修改共享价卡。
	if !pricingAt.IsZero() && pricing != nil && pricing.UltrafastMultiplier > 0 && openAIModelSupportsUltrafast(model) {
		cloned := *pricing
		cloned.UltrafastMultiplier = openAIUltrafastMultiplier(normalizeKnownOpenAICodexModel(model), pricingAt)
		pricing = &cloned
	}

	return s.computeTokenBreakdown(pricing, tokens, rateMultiplier, serviceTier, true), nil
}

func (s *BillingService) applyModelSpecificPricingPolicy(model string, pricing *ModelPricing) *ModelPricing {
	return s.applyModelSpecificPricingPolicyEx(model, pricing, true)
}

// openAIGPT62UltrafastStandardFrom 是 GPT-6.2 Ultrafast 恢复 6 倍的时点：
// 2027-03-01 00:00 太平洋时间（夏令时前）即 08:00 UTC。
var openAIGPT62UltrafastStandardFrom = time.Date(2027, time.March, 1, 8, 0, 0, 0, time.UTC)

// openAIUltrafastMultiplier 返回模型 Ultrafast 价格倍率；按请求时点计算（含延迟结算）。
// GPT-6.2 在 2027-03-01 08:00 UTC 前为 3 倍，其余支持 Ultrafast 的模型为 6 倍。
func openAIUltrafastMultiplier(model string, at time.Time) float64 {
	if at.IsZero() {
		at = timezone.Now()
	}
	if isOpenAIGPT62Model(model) && at.Before(openAIGPT62UltrafastStandardFrom) {
		return 3
	}
	return 6
}

// applyModelSpecificPricingPolicyEx 应用模型专属定价修正；forceDeepSeekRates 为 false
// 时保留分组/渠道对 DeepSeek 的显式价格，避免官方价覆盖运营者配置。
// applyOpenAI12hCacheWriteDefault 为 OpenAI 缓存写入溢价模型补 12 小时写入价（输入价 2.5 倍）；
// 已有 12h 价或运营者显式配置了统一写入价时保持不变，且只在上游实际上报 12h 拆分时生效。
func applyOpenAI12hCacheWriteDefault(pricing *ModelPricing) {
	if pricing == nil || pricing.CacheCreation12hPricePerToken != nil || pricing.CacheCreationPriceExplicit {
		return
	}
	price := pricing.InputPricePerToken * 2.5
	pricing.CacheCreation12hPricePerToken = &price
}

func (s *BillingService) applyModelSpecificPricingPolicyEx(model string, pricing *ModelPricing, forceDeepSeekRates bool) *ModelPricing {
	return s.applyModelSpecificPricingPolicyAt(model, pricing, forceDeepSeekRates, time.Time{})
}

// applyModelSpecificPricingPolicyAt 与 applyModelSpecificPricingPolicyEx 相同，但使用指定计费时点
// （零值表示当前时刻），供需要按时点切换倍率的模型使用。
func (s *BillingService) applyModelSpecificPricingPolicyAt(model string, pricing *ModelPricing, forceDeepSeekRates bool, pricingAt time.Time) *ModelPricing {
	if pricing == nil {
		return nil
	}
	if forceDeepSeekRates && isDeepSeekModel(model) {
		return applyDeepSeekOfficialPricing(model, pricing)
	}
	normalized := normalizeKnownOpenAICodexModel(model)
	if isOpenAIGPT6AstraModel(normalized) {
		// 在最终普通价上应用 Ultrafast，不覆盖渠道价或显式零价。
		cloned := *pricing
		cloned.UltrafastMultiplier = 6
		applyOpenAI12hCacheWriteDefault(&cloned)
		return &cloned
	}
	if openAIAstraOrSolModelID(normalized) != "" || isOpenAIGPT61SolModel(normalized) || isOpenAIGPT61TerraModel(normalized) || isOpenAIGPT6SolModel(normalized) || isOpenAIGPT6LunaModel(normalized) {
		// 目录与 override 的显式价格优先；只有缺失项才补官方 1.25x/2x。
		// 每次克隆，避免渠道覆盖修改共享目录或静态回退价。
		cloned := *pricing
		if !cloned.CacheCreationPriceExplicit && !cloned.catalogCacheWritePriceExplicit && cloned.CacheCreationPricePerToken <= 0 {
			cloned.CacheCreationPricePerToken = cloned.InputPricePerToken * 1.25
		}
		if !cloned.InputPricePerTokenPriorityExplicit && cloned.InputPricePerTokenPriority <= 0 {
			cloned.InputPricePerTokenPriority = cloned.InputPricePerToken * 2
		}
		if !cloned.OutputPricePerTokenPriorityExplicit && cloned.OutputPricePerTokenPriority <= 0 {
			cloned.OutputPricePerTokenPriority = cloned.OutputPricePerToken * 2
		}
		if !cloned.CacheCreationPricePerTokenPriorityExplicit && cloned.CacheCreationPricePerTokenPriority <= 0 {
			cloned.CacheCreationPricePerTokenPriority = cloned.CacheCreationPricePerToken * 2
		}
		if !cloned.CacheReadPricePerTokenPriorityExplicit && cloned.CacheReadPricePerTokenPriority <= 0 {
			cloned.CacheReadPricePerTokenPriority = cloned.CacheReadPricePerToken * 2
		}
		// GPT-6.1 Sol、GPT-6.2 与 Astra 一样提供 Ultrafast；门控与计费共用同一判定，
		// 倍率按计费时点决定（GPT-6.2 在 2027-03-01 前为 3 倍）。
		if openAIModelSupportsUltrafast(normalized) {
			cloned.UltrafastMultiplier = openAIUltrafastMultiplier(normalized, pricingAt)
		}
		applyOpenAI12hCacheWriteDefault(&cloned)
		return &cloned
	}
	usesCacheWritePremium := isOpenAIGPT56Model(normalized)
	needsCacheCreationPolicy := usesCacheWritePremium && !pricing.CacheCreationPriceExplicit && (pricing.CacheCreationPricePerToken <= 0 ||
		(pricing.InputPricePerTokenPriority > 0 && pricing.CacheCreationPricePerTokenPriority <= 0))
	// GPT-5.6 同样使用 12 小时写入价（GPT-6 系列已在上方分支处理）。
	uses12hCacheWritePrice := usesCacheWritePremium && pricing.CacheCreation12hPricePerToken == nil && !pricing.CacheCreationPriceExplicit
	fastRatio := openAIModelFastPricingRatio(normalized)
	if !needsCacheCreationPolicy && !uses12hCacheWritePrice && fastRatio <= 0 {
		return pricing
	}
	cloned := *pricing
	if usesCacheWritePremium && !cloned.CacheCreationPriceExplicit {
		if cloned.CacheCreationPricePerToken <= 0 {
			cloned.CacheCreationPricePerToken = cloned.InputPricePerToken * 1.25
		}
		if cloned.CacheCreationPricePerTokenPriority <= 0 {
			cloned.CacheCreationPricePerTokenPriority = cloned.InputPricePerTokenPriority * 1.25
		}
	}
	if uses12hCacheWritePrice {
		applyOpenAI12hCacheWriteDefault(&cloned)
	}
	if fastRatio > 0 {
		enforceOpenAIFastPricingRatio(&cloned, fastRatio)
	}
	return &cloned
}

// longContextMultiplierOrOne 将未配置的长上下文倍率归一为 1。
func longContextMultiplierOrOne(multiplier float64) float64 {
	if multiplier <= 0 {
		return 1
	}
	return multiplier
}

// openAIModelFastPricingRatio 返回已登记 OpenAI 模型的 Fast/priority 标准价倍率。
// GPT-6 Sol/Luna、GPT-5.6 和 GPT-5.4 为 2x，GPT-5.5 为 2.5x。未定义 Fast
// 档的模型（如 gpt-5.5-pro、gpt-5.4-mini/nano）返回 0。
func openAIModelFastPricingRatio(normalized string) float64 {
	switch normalized {
	case "gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-sol", "gpt-6-luna", "gpt-5.4", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna":
		return 2.0
	case "gpt-5.5":
		return 2.5
	default:
		return 0
	}
}

// enforceOpenAIFastPricingRatio 把 priority 档价格改写为「标准价 × ratio」。
// 本地/远程 LiteLLM 目录可能只带官方旧口径（如 gpt-5.5 priority 仍标 2x），
// 直接采用会导致 Fast 模式少计费；这里按业务倍率兜底修正，且对已正确的
// fallback 条目（2x/2.5x）是幂等的。computeTokenBreakdown 在 priority 价格
// 存在时走显式档位价、不再叠加通用 tier 倍率，因此不会重复乘价。
func enforceOpenAIFastPricingRatio(pricing *ModelPricing, ratio float64) {
	if pricing == nil || ratio <= 0 {
		return
	}
	pricing.InputPricePerTokenPriority = pricing.InputPricePerToken * ratio
	pricing.OutputPricePerTokenPriority = pricing.OutputPricePerToken * ratio
	if pricing.CacheReadPricePerToken > 0 {
		pricing.CacheReadPricePerTokenPriority = pricing.CacheReadPricePerToken * ratio
	}
	// 渠道显式覆盖缓存写价格时，保留其是否配置 priority 的原语义，
	// 不因模型 Fast 兜底倍率凭空生成未配置的档位价。
	if !pricing.CacheCreationPriceExplicit && pricing.CacheCreationPricePerToken > 0 {
		hadNativePriority := pricing.CacheCreationPricePerTokenPriority > 0
		pricing.CacheCreationPricePerTokenPriority = pricing.CacheCreationPricePerToken * ratio
		pricing.cacheCreationPriorityDerived = !hadNativePriority && pricing.CacheCreationPricePerTokenPriority > 0
	}
}

func (s *BillingService) shouldApplySessionLongContextPricing(tokens UsageTokens, pricing *ModelPricing) bool {
	if pricing == nil || pricing.LongContextInputThreshold <= 0 {
		return false
	}
	if pricing.LongContextInputMultiplier <= 1 && pricing.LongContextOutputMultiplier <= 1 {
		return false
	}
	totalInputTokens := tokens.InputTokens + tokens.CacheCreationTokens + tokens.CacheReadTokens
	if pricing.LongContextThresholdInclusive {
		return totalInputTokens >= pricing.LongContextInputThreshold
	}
	return totalInputTokens > pricing.LongContextInputThreshold
}

// CalculateCostWithConfig 使用配置中的默认倍率计算费用
func (s *BillingService) CalculateCostWithConfig(model string, tokens UsageTokens) (*CostBreakdown, error) {
	multiplier := s.cfg.Default.RateMultiplier
	if multiplier <= 0 {
		multiplier = 1.0
	}
	return s.CalculateCost(model, tokens, multiplier)
}

// CalculateCostWithLongContext 计算费用，支持长上下文双倍计费
// threshold: 阈值（如 200000），超过此值的部分按 extraMultiplier 倍计费
// extraMultiplier: 超出部分的倍率（如 2.0 表示双倍）
//
// 示例：缓存 210k + 输入 10k = 220k，阈值 200k，倍率 2.0
// 拆分为：范围内 (200k, 0) + 范围外 (10k, 10k)
// 范围内正常计费，范围外 × 2 计费
func (s *BillingService) CalculateCostWithLongContext(model string, tokens UsageTokens, rateMultiplier float64, threshold int, extraMultiplier float64) (*CostBreakdown, error) {
	return s.CalculateCostWithLongContextAndServiceTier(model, tokens, rateMultiplier, threshold, extraMultiplier, "")
}

// CalculateCostWithLongContextAndServiceTier 同时应用长上下文与 Fast/Flex 层级价格。
func (s *BillingService) CalculateCostWithLongContextAndServiceTier(model string, tokens UsageTokens, rateMultiplier float64, threshold int, extraMultiplier float64, serviceTier string) (*CostBreakdown, error) {
	// 未启用长上下文计费，直接走正常计费
	if threshold <= 0 || extraMultiplier <= 1 {
		return s.CalculateCostWithServiceTier(model, tokens, rateMultiplier, serviceTier)
	}

	// 计算总输入 token（缓存读取 + 新输入）
	total := tokens.CacheReadTokens + tokens.InputTokens
	if total <= threshold {
		return s.CalculateCostWithServiceTier(model, tokens, rateMultiplier, serviceTier)
	}

	// 拆分成范围内和范围外
	var inRangeCacheTokens, inRangeInputTokens int
	var outRangeCacheTokens, outRangeInputTokens int

	if tokens.CacheReadTokens >= threshold {
		// 缓存已超过阈值：范围内只有缓存，范围外是超出的缓存+全部输入
		inRangeCacheTokens = threshold
		inRangeInputTokens = 0
		outRangeCacheTokens = tokens.CacheReadTokens - threshold
		outRangeInputTokens = tokens.InputTokens
	} else {
		// 缓存未超过阈值：范围内是全部缓存+部分输入，范围外是剩余输入
		inRangeCacheTokens = tokens.CacheReadTokens
		inRangeInputTokens = threshold - tokens.CacheReadTokens
		outRangeCacheTokens = 0
		outRangeInputTokens = tokens.InputTokens - inRangeInputTokens
	}

	// 范围内部分：正常计费
	inRangeTokens := UsageTokens{
		InputTokens:           inRangeInputTokens,
		OutputTokens:          tokens.OutputTokens, // 输出只算一次
		CacheCreationTokens:   tokens.CacheCreationTokens,
		CacheReadTokens:       inRangeCacheTokens,
		CacheCreation5mTokens: tokens.CacheCreation5mTokens,
		CacheCreation1hTokens: tokens.CacheCreation1hTokens,
		ImageOutputTokens:     tokens.ImageOutputTokens,
	}
	inRangeCost, err := s.CalculateCostWithServiceTier(model, inRangeTokens, rateMultiplier, serviceTier)
	if err != nil {
		return nil, err
	}

	// 范围外部分：× extraMultiplier 计费
	outRangeTokens := UsageTokens{
		InputTokens:     outRangeInputTokens,
		CacheReadTokens: outRangeCacheTokens,
	}
	outRangeCost, err := s.CalculateCostWithServiceTier(model, outRangeTokens, rateMultiplier*extraMultiplier, serviceTier)
	if err != nil {
		return inRangeCost, fmt.Errorf("out-range cost: %w", err)
	}

	// 合并成本
	return &CostBreakdown{
		InputCost:                 inRangeCost.InputCost + outRangeCost.InputCost,
		ImageInputCost:            inRangeCost.ImageInputCost + outRangeCost.ImageInputCost,
		OutputCost:                inRangeCost.OutputCost,
		ImageOutputCost:           inRangeCost.ImageOutputCost,
		CacheCreationCost:         inRangeCost.CacheCreationCost,
		CacheReadCost:             inRangeCost.CacheReadCost + outRangeCost.CacheReadCost,
		TotalCost:                 inRangeCost.TotalCost + outRangeCost.TotalCost,
		ActualCost:                inRangeCost.ActualCost + outRangeCost.ActualCost,
		LongContextBillingApplied: outRangeCost.ActualCost > 0,
	}, nil
}

// ListSupportedModels 列出所有支持的模型（现在总是返回true，因为有模糊匹配）
func (s *BillingService) ListSupportedModels() []string {
	models := make([]string, 0)
	// 返回回退价格支持的模型系列
	for model := range s.fallbackPrices {
		models = append(models, model)
	}
	return models
}

// IsModelSupported 检查模型是否支持（现在总是返回true，因为有模糊匹配回退）
func (s *BillingService) IsModelSupported(model string) bool {
	// 所有Claude模型都有回退价格支持
	modelLower := strings.ToLower(model)
	return strings.Contains(modelLower, "claude") ||
		strings.Contains(modelLower, "opus") ||
		strings.Contains(modelLower, "sonnet") ||
		strings.Contains(modelLower, "haiku")
}

// GetEstimatedCost 估算费用（用于前端展示）
func (s *BillingService) GetEstimatedCost(model string, estimatedInputTokens, estimatedOutputTokens int) (float64, error) {
	tokens := UsageTokens{
		InputTokens:  estimatedInputTokens,
		OutputTokens: estimatedOutputTokens,
	}

	breakdown, err := s.CalculateCostWithConfig(model, tokens)
	if err != nil {
		return 0, err
	}

	return breakdown.ActualCost, nil
}

// GetPricingServiceStatus 获取价格服务状态
func (s *BillingService) GetPricingServiceStatus() map[string]any {
	if s.pricingService != nil {
		return s.pricingService.GetStatus()
	}
	return map[string]any{
		"model_count":  len(s.fallbackPrices),
		"last_updated": "using fallback",
		"local_hash":   "N/A",
	}
}

// ForceUpdatePricing 强制更新价格数据
func (s *BillingService) ForceUpdatePricing() error {
	if s.pricingService != nil {
		return s.pricingService.ForceUpdate()
	}
	return fmt.Errorf("pricing service not initialized")
}

// ImagePriceConfig 图片计费配置
type ImagePriceConfig struct {
	Price1K *float64 // 1K 尺寸价格（nil 表示使用默认值）
	Price2K *float64 // 2K 尺寸价格（nil 表示使用默认值）
	Price4K *float64 // 4K 尺寸价格（nil 表示使用默认值）
	Price8K *float64 // 8K 尺寸价格（nil 表示使用默认值）
}

// ModelDisplayPricing 是面向前端展示的模型价格快照。
// 所有价格都已经应用了分组倍率，直接表示实际扣费单价。
type ModelDisplayPricing struct {
	// 按次单价已计入公开分组倍率，指针保留显式零价。
	PerRequestPrice *float64
	// 独立展示档位倍率，基础单价仍沿用既有分组及服务层级口径。
	ReasoningEffortMultipliers map[string]float64
	PricingMode                string
	PriceStatus                string
	InputPricePerToken         float64
	ImageInputPricePerToken    float64
	OutputPricePerToken        float64
	CacheWritePricePerToken    float64
	// CacheWrite1hPricePerToken 是可选的 1 小时缓存写入展示单价。
	CacheWrite1hPricePerToken float64
	// CacheWrite12hPricePerToken 是 OpenAI 12 小时缓存写入展示单价；指针区分“未单独定价”与显式 0。
	CacheWrite12hPricePerToken    *float64
	CacheReadPricePerToken        float64
	ImageOutputPricePerToken      float64
	FastInputPricePerToken        float64
	FastImageInputPricePerToken   float64
	FastOutputPricePerToken       float64
	FastCacheWritePricePerToken   float64
	FastCacheWrite1hPricePerToken float64
	// FastCacheWrite12hPricePerToken 是 Fast 档 12 小时缓存写入展示单价。
	FastCacheWrite12hPricePerToken *float64
	FastCacheReadPricePerToken     float64
	FastImageOutputPricePerToken   float64
	ContextIntervals               []ModelDisplayPricingInterval
	ImagePrice1K                   float64
	ImagePrice2K                   float64
	ImagePrice4K                   float64
	ImagePrice8K                   float64
	VideoPrices                    []ModelDisplayVideoPrice
	VideoImageInputPricing         *VideoImageInputPricing
	VideoFallbackPrice             *float64
	VideoFallbackPricing           *ModelDisplayVideoPrice
	VideoTokenPrepay               *VideoTokenPrepayConfig
	// AudioPrice 是 Voice 连续计量单价，不与聊天音频 token 价格混用。
	AudioPrice *ModelDisplayAudioPrice
}

// ModelDisplayAudioPrice 的单价已经应用基础分组倍率，零值表示已确认的免费。
type ModelDisplayAudioPrice struct {
	Mode  string
	Price float64
	Unit  string
}

// ModelDisplayVideoPrice 保留视频分辨率和计费单位，兼容按秒及历史按次渠道价格。
type ModelDisplayVideoPrice struct {
	Resolution        string
	HasReferenceVideo *bool // 仅兼容历史双条件展示，新视频分辨率单价保持 nil。
	Price             float64
	Unit              string
	// 附加费和预扣跟随各档实际合同，不能从模型首个档位继承。
	VideoImageInputPricing *VideoImageInputPricing
	VideoTokenPrepay       *VideoTokenPrepayConfig
}

// ModelDisplayPricingInterval 是按上下文 token 区间展示的模型价格。
type ModelDisplayPricingInterval struct {
	// 按次单价已计入公开分组倍率，指针保留显式零价。
	PerRequestPrice           *float64
	MinTokens                 int
	MaxTokens                 *int
	InputPricePerToken        float64
	ImageInputPricePerToken   float64
	OutputPricePerToken       float64
	CacheWritePricePerToken   float64
	CacheWrite1hPricePerToken float64
	// CacheWrite12hPricePerToken / FastCacheWrite12hPricePerToken 为该区间的 12 小时缓存写入展示单价。
	CacheWrite12hPricePerToken     *float64
	CacheReadPricePerToken         float64
	ImageOutputPricePerToken       float64
	FastInputPricePerToken         float64
	FastImageInputPricePerToken    float64
	FastOutputPricePerToken        float64
	FastCacheWritePricePerToken    float64
	FastCacheWrite1hPricePerToken  float64
	FastCacheWrite12hPricePerToken *float64
	FastCacheReadPricePerToken     float64
	FastImageOutputPricePerToken   float64
}

// GetDisplayPricing 返回用于模型广场展示的价格信息。
// 它会优先识别图片模型并展示按图计费，否则展示按 token 计费。
func (s *BillingService) GetDisplayPricing(model string, rateMultiplier float64, groupConfig *ImagePriceConfig) ModelDisplayPricing {
	return s.getDisplayPricing(model, rateMultiplier, rateMultiplier, groupConfig)
}

// getDisplayPricing 按普通倍率和图片独立倍率计算模型广场展示价格。
func (s *BillingService) getDisplayPricing(model string, rateMultiplier float64, imageRateMultiplier float64, groupConfig *ImagePriceConfig) ModelDisplayPricing {
	if rateMultiplier < 0 {
		rateMultiplier = 0
	}
	if imageRateMultiplier < 0 {
		imageRateMultiplier = 0
	}

	rawPricing := s.getRawModelPricing(model)
	if hasExplicitImageGenerationPricing(rawPricing) || looksLikeImageModel(model) {
		// 只对支持 8K 的模型和显式配置的价格展示该档，不扩大其他模型能力。
		var price8K float64
		if isGeminiNanoBanana3Model(model) || groupConfig != nil && groupConfig.Price8K != nil {
			price8K = s.getImageUnitPrice(model, "8K", groupConfig) * imageRateMultiplier
		}
		return buildImageDisplayPricing(
			s.getImageUnitPrice(model, "1K", groupConfig)*imageRateMultiplier,
			s.getImageUnitPrice(model, "2K", groupConfig)*imageRateMultiplier,
			s.getImageUnitPrice(model, "4K", groupConfig)*imageRateMultiplier,
			price8K,
		)
	}

	pricing, err := s.GetModelPricing(model)
	if err != nil || pricing == nil || !hasAnyDisplayTokenPricing(pricing) {
		return unknownDisplayPricing()
	}

	return buildTokenDisplayPricing(pricing, rateMultiplier)
}

// getDisplayPricingWithResolvedMultipliers 优先使用已解析的渠道价格计算展示价格。
func (s *BillingService) getDisplayPricingWithResolvedMultipliers(model string, rateMultiplier float64, imageRateMultiplier float64, groupConfig *ImagePriceConfig, resolved *ResolvedPricing) ModelDisplayPricing {
	if rateMultiplier < 0 {
		rateMultiplier = 0
	}
	if imageRateMultiplier < 0 {
		imageRateMultiplier = 0
	}
	if resolved.IsUnpriced() {
		return unknownDisplayPricing()
	}
	if pricing, ok := displayPricingFromResolved(model, rateMultiplier, imageRateMultiplier, resolved); ok {
		return pricing
	}
	return s.getDisplayPricing(model, rateMultiplier, imageRateMultiplier, groupConfig)
}

// displayPricingFromResolved 将已解析的计费配置转换成模型广场展示价格。
func displayPricingFromResolved(model string, rateMultiplier float64, imageRateMultiplier float64, resolved *ResolvedPricing) (ModelDisplayPricing, bool) {
	if resolved == nil {
		return ModelDisplayPricing{}, false
	}

	switch resolved.Mode {
	case BillingModeToken:
		pricing := resolvedDisplayTokenPricing(resolved)
		if pricing != nil && !resolved.longContextPricingEnabled {
			pricing = withoutLongContextDisplayPricing(pricing)
		}
		if pricing != nil && (hasAnyDisplayTokenPricing(pricing) || resolved.HasEffectiveOverridePricing()) {
			return buildTokenDisplayPricing(pricing, rateMultiplier), true
		}
		intervals := resolvedDisplayPricingIntervals(resolved, rateMultiplier)
		if len(intervals) > 0 {
			display := buildTokenIntervalDisplayPricing(intervals)
			display.ReasoningEffortMultipliers = displayReasoningEffortMultipliers(resolved.BasePricing)
			return display, true
		}
		return ModelDisplayPricing{}, false
	case BillingModeImage, BillingModePerRequest:
		if resolved.Source != PricingSourceGroup && resolved.Source != PricingSourceChannel {
			return ModelDisplayPricing{}, false
		}
		// 显式按次价卡不能回落到内置 Token 价。图片和 MJ 继续按原尺寸价逻辑展示。
		if resolved.Mode == BillingModePerRequest && !looksLikeImageModel(model) && !IsMidjourneyImageGenerationModel(model) {
			return buildPerRequestDisplayPricing(resolved, rateMultiplier), true
		}
		price1K, price2K, price4K := resolvedImageTierPrices(resolved)
		price8K := resolvedRequestTierPrice(resolved.RequestTiers, "8K", 0)
		if isGeminiNanoBanana3Model(model) {
			price8K = resolvedRequestTierPrice(resolved.RequestTiers, "8K", resolved.DefaultPerRequestPrice)
		}
		if price1K <= 0 && price2K <= 0 && price4K <= 0 && price8K <= 0 && !resolved.HasEffectiveOverridePricing() {
			return ModelDisplayPricing{}, false
		}
		return buildImageDisplayPricing(
			price1K*imageRateMultiplier,
			price2K*imageRateMultiplier,
			price4K*imageRateMultiplier,
			price8K*imageRateMultiplier,
		), true
	default:
		return ModelDisplayPricing{}, false
	}
}

// withoutLongContextDisplayPricing 只移除内置长上下文展示元数据，不改变基础单价。
func withoutLongContextDisplayPricing(pricing *ModelPricing) *ModelPricing {
	if pricing == nil {
		return nil
	}
	cloned := *pricing
	cloned.LongContextInputThreshold = 0
	cloned.LongContextInputMultiplier = 0
	cloned.LongContextOutputMultiplier = 0
	return &cloned
}

func resolvedDisplayTokenPricing(resolved *ResolvedPricing) *ModelPricing {
	if resolved == nil {
		return nil
	}
	if len(resolved.Intervals) == 0 {
		return resolved.BasePricing
	}

	pricing := intervalToModelPricingWithBase(&resolved.Intervals[0], resolved.SupportsCacheBreakdown, resolved.channelPricing, resolved.BasePricing)
	pricing.SupportsServiceTier = resolved.SupportsServiceTier
	for i := 1; i < len(resolved.Intervals); i++ {
		next := intervalToModelPricingWithBase(&resolved.Intervals[i], resolved.SupportsCacheBreakdown, resolved.channelPricing, resolved.BasePricing)
		next.SupportsServiceTier = resolved.SupportsServiceTier
		if !sameDisplayTokenPricing(pricing, next) {
			return nil
		}
	}
	return pricing
}

// resolvedDisplayPricingIntervals 保留无法压平成单价的上下文区间价格。
func resolvedDisplayPricingIntervals(resolved *ResolvedPricing, rateMultiplier float64) []ModelDisplayPricingInterval {
	if resolved == nil || len(resolved.Intervals) == 0 {
		return nil
	}

	intervals := make([]ModelDisplayPricingInterval, 0, len(resolved.Intervals))
	for i := range resolved.Intervals {
		interval := resolved.Intervals[i]
		pricing := intervalToModelPricingWithBase(&interval, resolved.SupportsCacheBreakdown, resolved.channelPricing, resolved.BasePricing)
		pricing.SupportsServiceTier = resolved.SupportsServiceTier
		if !hasAnyDisplayTokenPricing(pricing) && !pricingIntervalHasEffectiveTokenPricing(interval) {
			continue
		}
		intervals = append(intervals, modelPricingDisplayInterval(interval.MinTokens, interval.MaxTokens, pricing, rateMultiplier))
	}
	return intervals
}

func pricingIntervalHasEffectiveTokenPricing(interval PricingInterval) bool {
	return interval.InputPrice != nil ||
		interval.OutputPrice != nil ||
		interval.CacheWritePrice != nil ||
		interval.CacheWrite1hPrice != nil ||
		interval.CacheWrite12hPrice != nil ||
		interval.CacheReadPrice != nil
}

func sameDisplayTokenPricing(a *ModelPricing, b *ModelPricing) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.InputPricePerToken == b.InputPricePerToken &&
		a.ImageInputPricePerToken == b.ImageInputPricePerToken &&
		a.OutputPricePerToken == b.OutputPricePerToken &&
		a.CacheCreationPricePerToken == b.CacheCreationPricePerToken &&
		a.CacheCreation5mPrice == b.CacheCreation5mPrice &&
		a.CacheCreation1hPrice == b.CacheCreation1hPrice &&
		sameOptionalPrice(a.CacheCreation12hPricePerToken, b.CacheCreation12hPricePerToken) &&
		a.CacheReadPricePerToken == b.CacheReadPricePerToken &&
		a.ImageOutputPricePerToken == b.ImageOutputPricePerToken
}

// sameOptionalPrice 比较可选单价：都未配置视为相同，配置时比较数值；用于判断区间能否压平成单价展示。
func sameOptionalPrice(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func resolvedImageTierPrices(resolved *ResolvedPricing) (float64, float64, float64) {
	if resolved == nil {
		return 0, 0, 0
	}

	defaultPrice := resolved.DefaultPerRequestPrice
	price1K := resolvedRequestTierPrice(resolved.RequestTiers, "1K", defaultPrice)
	price2K := resolvedRequestTierPrice(resolved.RequestTiers, "2K", defaultPrice)
	price4K := resolvedRequestTierPrice(resolved.RequestTiers, "4K", defaultPrice)
	return price1K, price2K, price4K
}

func resolvedRequestTierPrice(tiers []PricingInterval, label string, defaultPrice float64) float64 {
	for _, tier := range tiers {
		if strings.EqualFold(tier.TierLabel, label) && tier.PerRequestPrice != nil {
			return *tier.PerRequestPrice
		}
	}
	return defaultPrice
}

func buildTokenDisplayPricing(pricing *ModelPricing, rateMultiplier float64) ModelDisplayPricing {
	if intervals := longContextDisplayPricingIntervals(pricing, rateMultiplier); len(intervals) > 0 {
		display := buildTokenIntervalDisplayPricing(intervals)
		display.ReasoningEffortMultipliers = displayReasoningEffortMultipliers(pricing)
		return display
	}

	cacheWritePrice, cacheWrite1hPrice := cacheCreationDisplayPrices(pricing)
	displayPricing := ModelDisplayPricing{
		ReasoningEffortMultipliers: displayReasoningEffortMultipliers(pricing),
		PricingMode:                "token",
		PriceStatus:                "priced",
		InputPricePerToken:         pricing.InputPricePerToken * rateMultiplier,
		ImageInputPricePerToken:    pricing.ImageInputPricePerToken * rateMultiplier,
		OutputPricePerToken:        pricing.OutputPricePerToken * rateMultiplier,
		CacheWritePricePerToken:    cacheWritePrice * rateMultiplier,
		CacheWrite1hPricePerToken:  cacheWrite1hPrice * rateMultiplier,
		CacheWrite12hPricePerToken: cacheWrite12hDisplayPrice(pricing, rateMultiplier),
		CacheReadPricePerToken:     pricing.CacheReadPricePerToken * rateMultiplier,
		ImageOutputPricePerToken:   pricing.ImageOutputPricePerToken * rateMultiplier,
	}
	if fastPricing, ok := fastModeDisplayPricing(pricing); ok {
		displayPricing.FastInputPricePerToken = fastPricing.InputPricePerToken * rateMultiplier
		displayPricing.FastImageInputPricePerToken = fastPricing.ImageInputPricePerToken * rateMultiplier
		displayPricing.FastOutputPricePerToken = fastPricing.OutputPricePerToken * rateMultiplier
		fastCacheWritePrice, fastCacheWrite1hPrice := cacheCreationDisplayPrices(fastPricing)
		displayPricing.FastCacheWritePricePerToken = fastCacheWritePrice * rateMultiplier
		displayPricing.FastCacheWrite1hPricePerToken = fastCacheWrite1hPrice * rateMultiplier
		displayPricing.FastCacheWrite12hPricePerToken = cacheWrite12hDisplayPrice(fastPricing, rateMultiplier)
		displayPricing.FastCacheReadPricePerToken = fastPricing.CacheReadPricePerToken * rateMultiplier
		displayPricing.FastImageOutputPricePerToken = fastPricing.ImageOutputPricePerToken * rateMultiplier
	}
	return displayPricing
}

// cacheCreationDisplayPrices 返回展示用的 5m/1h 缓存写入单价。
// 未启用 TTL 明细时只返回兼容旧配置的聚合单价。
func cacheCreationDisplayPrices(pricing *ModelPricing) (float64, float64) {
	if pricing == nil {
		return 0, 0
	}
	short := pricing.CacheCreationPricePerToken
	if pricing.SupportsCacheBreakdown && pricing.CacheCreation5mPrice > 0 {
		short = pricing.CacheCreation5mPrice
	}
	if !pricing.SupportsCacheBreakdown {
		return short, 0
	}
	return short, pricing.CacheCreation1hPrice
}

// cacheWrite12hDisplayPrice 返回展示用的 12 小时缓存写入单价（已乘分组倍率）。
// nil 表示该价卡没有独立 12h 价（结算沿用通用缓存写入价），前端不展示该行；显式 0 保留为 0。
func cacheWrite12hDisplayPrice(pricing *ModelPricing, rateMultiplier float64) *float64 {
	if pricing == nil || pricing.CacheCreation12hPricePerToken == nil {
		return nil
	}
	price := *pricing.CacheCreation12hPricePerToken * rateMultiplier
	return &price
}

// longContextDisplayPricingIntervals 将内置长上下文倍率转换成模型广场可展示的两段价格。
func longContextDisplayPricingIntervals(pricing *ModelPricing, rateMultiplier float64) []ModelDisplayPricingInterval {
	if !hasLongContextDisplayPricing(pricing) {
		return nil
	}

	maxTokens := pricing.LongContextInputThreshold
	baseInterval := modelPricingDisplayInterval(0, &maxTokens, pricing, rateMultiplier)

	longContextPricing := applyLongContextDisplayMultipliers(pricing)
	longContextInterval := modelPricingDisplayInterval(pricing.LongContextInputThreshold, nil, longContextPricing, rateMultiplier)

	return []ModelDisplayPricingInterval{baseInterval, longContextInterval}
}

// applyLongContextDisplayMultipliers 按结算规则生成长上下文展示价格，不修改原始模型定价。
// 缓存创建与读取都属于输入侧，普通价、priority 价及缓存时长明细必须使用同一输入倍率。
func applyLongContextDisplayMultipliers(pricing *ModelPricing) *ModelPricing {
	if pricing == nil {
		return nil
	}
	adjusted := *pricing
	// 与结算路径保持一致：覆盖文件只声明一侧倍率时，另一侧按 1x 展示，不能显示为免费。
	inputMultiplier := longContextMultiplierOrOne(pricing.LongContextInputMultiplier)
	outputMultiplier := longContextMultiplierOrOne(pricing.LongContextOutputMultiplier)
	adjusted.InputPricePerToken *= inputMultiplier
	adjusted.InputPricePerTokenPriority *= inputMultiplier
	adjusted.OutputPricePerToken *= outputMultiplier
	adjusted.OutputPricePerTokenPriority *= outputMultiplier
	adjusted.CacheCreationPricePerToken *= inputMultiplier
	adjusted.CacheCreationPricePerTokenPriority *= inputMultiplier
	adjusted.CacheCreation5mPrice *= inputMultiplier
	adjusted.CacheCreation1hPrice *= inputMultiplier
	if pricing.CacheCreation12hPricePerToken != nil {
		price := *pricing.CacheCreation12hPricePerToken * inputMultiplier
		adjusted.CacheCreation12hPricePerToken = &price
	}
	adjusted.CacheReadPricePerToken *= inputMultiplier
	adjusted.CacheReadPricePerTokenPriority *= inputMultiplier
	return &adjusted
}

func hasLongContextDisplayPricing(pricing *ModelPricing) bool {
	return hasAnyDisplayTokenPricing(pricing) &&
		pricing.LongContextInputThreshold > 0 &&
		(pricing.LongContextInputMultiplier > 1 || pricing.LongContextOutputMultiplier > 1)
}

func modelPricingDisplayInterval(minTokens int, maxTokens *int, pricing *ModelPricing, rateMultiplier float64) ModelDisplayPricingInterval {
	cacheWritePrice, cacheWrite1hPrice := cacheCreationDisplayPrices(pricing)
	interval := ModelDisplayPricingInterval{
		MinTokens:                  minTokens,
		MaxTokens:                  maxTokens,
		InputPricePerToken:         pricing.InputPricePerToken * rateMultiplier,
		ImageInputPricePerToken:    pricing.ImageInputPricePerToken * rateMultiplier,
		OutputPricePerToken:        pricing.OutputPricePerToken * rateMultiplier,
		CacheWritePricePerToken:    cacheWritePrice * rateMultiplier,
		CacheWrite1hPricePerToken:  cacheWrite1hPrice * rateMultiplier,
		CacheWrite12hPricePerToken: cacheWrite12hDisplayPrice(pricing, rateMultiplier),
		CacheReadPricePerToken:     pricing.CacheReadPricePerToken * rateMultiplier,
		ImageOutputPricePerToken:   pricing.ImageOutputPricePerToken * rateMultiplier,
	}
	if fastPricing, ok := fastModeDisplayPricing(pricing); ok {
		interval.FastInputPricePerToken = fastPricing.InputPricePerToken * rateMultiplier
		interval.FastImageInputPricePerToken = fastPricing.ImageInputPricePerToken * rateMultiplier
		interval.FastOutputPricePerToken = fastPricing.OutputPricePerToken * rateMultiplier
		fastCacheWritePrice, fastCacheWrite1hPrice := cacheCreationDisplayPrices(fastPricing)
		interval.FastCacheWritePricePerToken = fastCacheWritePrice * rateMultiplier
		interval.FastCacheWrite1hPricePerToken = fastCacheWrite1hPrice * rateMultiplier
		interval.FastCacheWrite12hPricePerToken = cacheWrite12hDisplayPrice(fastPricing, rateMultiplier)
		interval.FastCacheReadPricePerToken = fastPricing.CacheReadPricePerToken * rateMultiplier
		interval.FastImageOutputPricePerToken = fastPricing.ImageOutputPricePerToken * rateMultiplier
	}
	return interval
}

func fastModeDisplayPricing(pricing *ModelPricing) (*ModelPricing, bool) {
	if !hasFastModeDisplayPricing(pricing) {
		return nil, false
	}
	if multiplier, configured := normalizedFastModeMultiplier(pricing); configured {
		fastPricing := multiplyModelPricing(pricing, multiplier)
		fastPricing.FastModeMultiplier = nil
		return fastPricing, true
	}

	fastPricing := *pricing
	if usePriorityServiceTierPricing(OpenAIFastTierPriority, pricing) {
		if pricing.InputPricePerTokenPriority > 0 || pricing.InputPricePerTokenPriorityExplicit {
			fastPricing.InputPricePerToken = pricing.InputPricePerTokenPriority
		}
		if pricing.OutputPricePerTokenPriority > 0 || pricing.OutputPricePerTokenPriorityExplicit {
			fastPricing.OutputPricePerToken = pricing.OutputPricePerTokenPriority
		}
		if pricing.CacheCreationPricePerTokenPriority > 0 || pricing.CacheCreationPricePerTokenPriorityExplicit {
			fastPricing.CacheCreationPricePerToken = pricing.CacheCreationPricePerTokenPriority
			cacheMultiplier := cacheCreationSelectedPriceMultiplier(pricing, fastPricing.CacheCreationPricePerToken)
			fastPricing.CacheCreation5mPrice *= cacheMultiplier
			fastPricing.CacheCreation1hPrice *= cacheMultiplier
		}
		if pricing.CacheReadPricePerTokenPriority > 0 || pricing.CacheReadPricePerTokenPriorityExplicit {
			fastPricing.CacheReadPricePerToken = pricing.CacheReadPricePerTokenPriority
		}
		// 12h 写入价与结算一致：按普通缓存写入价→priority 价的比例换算，普通写入价为 0 时退回输入价比例。
		if pricing.CacheCreation12hPricePerToken != nil {
			ratio := serviceTierCostMultiplier(OpenAIFastTierPriority)
			if pricing.CacheCreationPricePerToken > 0 {
				ratio = fastPricing.CacheCreationPricePerToken / pricing.CacheCreationPricePerToken
			} else if pricing.InputPricePerToken > 0 {
				ratio = fastPricing.InputPricePerToken / pricing.InputPricePerToken
			}
			price := *pricing.CacheCreation12hPricePerToken * ratio
			fastPricing.CacheCreation12hPricePerToken = &price
		}
		return &fastPricing, true
	}

	multiplier := serviceTierCostMultiplier(OpenAIFastTierPriority)
	fastPricing.InputPricePerToken *= multiplier
	fastPricing.ImageInputPricePerToken *= multiplier
	fastPricing.ImageCacheReadPricePerToken *= multiplier
	fastPricing.OutputPricePerToken *= multiplier
	fastPricing.CacheCreationPricePerToken *= multiplier
	fastPricing.CacheCreation5mPrice *= multiplier
	fastPricing.CacheCreation1hPrice *= multiplier
	if pricing.CacheCreation12hPricePerToken != nil {
		price := *pricing.CacheCreation12hPricePerToken * multiplier
		fastPricing.CacheCreation12hPricePerToken = &price
	}
	fastPricing.CacheReadPricePerToken *= multiplier
	fastPricing.ImageOutputPricePerToken *= multiplier
	return &fastPricing, true
}

func hasFastModeDisplayPricing(pricing *ModelPricing) bool {
	return hasAnyDisplayTokenPricing(pricing) &&
		(pricing.FastModeMultiplier != nil ||
			pricing.FastMultiplier != nil ||
			pricing.SupportsServiceTier ||
			usePriorityServiceTierPricing(OpenAIFastTierPriority, pricing))
}

// buildTokenIntervalDisplayPricing 标记此模型需要按上下文区间展示价格。
func buildTokenIntervalDisplayPricing(intervals []ModelDisplayPricingInterval) ModelDisplayPricing {
	return ModelDisplayPricing{
		PricingMode:      "token",
		PriceStatus:      "priced",
		ContextIntervals: intervals,
	}
}

// 解析器已应用价卡倍率，这里只叠加普通分组倍率。与结算共用同一组区间及未命中时的默认价。
// @project-doc docs/interfaces/model_catalog_and_marketplace.md#marketplace_request_pricing
func buildPerRequestDisplayPricing(resolved *ResolvedPricing, rateMultiplier float64) ModelDisplayPricing {
	base := resolved.DefaultPerRequestPrice * rateMultiplier
	display := ModelDisplayPricing{
		PricingMode:     string(BillingModePerRequest),
		PriceStatus:     "priced",
		PerRequestPrice: &base,
	}
	for _, tier := range resolved.RequestTiers {
		if tier.PerRequestPrice == nil {
			continue
		}
		price := *tier.PerRequestPrice * rateMultiplier
		display.ContextIntervals = append(display.ContextIntervals, ModelDisplayPricingInterval{
			MinTokens:       tier.MinTokens,
			MaxTokens:       tier.MaxTokens,
			PerRequestPrice: &price,
		})
	}
	return display
}

func buildImageDisplayPricing(price1K, price2K, price4K, price8K float64) ModelDisplayPricing {
	return ModelDisplayPricing{
		PricingMode:  "image",
		PriceStatus:  "priced",
		ImagePrice1K: price1K,
		ImagePrice2K: price2K,
		ImagePrice4K: price4K,
		ImagePrice8K: price8K,
	}
}

func unknownDisplayPricing() ModelDisplayPricing {
	return ModelDisplayPricing{
		PricingMode: "unknown",
		PriceStatus: "unpriced",
	}
}

// VideoPriceConfig 视频生成计费配置。所有价格均为**每秒**单价（USD/s），与 xAI 官方计费口径一致。
type VideoPriceConfig struct {
	Price480P  *float64 // 480p 每秒价格（nil 表示使用默认值）
	Price720P  *float64 // 720p 每秒价格（nil 表示使用默认值）
	Price1080P *float64 // 1080p 每秒价格（nil 表示使用默认值）
	// ModelPrices 可按模型族和分辨率覆盖每秒美元价格，仅对命中的模型优先于 Price* 平铺列。
	ModelPrices map[string]map[string]float64
}

const (
	defaultImageGenerationPrice = 0.134

	defaultGrokImagineImagePrice1K        = 0.02
	defaultGrokImagineImagePrice2K        = 0.02
	defaultGrokImagineImageQualityPrice1K = 0.05
	defaultGrokImagineImageQualityPrice2K = 0.07
	defaultGrokImagineImage20Price1K      = 0.06 // default quality is Medium
	defaultGrokImagineImage20Price2K      = 0.08

	// 视频默认价为 xAI 官方**每秒**输出价格（USD/s），总价 = 每秒价 × 时长（秒）。
	defaultGrokImagineVideoPrice480P    = 0.05
	defaultGrokImagineVideoPrice720P    = 0.07
	defaultGrokImagineVideo15Price480P  = 0.08
	defaultGrokImagineVideo15Price720P  = 0.14
	defaultGrokImagineVideo15Price1080P = 0.25

	// Codex alpha/search 网页搜索单次默认价：OpenAI 官方 web search 定价 $10/1000 次。
	defaultWebSearchPricePerCall = 0.01

	// xAI 服务端网页/X 搜索与代码执行按每千次 $5 计费。
	defaultSearchPricePer1k = 5.0

	// 通用实时语音默认采用 think-fast-1.0 价格；think-fast-2.0 可通过
	// 分组或渠道逐模型价格独立配置。
	defaultAudioRealtimePricePerMin     = 0.05
	defaultAudioTTSPricePerMillionChars = 15.0
	defaultAudioSTTPricePerHour         = 0.10
)

// CalculateWebSearchCost 计算 Codex alpha/search 网页搜索按次费用。
// callCount: 搜索调用次数（每次请求为 1）
// groupPrice: 分组配置的单次价格（nil 表示使用默认价 0.01；0 表示免费）
// rateMultiplier: 分组费率倍数
func (s *BillingService) CalculateWebSearchCost(callCount int, groupPrice *float64, rateMultiplier float64) *CostBreakdown {
	if callCount <= 0 {
		return &CostBreakdown{}
	}
	unitPrice := defaultWebSearchPricePerCall
	if groupPrice != nil && *groupPrice >= 0 {
		unitPrice = *groupPrice
	}
	totalCost := unitPrice * float64(callCount)

	// 应用倍率（保存时强制 > 0；负数按 0 处理避免按 1x 误扣）
	if rateMultiplier < 0 {
		rateMultiplier = 0
	}
	return &CostBreakdown{
		TotalCost:   totalCost,
		ActualCost:  totalCost * rateMultiplier,
		BillingMode: string(BillingModePerRequest),
	}
}

// CalculateSearchCost 按每千次调用结算搜索工具；nil 使用默认价，显式 0 表示免费。
func (s *BillingService) CalculateSearchCost(numCalls int, groupPricePer1k *float64, rateMultiplier float64) *CostBreakdown {
	if numCalls <= 0 {
		return &CostBreakdown{}
	}
	pricePer1k := defaultSearchPricePer1k
	if groupPricePer1k != nil {
		if *groupPricePer1k < 0 {
			return &CostBreakdown{}
		}
		pricePer1k = *groupPricePer1k
	}
	if pricePer1k == 0 {
		return &CostBreakdown{}
	}
	if rateMultiplier < 0 {
		rateMultiplier = 0
	}
	unit := pricePer1k / 1000.0
	total := unit * float64(numCalls)
	return &CostBreakdown{
		TotalCost:   total,
		ActualCost:  total * rateMultiplier,
		BillingMode: string(BillingModePerRequest),
	}
}

type audioPriceConfig struct {
	RealtimePerMin *float64
	TTSPerMChars   *float64
	STTPerHour     *float64
}

// CalculateAudioCost 分别按分钟、百万字符和小时结算 Realtime、TTS 与 STT；
// 分组价格缺失时使用默认值，显式 0 表示对应模式免费。
func (s *BillingService) CalculateAudioCost(mode string, durationOrUnits float64, groupConfig *audioPriceConfig, rateMultiplier float64) *CostBreakdown {
	if durationOrUnits <= 0 {
		return &CostBreakdown{}
	}
	var unitPrice float64
	switch strings.ToLower(mode) {
	case "realtime":
		unitPrice = defaultAudioRealtimePricePerMin
		if groupConfig != nil && groupConfig.RealtimePerMin != nil {
			unitPrice = *groupConfig.RealtimePerMin
		}
	case "tts":
		unitPrice = defaultAudioTTSPricePerMillionChars
		if groupConfig != nil && groupConfig.TTSPerMChars != nil {
			unitPrice = *groupConfig.TTSPerMChars
		}
	case "stt":
		unitPrice = defaultAudioSTTPricePerHour
		if groupConfig != nil && groupConfig.STTPerHour != nil {
			unitPrice = *groupConfig.STTPerHour
		}
	default:
		return &CostBreakdown{}
	}
	if unitPrice <= 0 {
		return &CostBreakdown{}
	}
	if rateMultiplier < 0 {
		rateMultiplier = 0
	}
	total := unitPrice * durationOrUnits
	return &CostBreakdown{
		TotalCost:   total,
		ActualCost:  total * rateMultiplier,
		BillingMode: string(BillingModePerRequest),
	}
}

// CalculateImageCost 计算图片生成费用
// model: 请求的模型名称（用于获取 LiteLLM 默认价格）
// imageSize: 图片尺寸 "1K", "2K", "4K", "8K"
// imageCount: 生成的图片数量
// groupConfig: 分组配置的价格（可能为 nil，表示使用默认值）
// rateMultiplier: 费率倍数
func (s *BillingService) CalculateImageCost(model string, imageSize string, imageCount int, groupConfig *ImagePriceConfig, rateMultiplier float64) *CostBreakdown {
	if imageCount <= 0 {
		return &CostBreakdown{}
	}
	imageSize = NormalizeImageBillingTierOrDefault(imageSize)

	// 获取单价
	unitPrice := s.getImageUnitPrice(model, imageSize, groupConfig)

	// 计算总费用
	totalCost := unitPrice * float64(imageCount)

	// 应用倍率（保存时强制 > 0；负数按 0 处理避免按 1x 误扣）
	if rateMultiplier < 0 {
		rateMultiplier = 0
	}
	actualCost := totalCost * rateMultiplier

	return &CostBreakdown{
		TotalCost:   totalCost,
		ActualCost:  actualCost,
		BillingMode: string(BillingModeImage),
	}
}

// CalculateVideoCost 计算视频生成费用（按秒计费，与 xAI 口径一致）。
// model: 请求的模型名称（用于获取默认价格）
// resolution: 视频分辨率 "480p", "720p", "1080p"
// videoCount: 生成的视频数量
// durationSeconds: 单个视频时长（秒），<=0 时按上游默认时长计
// groupConfig: 分组配置的每秒价格（可能为 nil，表示使用默认值）
// rateMultiplier: 费率倍数
func (s *BillingService) CalculateVideoCost(model string, resolution string, videoCount int, durationSeconds int, groupConfig *VideoPriceConfig, rateMultiplier float64) *CostBreakdown {
	if videoCount <= 0 {
		return &CostBreakdown{}
	}
	resolution = NormalizeVideoBillingResolutionOrDefault(resolution)
	durationSeconds = NormalizeVideoBillingDurationSecondsOrDefault(durationSeconds)

	perSecondPrice := s.getVideoUnitPrice(model, resolution, groupConfig)
	totalCost := perSecondPrice * float64(durationSeconds) * float64(videoCount)

	if rateMultiplier < 0 {
		rateMultiplier = 0
	}
	actualCost := totalCost * rateMultiplier

	return &CostBreakdown{
		TotalCost:   totalCost,
		ActualCost:  actualCost,
		BillingMode: string(BillingModeVideo),
	}
}

// getImageUnitPrice 获取图片单价
func (s *BillingService) getImageUnitPrice(model string, imageSize string, groupConfig *ImagePriceConfig) float64 {
	// 优先使用分组配置的价格
	if groupConfig != nil {
		switch imageSize {
		case "1K":
			if groupConfig.Price1K != nil {
				return *groupConfig.Price1K
			}
		case "2K":
			if groupConfig.Price2K != nil {
				return *groupConfig.Price2K
			}
		case "4K":
			if groupConfig.Price4K != nil {
				return *groupConfig.Price4K
			}
		case "8K":
			if groupConfig.Price8K != nil {
				return *groupConfig.Price8K
			}
		}
	}

	// 回退到 LiteLLM 默认价格
	return s.getDefaultImagePrice(model, imageSize)
}

func (s *BillingService) getVideoUnitPrice(model string, resolution string, groupConfig *VideoPriceConfig) float64 {
	// 价格优先级依次为按模型映射、分组 video_price_* 平铺列、模型感知的代码默认值。
	if groupConfig != nil {
		if price := LookupVideoModelPrice(groupConfig.ModelPrices, model, resolution); price != nil {
			return *price
		}
		switch NormalizeVideoBillingResolutionOrDefault(resolution) {
		case VideoBillingResolution480P:
			if groupConfig.Price480P != nil {
				return *groupConfig.Price480P
			}
		case VideoBillingResolution720P:
			if groupConfig.Price720P != nil {
				return *groupConfig.Price720P
			}
		case VideoBillingResolution1080P:
			if groupConfig.Price1080P != nil {
				return *groupConfig.Price1080P
			}
		}
	}

	return s.getDefaultVideoPrice(model, resolution)
}

// getDefaultImagePrice 获取 LiteLLM 默认图片价格
func (s *BillingService) getDefaultImagePrice(model string, imageSize string) float64 {
	if price, ok := getDefaultGrokImagineImagePrice(model, imageSize); ok {
		return price
	}
	if price, ok := getDefaultGeminiNanoBanana3ImagePrice(model, imageSize); ok {
		return price
	}

	basePrice := 0.0

	// 从 PricingService 获取 output_cost_per_image
	if s.pricingService != nil {
		pricing := s.pricingService.GetModelPricing(model)
		if pricing != nil && pricing.OutputCostPerImage > 0 {
			basePrice = pricing.OutputCostPerImage
		}
	}

	// 如果没有找到价格，使用硬编码默认值（$0.134，来自 gemini-3-pro-image-preview）
	if basePrice <= 0 {
		basePrice = defaultImageGenerationPrice
	}

	// 2K 尺寸 1.5 倍，4K 尺寸翻倍，8K 尺寸 4 倍
	if imageSize == "2K" {
		return basePrice * 1.5
	}
	if imageSize == "4K" {
		return basePrice * 2
	}
	if imageSize == "8K" {
		return basePrice * 4
	}

	return basePrice
}

func isGeminiNanoBanana3Model(model string) bool {
	normalized := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "models/")
	return normalized == "gemini-nano-banana-3" || strings.HasPrefix(normalized, "gemini-nano-banana-3-")
}

func getDefaultGeminiNanoBanana3ImagePrice(model string, imageSize string) (float64, bool) {
	if !isGeminiNanoBanana3Model(model) {
		return 0, false
	}
	switch NormalizeImageBillingTierOrDefault(imageSize) {
	case ImageBillingSize1K:
		return 0.0336, true
	case ImageBillingSize2K:
		return 0.0504, true
	case ImageBillingSize4K:
		return 0.1130, true
	case ImageBillingSize8K:
		return 0.3402, true
	default:
		return 0.0504, true
	}
}

func (s *BillingService) getRawModelPricing(model string) *LiteLLMModelPricing {
	if s == nil || s.pricingService == nil {
		return nil
	}
	return s.pricingService.GetModelPricing(model)
}

// hasExplicitImageGenerationPricing 仅把明确标记为图片生成的按图价格视为图片计费。
// 部分聊天模型也携带 output_cost_per_image 元数据，不能据此覆盖其 token 定价。
func hasExplicitImageGenerationPricing(pricing *LiteLLMModelPricing) bool {
	return pricing != nil &&
		pricing.OutputCostPerImage > 0 &&
		strings.EqualFold(strings.TrimSpace(pricing.Mode), "image_generation")
}

func hasAnyDisplayTokenPricing(pricing *ModelPricing) bool {
	if pricing == nil {
		return false
	}
	return pricing.InputPricePerToken > 0 ||
		pricing.ImageInputPricePerToken > 0 ||
		pricing.OutputPricePerToken > 0 ||
		pricing.CacheCreationPricePerToken > 0 ||
		pricing.CacheCreation1hPrice > 0 ||
		pricing.CacheReadPricePerToken > 0 ||
		pricing.ImageOutputPricePerToken > 0
}

func looksLikeImageModel(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return false
	}

	return isGeminiNanoBanana3Model(model) || strings.Contains(model, "-image") ||
		strings.Contains(model, "image-") ||
		strings.Contains(model, "/image") ||
		strings.HasPrefix(model, "imagen-") ||
		strings.Contains(model, "gpt-image") ||
		strings.Contains(model, "dall-e")
}

func (s *BillingService) getDefaultVideoPrice(model string, resolution string) float64 {
	if price, ok := getDefaultGrokImagineVideoPrice(model, resolution); ok {
		return price
	}

	// 内置 LiteLLM 数据没有视频输出价格，暂用历史模型默认价作为每秒单价兜底；
	// 分组视频价格仍可独立覆盖图片价格。
	return s.getDefaultImagePrice(model, ImageBillingSize2K)
}

func getDefaultGrokImagineImagePrice(model string, imageSize string) (float64, bool) {
	model = strings.ToLower(strings.TrimSpace(model))
	switch model {
	case "grok-imagine-image-2.0":
		return getGrokImagineImageTierPrice(
			imageSize,
			defaultGrokImagineImage20Price1K,
			defaultGrokImagineImage20Price2K,
		), true
	case "grok-imagine-image-quality":
		return getGrokImagineImageTierPrice(
			imageSize,
			defaultGrokImagineImageQualityPrice1K,
			defaultGrokImagineImageQualityPrice2K,
		), true
	case "grok-imagine", "grok-imagine-image", "grok-imagine-edit":
		return getGrokImagineImageTierPrice(
			imageSize,
			defaultGrokImagineImagePrice1K,
			defaultGrokImagineImagePrice2K,
		), true
	default:
		return 0, false
	}
}

func getGrokImagineImageTierPrice(imageSize string, price1K float64, price2K float64) float64 {
	switch NormalizeImageBillingTierOrDefault(imageSize) {
	case ImageBillingSize1K:
		return price1K
	case ImageBillingSize2K, ImageBillingSize4K, ImageBillingSize8K:
		return price2K
	default:
		return price2K
	}
}

func getDefaultGrokImagineVideoPrice(model string, resolution string) (float64, bool) {
	model = strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.HasPrefix(model, "grok-imagine-video-1.5"):
		switch NormalizeVideoBillingResolutionOrDefault(resolution) {
		case VideoBillingResolution480P:
			return defaultGrokImagineVideo15Price480P, true
		case VideoBillingResolution720P:
			return defaultGrokImagineVideo15Price720P, true
		case VideoBillingResolution1080P:
			return defaultGrokImagineVideo15Price1080P, true
		default:
			return defaultGrokImagineVideo15Price480P, true
		}
	case strings.HasPrefix(model, "grok-imagine-video"):
		switch NormalizeVideoBillingResolutionOrDefault(resolution) {
		case VideoBillingResolution480P:
			return defaultGrokImagineVideoPrice480P, true
		case VideoBillingResolution720P, VideoBillingResolution1080P:
			return defaultGrokImagineVideoPrice720P, true
		default:
			return defaultGrokImagineVideoPrice480P, true
		}
	default:
		return 0, false
	}
}

// CacheStoragePricePerTokenHour 返回显式缓存每 token 每小时美元价格，先查精确配置再使用官方型号兜底。
func (s *BillingService) CacheStoragePricePerTokenHour(model string) float64 {
	if s != nil && s.pricingService != nil {
		if p := s.pricingService.getIdentifiedCacheStoragePricing(model); p != nil && p.CacheStorageCostPerTokenPerHour > 0 && !math.IsInf(p.CacheStorageCostPerTokenPerHour, 0) {
			return p.CacheStorageCostPerTokenPerHour
		}
	}
	return builtinGeminiCacheStoragePrice(model)
}
