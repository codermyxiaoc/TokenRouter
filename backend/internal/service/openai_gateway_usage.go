package service

// 本文件由 openai_gateway_service.go 纯移动拆分而来：用量记录、计费成本计算与
// Codex 用量快照。仅做代码搬迁，无任何行为变更。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/TokenFlux/TokenRouter/internal/pkg/logger"
	"github.com/TokenFlux/TokenRouter/internal/pkg/timezone"
	"go.uber.org/zap"
)

// OpenAIRecordUsageInput input for recording usage
type OpenAIRecordUsageInput struct {
	// 旧视频恢复先持久化报价，再执行账务；其它请求不启用此分支。
	PrepareLegacyVideoQuote bool                     `json:"-"`
	LegacyVideoTaskID       int64                    `json:"-"`
	LegacyVideoQuote        *LegacyVideoBillingQuote `json:"-"`
	// SubscriptionScopeID 只接受异步任务创建快照中的订阅 ID，禁止重新选择后来购买的套餐。
	SubscriptionScopeID *int64 `json:"-"`
	// 异步图片沿用受理时的报价和资金预占，防止完成时配置变化或再次扣款。
	ImageReservation *ImageBillingReservation `json:"-"`
	ImageQuote       *OpenAIImageBillingQuote `json:"-"`
	// SkipImageSettlementEvidence 用于“先交付后扣费”：扣费在交付前同步重试，失败即释放；
	// 不写恢复证据，避免后台恢复在任务未交付（如进程中断）时补扣。
	SkipImageSettlementEvidence bool `json:"-"`
	Result                      *OpenAIForwardResult
	APIKey                      *APIKey
	User                        *User
	Account                     *Account
	Subscription                *UserSubscription
	InboundEndpoint             string
	UpstreamEndpoint            string
	UserAgent                   string // 请求的 User-Agent
	IPAddress                   string // 请求的客户端 IP 地址
	ClientSessionID             string // 客户端显式会话标识（session_id / X-Session-Id 等请求头），仅用于用量行会话关联
	RequestPayloadHash          string
	RequestBody                 []byte // 原始请求体，用于解析客户端请求的计费推理档位
	// PricingAt 是 WS turn 开始时刻；普通 HTTP 调用留空并在记录时取当前时间。
	PricingAt     time.Time
	APIKeyService APIKeyQuotaUpdater
	QuotaPlatform string // user×platform 配额计量平台，由 handler 在请求 ctx 内算定后传入。
	CyberBlocked  bool
	// NativeCompactionV2 表示请求体运行时被识别为原生远程 compaction v2。
	NativeCompactionV2 bool
	ChannelUsageFields
}

// CyberPolicyUsageInput 是 forward 错误路径中 cyber_policy 命中的补记用量入参。
type CyberPolicyUsageInput struct {
	APIKey             *APIKey
	Account            *Account
	Subscription       *UserSubscription
	RequestID          string
	Model              string
	Stream             bool
	InputTokens        int
	OutputTokens       int
	InboundEndpoint    string
	UpstreamEndpoint   string
	UserAgent          string
	IPAddress          string
	ClientSessionID    string
	RequestPayloadHash string
	APIKeyService      APIKeyQuotaUpdater
	QuotaPlatform      string
	// NativeCompactionV2 保留错误路径中原生 compaction 标记。
	NativeCompactionV2 bool
	ChannelUsageFields
}

// RecordCyberPolicyUsageLog 为未进入正常成功用量路径的 cyber_policy 命中补记用量。
func (s *OpenAIGatewayService) RecordCyberPolicyUsageLog(ctx context.Context, in CyberPolicyUsageInput) {
	if s == nil || in.APIKey == nil || in.APIKey.User == nil || in.Account == nil || strings.TrimSpace(in.Model) == "" {
		return
	}
	result := &OpenAIForwardResult{
		RequestID: in.RequestID,
		Model:     strings.TrimSpace(in.Model),
		Usage: OpenAIUsage{
			InputTokens:  in.InputTokens,
			OutputTokens: in.OutputTokens,
		},
		Stream:   in.Stream,
		Duration: 0,
	}
	if err := s.RecordUsage(ctx, &OpenAIRecordUsageInput{
		Result:             result,
		APIKey:             in.APIKey,
		User:               in.APIKey.User,
		Account:            in.Account,
		Subscription:       in.Subscription,
		InboundEndpoint:    in.InboundEndpoint,
		UpstreamEndpoint:   in.UpstreamEndpoint,
		UserAgent:          in.UserAgent,
		IPAddress:          in.IPAddress,
		ClientSessionID:    in.ClientSessionID,
		RequestPayloadHash: in.RequestPayloadHash,
		APIKeyService:      in.APIKeyService,
		QuotaPlatform:      in.QuotaPlatform,
		ChannelUsageFields: in.ChannelUsageFields,
		CyberBlocked:       true,
		NativeCompactionV2: in.NativeCompactionV2,
	}); err != nil {
		logger.LegacyPrintf("service.openai_gateway", "cyber usage record failed: request_id=%s err=%v", in.RequestID, err)
	}
}

// resolveUserGroupRateMultiplier 解析 OpenAI 用量计费共用的用户/分组缓存倍率。
func (s *OpenAIGatewayService) resolveUserGroupRateMultiplier(ctx context.Context, userID, groupID int64, groupDefaultMultiplier float64) float64 {
	if s == nil {
		return groupDefaultMultiplier
	}
	resolver := s.userGroupRateResolver
	if resolver == nil {
		resolver = newUserGroupRateResolver(nil, nil, resolveUserGroupRateCacheTTL(s.cfg), nil, "service.openai_gateway")
	}
	return resolver.Resolve(ctx, userID, groupID, groupDefaultMultiplier)
}

// openAIUsageBillingModel 按渠道计费来源选择模型，并保留图片结果已经解析出的专用定价模型。
func openAIUsageBillingModel(result *OpenAIForwardResult, fields ChannelUsageFields) string {
	if result == nil {
		return ""
	}
	billingModel := forwardResultBillingModel(result.Model, result.UpstreamModel)
	explicitBillingModel := strings.TrimSpace(result.BillingModel)
	if explicitBillingModel != "" {
		billingModel = explicitBillingModel
	}

	switch fields.BillingModelSource {
	case BillingModelSourceUpstream:
		// 图片轮次的上游文本模型不是图片计价 SKU，必须保留显式解析出的图片模型。
		if upstreamModel := strings.TrimSpace(result.UpstreamModel); upstreamModel != "" && (result.ImageCount <= 0 || explicitBillingModel == "") {
			billingModel = upstreamModel
		}
	case BillingModelSourceChannelMapped:
		mappedModel := strings.TrimSpace(fields.ChannelMappedModel)
		if mappedModel != "" && mappedModel != strings.TrimSpace(fields.OriginalModel) {
			billingModel = mappedModel
		}
	case BillingModelSourceRequested:
		if requestedModel := strings.TrimSpace(fields.OriginalModel); requestedModel != "" {
			billingModel = requestedModel
		}
	}
	return billingModel
}

// groupBillsOpenAIFastAtStandard 判断分组免费 Fast 是否适用于当前 OpenAI 账号和计费档位。
// 分组策略只改变用户侧价格，不改变实际发往上游的 service_tier。
func groupBillsOpenAIFastAtStandard(apiKey *APIKey, account *Account, serviceTier string) bool {
	if apiKey == nil || apiKey.Group == nil || !apiKey.Group.FreeOpenAIFast {
		return false
	}
	if account == nil || !account.IsOpenAI() || !groupSupportsOpenAIFast(apiKey.Group.Platform) {
		return false
	}
	switch normalizeBillingServiceTier(serviceTier) {
	case "priority", "fast":
		return true
	default:
		return false
	}
}

// billingUsageTokens 把 OpenAI 用量拆成互斥计费桶：输入扣除缓存读取与缓存写入，
// 缓存写入以聚合量为权威，缺失时由 Anthropic 原生上游的 5m/1h 明细求和。
func (usage OpenAIUsage) billingUsageTokens() UsageTokens {
	creationTokens := usage.CacheCreationInputTokens
	if creationTokens <= 0 {
		creationTokens = max(usage.CacheCreation5mTokens, 0) + max(usage.CacheCreation1hTokens, 0)
	}
	tokens := UsageTokens{
		InputTokens:            max(usage.InputTokens-usage.CacheReadInputTokens-creationTokens, 0),
		ImageInputTokens:       max(usage.ImageInputTokens-usage.ImageCacheReadTokens, 0),
		ImageCacheReadTokens:   usage.ImageCacheReadTokens,
		OutputTokens:           usage.OutputTokens,
		CacheCreationTokens:    creationTokens,
		CacheCreation5mTokens:  usage.CacheCreation5mTokens,
		CacheCreation1hTokens:  usage.CacheCreation1hTokens,
		CacheCreation30mTokens: usage.CacheCreation30mInputTokens,
		CacheCreation12hTokens: usage.CacheCreation12hInputTokens,
		CacheReadTokens:        usage.CacheReadInputTokens,
		ImageOutputTokens:      usage.ImageOutputTokens,
	}
	return tokens
}

// RecordUsage records usage and deducts balance
func (s *OpenAIGatewayService) RecordUsage(ctx context.Context, input *OpenAIRecordUsageInput) error {
	if input == nil {
		return errors.New("openai usage input is nil")
	}
	if input.LegacyVideoQuote != nil && !input.PrepareLegacyVideoQuote {
		return s.settleLegacyVideoQuote(ctx, input)
	}
	result := input.Result
	if result == nil {
		return errors.New("openai usage result is nil")
	}
	if s.rateLimitService != nil && input.Account != nil &&
		(input.Account.Platform == PlatformOpenAI || input.Account.IsMultiProtocolAPIKey()) {
		s.rateLimitService.ResetOpenAI403Counter(ctx, input.Account.ID)
	}

	apiKey := input.APIKey
	user := input.User
	account := input.Account
	subscription := input.Subscription
	if apiKey == nil || user == nil || account == nil {
		return errors.New("openai usage input requires api key, user, and account")
	}
	// 报价与预占必须成对出现，不能让预占请求意外退回普通后扣。
	if (input.ImageQuote == nil) != (input.ImageReservation == nil) {
		return ErrImageBillingReservationInvalid
	}
	billingAccount, err := resolveCredentialAccount(ctx, s.accountRepo, account)
	if err != nil {
		return err
	}
	if !isGrokVideoUsageResult(result, nil) {
		ApplyOpenAIImageBillingResolution(result)
	}
	logServiceTierBillingDowngrade("service.openai_gateway", account, result.RequestID, ApplyOpenAIServiceTierBillingResolution(billingAccount, result))

	// OpenAI input_tokens 是总输入，包含缓存读取和缓存写入明细。
	// 将三类 token 拆成互斥桶，避免缓存写入同时按普通输入和 cache_write 重复计费。
	// 计费 token 统一由 billingUsageTokens 拆分；OpenAI 30m/12h 写入拆分只在上游上报且自洽时非零。
	tokens := result.Usage.billingUsageTokens()
	actualInputTokens := tokens.InputTokens

	// Get rate multiplier
	multiplier := 1.0
	if s.cfg != nil {
		multiplier = s.cfg.Default.RateMultiplier
	}
	subscriptionMultiplier := multiplier
	balanceMultiplier := multiplier
	if input.SubscriptionScopeID != nil && APIKeyEffectiveBillingMode(apiKey) == APIKeyBillingModeAuto {
		// 受限 auto 沿用创建快照；快照缺失时也不能为展示倍率另选新套餐。
		if *input.SubscriptionScopeID <= 0 || (subscription != nil && subscription.ID != *input.SubscriptionScopeID) {
			return ErrUsageBillingSubscriptionScopeInvalid
		}
	} else {
		subscription = resolveUsageSubscriptionForAPIKey(ctx, apiKey, subscription, s.userSubRepo, usageSubscriptionResolverFrom(s.usageBillingRepo), user.ID, apiKey.GroupID)
	}
	if apiKey.GroupID != nil && apiKey.Group != nil {
		subscriptionMultiplier = apiKey.Group.RateMultiplier
		// 订阅预检通过不代表它会承担整笔费用，余额回退必须提前解析用户专属倍率。
		balanceMultiplier = s.resolveUserGroupRateMultiplier(ctx, user.ID, *apiKey.GroupID, apiKey.Group.RateMultiplier)
	}
	if apiKey.GroupID != nil && apiKey.Group != nil && subscription == nil {
		multiplier = balanceMultiplier
	} else {
		multiplier = resolveUsageRateMultiplier(ctx, user.ID, apiKey.GroupID, apiKey.Group, multiplier, subscription, nil)
	}
	// token 倍率叠加高峰因子（token 计费含图片 token，图片按次倍率不受影响）。高峰因子按请求时刻现算，
	// 不并入上面的 Resolve，以免污染 user:group 倍率缓存。
	baseMultiplier := multiplier
	rateNow := timezone.Now()
	if s.usageBillingNow != nil {
		rateNow = s.usageBillingNow()
	}
	if !input.PricingAt.IsZero() {
		rateNow = input.PricingAt
	}
	multiplier, imageMultiplier := computePeakAwareMultipliers(apiKey, baseMultiplier, rateNow)
	imageMultiplier = resolveImageSubscriptionRateMultiplier(apiKey, subscription, baseMultiplier)
	peakScale, _ := computePeakAwareMultipliers(apiKey, 1, rateNow)
	videoMultiplier := resolveVideoSubscriptionRateMultiplier(apiKey, subscription, baseMultiplier)

	var cost *CostBreakdown
	var billingModels []string
	if account.IsTypeSafe() {
		// TypeSafe 按客户端可请求的公开型号查价。私有部署名及 Key 别名继续进入映射链，
		// 不能作为替代价格，以免与其它平台的免费或高价型号串用。
		billingModels = []string{firstNonEmpty(result.BillingModel, result.Model)}
	} else {
		billingModels = usageBillingModelCandidates(
			openAIUsageBillingModel(result, input.ChannelUsageFields),
			result.BillingModel, input.ChannelMappedModel, input.OriginalModel,
			result.UpstreamModel, result.Model,
		)
	}
	billingModels = s.filterCNProviderBillingModelCandidates(ctx, account, apiKey, billingModels, result.UpstreamModel)
	serviceTier := ""
	if result.ServiceTier != nil {
		serviceTier = strings.TrimSpace(*result.ServiceTier)
	}
	if input.ImageQuote != nil {
		// 最终数量/尺寸使用冻结价卡；账号故障转移或管理员改价不能改变已预占的合同。
		cost, err = input.ImageQuote.settledCost(result.ImageSize, result.ImageCount, input.ImageReservation)
	} else {
		cost, err = s.calculateOpenAIRecordUsageCostAt(
			ctx,
			result,
			apiKey,
			billingModels,
			multiplier,
			imageMultiplier,
			videoMultiplier,
			baseMultiplier,
			tokens,
			serviceTier,
			rateNow,
		)
	}
	if err != nil {
		if HasCreativeTextUsageSink(ctx) || input.PrepareLegacyVideoQuote || !isUsagePricingUnavailableError(err) {
			return err
		}
		logger.L().With(
			zap.String("component", "service.openai_gateway"),
			zap.Strings("billing_models", billingModels),
			zap.String("requested_model", input.OriginalModel),
			zap.String("mapped_model", input.ChannelMappedModel),
			zap.String("upstream_model", result.UpstreamModel),
			zap.Int64("api_key_id", apiKey.ID),
			zap.Int64("account_id", account.ID),
		).Warn("openai_usage.pricing_missing_record_zero_cost", zap.Error(err))
		cost = &CostBreakdown{BillingMode: string(BillingModeToken)}
	}

	// 免费 Fast 只减免用户侧费用。保留 Fast 的 TotalCost 供账号统计和审计，
	// 并记录 Standard 基础金额供统一订阅/余额分配使用。
	var billingBaseAmountUSD *float64
	if input.ImageReservation == nil && groupBillsOpenAIFastAtStandard(apiKey, billingAccount, serviceTier) && cost != nil {
		standardCost, standardErr := s.calculateOpenAIRecordUsageCostAt(
			ctx,
			result,
			apiKey,
			billingModels,
			multiplier,
			imageMultiplier,
			videoMultiplier,
			baseMultiplier,
			tokens,
			"",
			rateNow,
		)
		if standardErr != nil {
			if !isUsagePricingUnavailableError(standardErr) {
				return standardErr
			}
			// 标准价不可用时沿用既有缺价行为：不向用户扣费，但保留 Fast
			// 成本用于账号统计，避免一次新策略把成功请求变成计费错误。
			logger.L().With(
				zap.String("component", "service.openai_gateway"),
				zap.String("request_id", result.RequestID),
			).Warn("openai_usage.standard_pricing_missing_free_fast_zero_cost", zap.Error(standardErr))
			standardCost = &CostBreakdown{}
		}
		standardBase := standardCost.TotalCost
		billingBaseAmountUSD = &standardBase
		cost.ActualCost = standardCost.ActualCost
	}

	// 预填 billing_type 仅用于 simple mode / 持久化前对象，真实扣费结果会在统一扣费后回填。
	isSubscriptionBilling := subscription != nil
	billingType := BillingTypeBalance
	if isSubscriptionBilling {
		billingType = BillingTypeSubscription
	}

	// Create usage log
	durationMs := int(result.Duration.Milliseconds())
	accountRateMultiplier := account.BillingRateMultiplier()
	requestID := resolveUsageBillingRequestID(ctx, result.RequestID)
	if input.ImageReservation != nil {
		// 生成结果的上游 ID 与受理 ID 不一定相同，始终使用预占账本的稳定请求 ID。
		requestID = input.ImageReservation.ID
	}
	if result.OpenAIWSMode {
		if upstreamRequestID := strings.TrimSpace(result.RequestID); upstreamRequestID != "" {
			requestID = upstreamRequestID
		}
	}
	// 异步 Grok 视频始终使用稳定任务 ID 去重，使状态与内容轮询共享一笔费用。
	// 否则 Redis 领取记录丢失时，上下文局部的客户端或本地 ID 会让每次轮询新增记录。
	if result.VideoCount > 0 {
		if stable := StableGrokVideoBillingRequestID(firstNonEmpty(
			strings.TrimPrefix(strings.TrimSpace(result.RequestID), "grok-video:"),
			strings.TrimSpace(result.ResponseID),
			strings.TrimPrefix(strings.TrimSpace(requestID), "grok-video:"),
		)); stable != "" {
			requestID = stable
		}
	}

	// 确定 RequestedModel（渠道映射前的原始模型）
	requestedModel := result.Model
	if input.OriginalModel != "" {
		requestedModel = input.OriginalModel
	}

	imageSizeBreakdown := cloneImageSizeBreakdown(result.ImageSizeBreakdown)
	if result.Usage.ImageCacheReadTokens > 0 {
		if imageSizeBreakdown == nil {
			imageSizeBreakdown = make(map[string]int)
		}
		// 使用既有 JSONB 保留图片缓存明细，不覆盖尺寸桶或修改结果快照。
		imageSizeBreakdown["image_cache_read_tokens"] = result.Usage.ImageCacheReadTokens
	}
	usageLog := &UsageLog{
		UserID:            usageActorUserID(apiKey, user),
		BillingUserID:     user.ID,
		TeamID:            apiKey.TeamID,
		APIKeyID:          apiKey.ID,
		AccountID:         account.ID,
		RequestID:         requestID,
		UpstreamRequestID: usageUpstreamRequestIDPtr(account, result.UpstreamHeaders, result.OpenAIWSMode),
		Model:             result.Model,
		RequestedModel:    requestedModel,
		UpstreamModel:     optionalTrimmedStringPtr(result.UpstreamModel),
		ServiceTier:       result.ServiceTier,
		ReasoningEffort:   result.ReasoningEffort,
		RequestedReasoningEffort: coalesceRequestedReasoningEffort(
			result.RequestedReasoningEffort,
			ResolveRequestedReasoningEffort(input.RequestBody, input.OriginalModel, firstNonEmpty(result.UpstreamModel, input.ChannelMappedModel, result.Model)),
		),
		InboundEndpoint:        optionalTrimmedStringPtr(input.InboundEndpoint),
		UpstreamEndpoint:       optionalTrimmedStringPtr(input.UpstreamEndpoint),
		InputTokens:            actualInputTokens,
		OutputTokens:           result.Usage.OutputTokens,
		CacheCreationTokens:    result.Usage.CacheCreationInputTokens,
		CacheCreation30mTokens: result.Usage.CacheCreation30mInputTokens,
		CacheCreation5mTokens:  result.Usage.CacheCreation5mTokens,
		CacheCreation1hTokens:  result.Usage.CacheCreation1hTokens,
		CacheCreation12hTokens: result.Usage.CacheCreation12hInputTokens,
		CacheReadTokens:        result.Usage.CacheReadInputTokens,
		ImageInputTokens:       result.Usage.ImageInputTokens,
		ImageOutputTokens:      result.Usage.ImageOutputTokens,
		ImageCount:             result.ImageCount,
		ImageSize:              optionalTrimmedStringPtr(result.ImageSize),
		ImageInputSize:         optionalTrimmedStringPtr(result.ImageInputSize),
		ImageOutputSize:        optionalTrimmedStringPtr(result.ImageOutputSize),
		ImageSizeSource:        optionalTrimmedStringPtr(result.ImageSizeSource),
		ImageSizeBreakdown:     imageSizeBreakdown,
	}
	isVideoUsage := isGrokVideoUsageResult(result, billingModels)
	if isVideoUsage {
		usageLog.VideoCount = result.VideoCount
		usageLog.VideoResolution = optionalTrimmedStringPtr(NormalizeVideoBillingResolutionOrDefault(result.VideoResolution))
		videoDurationSeconds := NormalizeVideoBillingDurationSecondsOrDefault(result.VideoDurationSeconds)
		usageLog.VideoDurationSeconds = &videoDurationSeconds
	}
	if cost != nil {
		usageLog.InputCost = cost.InputCost
		usageLog.ImageInputCost = cost.ImageInputCost
		usageLog.OutputCost = cost.OutputCost
		usageLog.ImageOutputCost = cost.ImageOutputCost
		usageLog.CacheCreationCost = cost.CacheCreationCost
		usageLog.CacheReadCost = cost.CacheReadCost
		usageLog.TotalCost = cost.TotalCost
		usageLog.ActualCost = cost.ActualCost
		usageLog.LongContextBillingApplied = cost.LongContextBillingApplied
	}
	if isVideoUsage && (cost == nil || cost.BillingMode != string(BillingModeToken)) {
		usageLog.RateMultiplier = videoMultiplier
	} else if result.ImageCount > 0 && (cost == nil || cost.BillingMode != string(BillingModeToken)) {
		usageLog.RateMultiplier = imageMultiplier
	} else {
		usageLog.RateMultiplier = multiplier
	}
	usageLog.AccountRateMultiplier = &accountRateMultiplier
	usageLog.BillingType = billingType
	usageLog.Stream = result.Stream
	usageLog.NativeCompactionV2 = input.NativeCompactionV2
	if input.CyberBlocked {
		usageLog.RequestType = RequestTypeCyberBlocked
	}
	usageLog.OpenAIWSMode = result.OpenAIWSMode
	usageLog.DurationMs = &durationMs
	usageLog.FirstTokenMs = result.FirstTokenMs
	usageLog.CreatedAt = time.Now()
	// 设置渠道信息
	usageLog.ChannelID = optionalInt64Ptr(input.ChannelID)
	usageLog.UpstreamResponseModel = input.responseModel(result.UpstreamResponseModel)
	usageLog.ModelMappingChain = optionalTrimmedStringPtr(input.ModelMappingChain)
	// 设置计费模式
	if cost != nil && cost.BillingMode != "" {
		billingMode := cost.BillingMode
		usageLog.BillingMode = &billingMode
	} else if isVideoUsage {
		billingMode := string(BillingModeVideo)
		usageLog.BillingMode = &billingMode
	} else if result.ImageCount > 0 {
		billingMode := string(BillingModeImage)
		usageLog.BillingMode = &billingMode
	} else {
		billingMode := string(BillingModeToken)
		usageLog.BillingMode = &billingMode
	}
	// 添加 UserAgent / IPAddress。取副本地址：指向 input 字段会让整个 input（含 Result
	// 及其引用的请求体）随异步写入的 usageLog 一直存活。
	if userAgent := input.UserAgent; userAgent != "" {
		usageLog.UserAgent = &userAgent
	}
	if ipAddress := input.IPAddress; ipAddress != "" {
		usageLog.IPAddress = &ipAddress
	}

	// 添加 SessionID（客户端显式会话标识；缺失/无效时保持 nil）
	usageLog.SessionID = optionalTrimmedStringPtr(input.ClientSessionID)

	if apiKey.GroupID != nil {
		usageLog.GroupID = apiKey.GroupID
	}
	if subscription != nil {
		usageLog.SubscriptionID = &subscription.ID
	}

	// 计算账号统计定价费用（Qoder 会先按原始请求 alias、再按渠道 route key / 最终 upstream 匹配自定义规则）
	if apiKey.GroupID != nil {
		statsCtx := ctx
		if openAISubscriptionLongContextExempt(billingAccount, result) {
			statsCtx = context.WithValue(ctx, accountStatsLongContextContextKey{}, true)
		}
		applyAccountStatsCost(statsCtx, usageLog, s.channelService, s.billingService,
			account.ID, *apiKey.GroupID, result.UpstreamModel, requestedModel, input.ChannelMappedModel,
			tokens, cost.TotalCost,
		)
	}

	simpleModeKeyRateLimitOnly := simpleModeKeyRateLimitBillingEnabled(s.cfg, apiKey)
	if s.cfg != nil && s.cfg.RunMode == config.RunModeSimple && !simpleModeKeyRateLimitOnly && !input.PrepareLegacyVideoQuote {
		writeUsageLogBestEffort(ctx, s.usageLogRepo, usageLog, "service.openai_gateway")
		logger.LegacyPrintf("service.openai_gateway", "[SIMPLE MODE] Usage recorded (not billed): user=%d, tokens=%d", usageLog.UserID, usageLog.TotalTokens())
		s.deferredService.ScheduleLastUsedUpdate(account.ID)
		return nil
	}

	// 后扣运行在 worker 池的 background ctx 上，无法再从 ctx 读取 ForcePlatform；
	// 未设置时回退到分组平台，兼容测试和内部直接调用方。
	quotaPlatform := input.QuotaPlatform
	if quotaPlatform == "" {
		quotaPlatform = PlatformFromAPIKey(apiKey)
	}
	mediaMode := BillingMode("")
	switch {
	case result.WebSearchCalls > 0 || result.AudioUsage != nil:
		mediaMode = BillingModePerRequest
	case isGrokVideoUsageResult(result, billingModels):
		mediaMode = BillingModeVideo
	case result.ImageCount > 0:
		mediaMode = BillingModeImage
	}
	allocationRates := resolveUsageBillingAllocationRates(apiKey, cost.BillingMode, mediaMode, subscriptionMultiplier, balanceMultiplier, peakScale)
	if input.PrepareLegacyVideoQuote && input.SubscriptionScopeID != nil && subscription != nil {
		if *input.SubscriptionScopeID <= 0 || subscription.ID != *input.SubscriptionScopeID {
			return ErrUsageBillingSubscriptionScopeInvalid
		}
		// 旧视频只允许原订阅参与结算：baseMultiplier 已按创建快照中的套餐倍率解析。
		// Token 高峰只乘一次；媒体优先级读取创建快照，缺少套餐覆盖则保留独立倍率。
		allocationRates = resolveUsageBillingAllocationRates(apiKey, cost.BillingMode, mediaMode, baseMultiplier, balanceMultiplier, peakScale)
		if cost.BillingMode != string(BillingModeToken) {
			switch mediaMode {
			case BillingModeImage:
				allocationRates.SubscriptionRateMultiplier = imageMultiplier
			case BillingModeVideo:
				allocationRates.SubscriptionRateMultiplier = videoMultiplier
			}
		}
		// 报价一经落盘，数据库不能再用后来修改的套餐倍率覆盖它；普通多订阅分摊不走此分支。
		allocationRates.DisablePlanGroupRateMultiplier = true
	}
	if input.ImageReservation != nil {
		hold := input.ImageReservation.Hold
		allocationRates = usageBillingAllocationRates{
			SubscriptionRateMultiplier:      hold.SubscriptionRateMultiplier,
			SubscriptionRateMultiplierScale: hold.SubscriptionRateMultiplierScale,
			BalanceRateMultiplier:           hold.BalanceRateMultiplier,
			DisablePlanGroupRateMultiplier:  hold.DisablePlanGroupRateMultiplier,
		}
	}

	params := &usageBillingParams{
		SimpleModeKeyRateLimitOnly:      simpleModeKeyRateLimitOnly,
		Cost:                            cost,
		User:                            user,
		APIKey:                          apiKey,
		Account:                         account,
		Subscription:                    subscription,
		SubscriptionScopeID:             input.SubscriptionScopeID,
		ImageReservation:                input.ImageReservation,
		RequestPayloadHash:              resolveUsageBillingPayloadFingerprint(ctx, input.RequestPayloadHash),
		AccountRateMultiplier:           accountRateMultiplier,
		SubscriptionRateMultiplier:      allocationRates.SubscriptionRateMultiplier,
		SubscriptionRateMultiplierScale: allocationRates.SubscriptionRateMultiplierScale,
		BalanceRateMultiplier:           allocationRates.BalanceRateMultiplier,
		RateMultipliersResolved:         true,
		DisablePlanGroupRateMultiplier:  allocationRates.DisablePlanGroupRateMultiplier,
		APIKeyService:                   input.APIKeyService,
		Platform:                        quotaPlatform,
		BillingBaseAmountUSD:            billingBaseAmountUSD,
	}
	if input.PrepareLegacyVideoQuote {
		// 报价只保存安全账务值，执行命令也冻结，避免 Key 额度配置变化改变幂等指纹。
		usageLog.User, usageLog.APIKey, usageLog.Account, usageLog.Group, usageLog.Subscription = nil, nil, nil, nil, nil
		command := buildUsageBillingCommand(requestID, usageLog, params)
		command.LegacyVideoTaskID = input.LegacyVideoTaskID
		input.LegacyVideoQuote = &LegacyVideoBillingQuote{Cost: cost, Log: usageLog, Rates: allocationRates,
			Command: command, SubscriptionScopeID: input.SubscriptionScopeID,
			AccountRate: accountRateMultiplier, BaseAmount: billingBaseAmountUSD,
			SimpleMode:                 s.cfg != nil && s.cfg.RunMode == config.RunModeSimple && !simpleModeKeyRateLimitOnly,
			SimpleModeKeyRateLimitOnly: simpleModeKeyRateLimitOnly}
		return nil
	}
	if input.ImageReservation != nil && !input.SkipImageSettlementEvidence {
		// 捕获前先保存不可变的成功证据；失败时只恢复同一命令，不重新选价、选组或生成。
		if recovery, ok := s.usageBillingRepo.(ImageBillingSettlementRepository); ok {
			evidence := &ImageBillingSettlementEvidence{Version: 1, Command: *buildUsageBillingCommand(requestID, usageLog, params), Usage: *usageLog}
			if err := recovery.SaveImageBillingSettlementEvidence(ctx, evidence); err != nil {
				return err
			}
		}
	}
	_, billingErr := applyUsageBilling(ctx, requestID, usageLog, params, s.billingDeps(), s.usageBillingRepo)

	if billingErr != nil {
		if HasCreativeTextUsageSink(ctx) {
			return billingErr
		}
		// 结算事务失败时仍保留已计算的用量与成本明细；ActualCost 置零明确表示本次未成功结算。
		usageLog.ActualCost = 0
		writeUsageLogBestEffort(ctx, s.usageLogRepo, usageLog, "service.openai_gateway")
		return billingErr
	}
	writeUsageLogBestEffort(ctx, s.usageLogRepo, usageLog, "service.openai_gateway")
	if input.ImageReservation != nil {
		// 异步图片捕获会重试：首次失败已写入零金额占位，重试成功的同请求记录被唯一键跳过，这里按账本实际分配修复。
		repairUnsettledUsageLog(ctx, s.usageLogRepo, usageLog, "service.openai_gateway")
	}
	return nil
}

// calculateOpenAIRecordUsageCost 保留旧 unit 测试的兼容入口。
//
//nolint:unused // 该入口只供带 unit tag 的历史计费测试调用。
func (s *OpenAIGatewayService) calculateOpenAIRecordUsageCost(
	ctx context.Context,
	result *OpenAIForwardResult,
	apiKey *APIKey,
	billingModels []string,
	multiplier float64,
	imageMultiplier float64,
	videoMultiplier float64,
	webSearchMultiplier float64,
	tokens UsageTokens,
	serviceTier string,
) (*CostBreakdown, error) {
	return s.calculateOpenAIRecordUsageCostAt(ctx, result, apiKey, billingModels, multiplier, imageMultiplier, videoMultiplier, webSearchMultiplier, tokens, serviceTier, time.Time{})
}

// calculateOpenAIRecordUsageCostAt 使用固定请求时刻计算费用，确保渠道分时倍率与高峰倍率同刻。
func (s *OpenAIGatewayService) calculateOpenAIRecordUsageCostAt(
	ctx context.Context,
	result *OpenAIForwardResult,
	apiKey *APIKey,
	billingModels []string,
	multiplier float64,
	imageMultiplier float64,
	videoMultiplier float64,
	webSearchMultiplier float64,
	tokens UsageTokens,
	serviceTier string,
	pricingAt time.Time,
) (*CostBreakdown, error) {
	billingModel := firstUsageBillingModel(billingModels)
	if result != nil && result.WebSearchCalls > 0 {
		// Codex alpha/search 网页搜索按次计费：上游不返回 usage/token 字段，单价只取
		// 分组覆盖价（nil 时默认 0.01 = 官方 $10/1000 次），不参与渠道级模型定价。
		// 倍率与 image/video 按次口径一致：使用不含高峰因子的基础倍率
		//（用户专属 > 分组 rate_multiplier > 系统默认），与分组表单的价格预览承诺一致。
		return s.billingService.CalculateWebSearchCost(result.WebSearchCalls, webSearchPricePerCallFromAPIKey(apiKey), webSearchMultiplier), nil
	}
	if isGrokVideoUsageResult(result, billingModels) {
		if resolved := s.resolveOpenAIChannelPricing(ctx, billingModel, apiKey); resolved == nil || resolved.Mode != BillingModeToken {
			return s.calculateOpenAIVideoCost(ctx, billingModel, apiKey, result, videoMultiplier), nil
		}
	}
	if result != nil && result.AudioUsage != nil {
		if resolved := s.resolveOpenAIChannelPricing(ctx, billingModel, apiKey); resolved != nil &&
			(resolved.Mode == BillingModePerRequest) {
			gid := apiKey.Group.ID
			return s.billingService.CalculateCostUnified(CostInput{
				Ctx: ctx, Model: billingModel, GroupID: &gid, Group: apiKey.Group,
				UsageUnits: result.AudioUsage.DurationOrUnits, SizeTier: result.AudioUsage.Mode,
				RateMultiplier: webSearchMultiplier, Resolver: s.resolver, Resolved: resolved,
			})
		}
		cfg := groupAudioPriceConfigFromAPIKey(apiKey)
		return s.billingService.CalculateAudioCost(result.AudioUsage.Mode, result.AudioUsage.DurationOrUnits, cfg, webSearchMultiplier), nil
	}

	if result != nil && result.ImageCount > 0 {
		// 渠道定价为令牌计费时走令牌路径，否则走图片计费
		if resolved := s.resolveOpenAIChannelPricing(ctx, billingModel, apiKey); resolved == nil || resolved.Mode != BillingModeToken {
			return s.calculateOpenAIImageCost(ctx, billingModel, apiKey, result, imageMultiplier), nil
		}
	}

	// Token 成本与搜索附加费分开计算，搜索费不得掩盖 token 定价失败。
	var tokenCost *CostBreakdown
	var lastErr error
	if len(billingModels) > 0 && billingModel != "" {
		for _, candidate := range billingModels {
			candidate = strings.TrimSpace(candidate)
			if candidate == "" {
				continue
			}
			cost, err := s.calculateOpenAIRecordUsageTokenCostWithImages(
				ctx,
				apiKey,
				candidate,
				multiplier,
				pricingAt,
				tokens,
				serviceTier,
				forwardResultReasoningEffort(result),
				result,
			)
			if err == nil {
				tokenCost = cost
				break
			}
			lastErr = err
		}
	}

	var searchCost *CostBreakdown
	if result != nil && result.SearchCount > 0 {
		price := groupSearchPricePer1kFromAPIKey(apiKey)
		if price != nil && *price == 0 {
			logger.L().Info("openai_usage.search_price_per_1k_explicit_free",
				zap.Int("search_count", result.SearchCount),
				zap.String("model", billingModel),
				zap.Int64("api_key_id", apiKey.ID),
				zap.Any("group_id", apiKey.GroupID),
			)
		}
		searchCost = s.billingService.CalculateSearchCost(result.SearchCount, price, webSearchMultiplier)
	}

	tokenBillingAttempted := len(billingModels) > 0 && billingModel != ""
	if tokenCost == nil {
		if tokenBillingAttempted {
			if lastErr == nil {
				lastErr = fmt.Errorf("%w: no non-empty billing model candidates", ErrModelPricingUnavailable)
			}
			return nil, fmt.Errorf("calculate OpenAI usage cost failed for billing models %s: %w", strings.Join(billingModels, ","), lastErr)
		}
		// 仅搜索且没有模型的纯工具路径允许单独计算搜索费用。
		if searchCost != nil {
			return searchCost, nil
		}
		if lastErr == nil {
			lastErr = fmt.Errorf("%w: openai usage billing model is empty", ErrModelPricingUnavailable)
		}
		return nil, fmt.Errorf("calculate OpenAI usage cost failed for billing models %s: %w", strings.Join(billingModels, ","), lastErr)
	}
	if searchCost == nil || (searchCost.TotalCost == 0 && searchCost.ActualCost == 0) {
		return tokenCost, nil
	}
	// 费用由令牌费用与搜索附加费相加。
	tokenCost.TotalCost += searchCost.TotalCost
	tokenCost.ActualCost += searchCost.ActualCost
	return tokenCost, nil
}

// isGrokVideoBillingModel 判断模型是否属于 Grok 视频生成系列。
func isGrokVideoBillingModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "grok-imagine-video")
}

// isGrokVideoUsageResult 结合视频数量和模型候选识别 Grok 视频用量。
func isGrokVideoUsageResult(result *OpenAIForwardResult, billingModels []string) bool {
	if result == nil || result.VideoCount <= 0 {
		return false
	}
	// VideoCount 本身就是异步视频完成计费的权威依据。
	// 存在模型族时优先匹配，但不得因重命名或映射丢失视频计费模式。
	candidates := append([]string{}, billingModels...)
	candidates = append(candidates, result.BillingModel, result.Model, result.UpstreamModel)
	for _, candidate := range candidates {
		if isGrokVideoBillingModel(candidate) {
			return true
		}
	}
	return true
}

// isUsagePricingUnavailableError 判断错误是否仅表示模型缺少可用定价。
func isUsagePricingUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrModelPricingUnavailable) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no pricing available") || strings.Contains(msg, "pricing not found")
}

func (s *OpenAIGatewayService) calculateOpenAIRecordUsageTokenCostAt(
	ctx context.Context,
	apiKey *APIKey,
	billingModel string,
	multiplier float64,
	pricingAt time.Time,
	tokens UsageTokens,
	serviceTier string,
	reasoningEffort string,
) (*CostBreakdown, error) {
	return s.calculateOpenAIRecordUsageTokenCostWithImages(ctx, apiKey, billingModel, multiplier, pricingAt, tokens, serviceTier, reasoningEffort, nil)
}

func (s *OpenAIGatewayService) calculateOpenAIRecordUsageTokenCostWithImages(
	ctx context.Context,
	apiKey *APIKey,
	billingModel string,
	multiplier float64,
	pricingAt time.Time,
	tokens UsageTokens,
	serviceTier string,
	reasoningEffort string,
	result *OpenAIForwardResult,
) (*CostBreakdown, error) {
	if s.resolver != nil && apiKey.Group != nil {
		gid := apiKey.Group.ID
		resolved := s.resolver.Resolve(ctx, PricingInput{Model: billingModel, GroupID: &gid, Group: apiKey.Group})
		// 已确认没有出图时不收按图费用，搜索、令牌与按请求结算保持原逻辑。
		if result != nil && result.ImageCount == 0 && !result.ImageCountUnmeasured && tokens.ImageOutputTokens == 0 && resolved != nil && resolved.Mode == BillingModeImage {
			return &CostBreakdown{BillingMode: string(BillingModeImage)}, nil
		}
		return s.billingService.CalculateCostUnified(CostInput{
			Resolved:        resolved,
			Ctx:             ctx,
			Model:           billingModel,
			GroupID:         &gid,
			Group:           apiKey.Group,
			Tokens:          tokens,
			RequestCount:    1,
			RateMultiplier:  multiplier,
			PricingAt:       pricingAt,
			ServiceTier:     serviceTier,
			ReasoningEffort: reasoningEffort,
			Resolver:        s.resolver,
		})
	}
	return s.billingService.CalculateCostUnified(CostInput{
		Ctx: ctx, Model: billingModel, Tokens: tokens, RateMultiplier: multiplier,
		ServiceTier: serviceTier, ReasoningEffort: reasoningEffort,
	})
}

// forwardResultReasoningEffort 只使用实际转发档位，避免按客户端改写前的 max 扣费。
func forwardResultReasoningEffort(result *OpenAIForwardResult) string {
	if result == nil || result.ReasoningEffort == nil {
		return ""
	}
	return *result.ReasoningEffort
}

func (s *OpenAIGatewayService) calculateOpenAIImageCost(
	ctx context.Context,
	billingModel string,
	apiKey *APIKey,
	result *OpenAIForwardResult,
	multiplier float64,
) *CostBreakdown {
	sizeTier := NormalizeImageBillingTierOrDefault(result.ImageSize)
	resolved := s.resolveOpenAIChannelPricing(ctx, billingModel, apiKey)
	if resolved != nil && resolved.Source == PricingSourceGroup &&
		(resolved.Mode == BillingModePerRequest || resolved.Mode == BillingModeImage) {
		gid := apiKey.Group.ID
		cost, err := s.billingService.CalculateCostUnified(CostInput{
			Ctx: ctx, Model: billingModel, GroupID: &gid, Group: apiKey.Group,
			RequestCount: result.ImageCount, SizeTier: sizeTier,
			RateMultiplier: multiplier, Resolver: s.resolver, Resolved: resolved,
		})
		if err == nil {
			return cost
		}
	}
	groupConfig := imagePriceConfigFromAPIKey(apiKey)
	if apiKeyHasConfiguredImagePrice(apiKey, sizeTier) {
		return s.billingService.CalculateImageCost(billingModel, sizeTier, result.ImageCount, groupConfig, multiplier)
	}
	if refreshed := s.apiKeyWithFreshGroupMediaPricing(ctx, apiKey); refreshed != apiKey {
		apiKey = refreshed
		groupConfig = imagePriceConfigFromAPIKey(apiKey)
		if apiKeyHasConfiguredImagePrice(apiKey, sizeTier) {
			return s.billingService.CalculateImageCost(billingModel, sizeTier, result.ImageCount, groupConfig, multiplier)
		}
	}
	if resolved != nil && resolved.Source == PricingSourceChannel &&
		(resolved.Mode == BillingModePerRequest || resolved.Mode == BillingModeImage) {
		gid := apiKey.Group.ID
		cost, err := s.billingService.CalculateCostUnified(CostInput{
			Ctx:            ctx,
			Model:          billingModel,
			GroupID:        &gid,
			Group:          apiKey.Group,
			RequestCount:   result.ImageCount,
			SizeTier:       sizeTier,
			RateMultiplier: multiplier,
			Resolver:       s.resolver,
			Resolved:       resolved,
		})
		if err == nil {
			return cost
		}
		logger.LegacyPrintf("service.openai_gateway", "Calculate image channel cost failed: %v", err)
	}

	return s.billingService.CalculateImageCost(billingModel, sizeTier, result.ImageCount, groupConfig, multiplier)
}

func (s *OpenAIGatewayService) calculateOpenAIVideoCost(
	ctx context.Context,
	billingModel string,
	apiKey *APIKey,
	result *OpenAIForwardResult,
	multiplier float64,
) *CostBreakdown {
	videoCount := result.VideoCount
	if videoCount <= 0 {
		videoCount = 1
	}
	resolution := NormalizeVideoBillingResolutionOrDefault(result.VideoResolution)
	durationSeconds := NormalizeVideoBillingDurationSecondsOrDefault(result.VideoDurationSeconds)
	resolved := s.resolveOpenAIChannelPricing(ctx, billingModel, apiKey)
	if resolved != nil && resolved.Source == PricingSourceGroup && resolved.Mode == BillingModeVideo {
		gid := apiKey.Group.ID
		cost, err := s.billingService.CalculateCostUnified(CostInput{
			Ctx: ctx, Model: billingModel, GroupID: &gid, Group: apiKey.Group,
			UsageUnits: float64(videoCount * durationSeconds), SizeTier: resolution,
			RateMultiplier: multiplier, Resolver: s.resolver, Resolved: resolved,
		})
		if err == nil {
			return cost
		}
	}
	groupConfig := videoPriceConfigFromAPIKey(apiKey)
	if apiKeyHasConfiguredVideoPrice(apiKey, billingModel, resolution) {
		return s.billingService.CalculateVideoCost(billingModel, resolution, videoCount, durationSeconds, groupConfig, multiplier)
	}
	if refreshed := s.apiKeyWithFreshGroupMediaPricing(ctx, apiKey); refreshed != apiKey {
		apiKey = refreshed
		groupConfig = videoPriceConfigFromAPIKey(apiKey)
		if apiKeyHasConfiguredVideoPrice(apiKey, billingModel, resolution) {
			return s.billingService.CalculateVideoCost(billingModel, resolution, videoCount, durationSeconds, groupConfig, multiplier)
		}
	}
	if resolved != nil && resolved.Source == PricingSourceChannel &&
		(resolved.Mode == BillingModePerRequest || resolved.Mode == BillingModeImage || resolved.Mode == BillingModeVideo) {
		// 渠道 per_request/image 定价保持"按请求次数"口径（价格由管理员按次配置），不乘视频时长。
		gid := apiKey.Group.ID
		units := float64(videoCount)
		if resolved.Mode == BillingModeVideo {
			units = float64(videoCount * durationSeconds)
		}
		cost, err := s.billingService.CalculateCostUnified(CostInput{
			Ctx:            ctx,
			Model:          billingModel,
			GroupID:        &gid,
			Group:          apiKey.Group,
			RequestCount:   videoCount,
			UsageUnits:     units,
			SizeTier:       resolution,
			RateMultiplier: multiplier,
			Resolver:       s.resolver,
			Resolved:       resolved,
		})
		if err == nil {
			cost.BillingMode = string(BillingModeVideo)
			return cost
		}
		logger.LegacyPrintf("service.openai_gateway", "Calculate video channel cost failed: %v", err)
	}

	return s.billingService.CalculateVideoCost(billingModel, resolution, videoCount, durationSeconds, groupConfig, multiplier)
}

// apiKeyWithFreshGroupMediaPricing 在认证快照可能缺少新增价格字段时，从数据库回源完整分组。
func (s *OpenAIGatewayService) apiKeyWithFreshGroupMediaPricing(ctx context.Context, apiKey *APIKey) *APIKey {
	if apiKey == nil || apiKey.GroupID == nil || *apiKey.GroupID <= 0 {
		return apiKey
	}
	if !groupMediaPricingLooksIncomplete(apiKey.Group) {
		return apiKey
	}
	if s == nil || s.schedulerSnapshot == nil || s.schedulerSnapshot.groupRepo == nil {
		return apiKey
	}
	group, err := s.schedulerSnapshot.groupRepo.GetByIDLite(ctx, *apiKey.GroupID)
	if err != nil || group == nil {
		return apiKey
	}
	clone := *apiKey
	clone.Group = group
	return &clone
}

// groupMediaPricingLooksIncomplete 判断分组对象是否可能来自缺少新增价格字段的旧快照。
// 正常加载的分组会包含独立倍率或至少一个媒体、搜索、语音价格字段；空壳对象需要回源。
func groupMediaPricingLooksIncomplete(group *Group) bool {
	if group == nil {
		return true
	}
	if group.ImageRateIndependent || group.VideoRateIndependent {
		return false
	}
	if group.ImageRateMultiplier != 0 || group.VideoRateMultiplier != 0 {
		return false
	}
	if len(group.VideoModelPrices) > 0 {
		return false
	}
	if len(group.ModelPricing) > 0 || group.LongContextPricingEnabled {
		return false
	}
	if group.SearchPricePer1k != nil ||
		group.AudioRealtimePricePerMin != nil ||
		group.AudioTTSPricePerMillionChars != nil ||
		group.AudioSTTPricePerHour != nil ||
		group.WebSearchPricePerCall != nil {
		return false
	}
	return group.ImagePrice1K == nil && group.ImagePrice2K == nil && group.ImagePrice4K == nil && group.ImagePrice8K == nil &&
		group.VideoPrice480P == nil && group.VideoPrice720P == nil && group.VideoPrice1080P == nil
}

// filterCNProviderBillingModelCandidates 防止国产供应商把客户端 claude 模型名
// 落入全局 Claude/Sonnet 兜底价。管理员显式配置的分组或渠道价格仍然有效。
func (s *OpenAIGatewayService) filterCNProviderBillingModelCandidates(
	ctx context.Context,
	account *Account,
	apiKey *APIKey,
	candidates []string,
	upstreamModels ...string,
) []string {
	if account == nil || !account.IsMultiProtocolAPIKey() {
		return candidates
	}
	// Zen 可原生服务 Claude；只有映射到其它家族的客户端别名才需要过滤。
	if (account.IsOpenCodeGo() || account.IsCommandCode() || account.IsCline()) && len(upstreamModels) > 0 &&
		strings.HasPrefix(strings.ToLower(lastOpenAIModelSegment(upstreamModels[0])), "claude-") {
		return candidates
	}
	filtered := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		if isCNProviderClaudeFallbackCandidate(candidate) &&
			s.resolveOpenAIChannelPricing(ctx, candidate, apiKey) == nil {
			continue
		}
		filtered = append(filtered, candidate)
	}
	return filtered
}

// isCNProviderClaudeFallbackCandidate 与全局 Claude 系列 fallback 的触发词保持
// 对齐，避免裸 opus/sonnet/haiku 别名绕过 CN 计费保护。
func isCNProviderClaudeFallbackCandidate(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	return strings.Contains(model, "claude") ||
		strings.Contains(model, "opus") ||
		strings.Contains(model, "sonnet") ||
		strings.Contains(model, "haiku")
}

func (s *OpenAIGatewayService) resolveOpenAIChannelPricing(ctx context.Context, billingModel string, apiKey *APIKey) *ResolvedPricing {
	if apiKey == nil {
		return nil
	}
	// 与创作台共用同一判定，避免同一分组同一模型在两条路径上的计价方式不一致。
	return resolveGroupChannelPricing(ctx, s.resolver, billingModel, apiKey.Group)
}

// ParseCodexRateLimitHeaders extracts Codex usage limits from response headers.
// Exported for use in ratelimit_service when handling OpenAI 429 responses.
func ParseCodexRateLimitHeaders(headers http.Header) *OpenAICodexUsageSnapshot {
	snapshot := &OpenAICodexUsageSnapshot{}
	hasData := false

	// Helper to parse float64 from header
	parseFloat := func(key string) *float64 {
		if v := headers.Get(key); v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				return &f
			}
		}
		return nil
	}

	// Helper to parse int from header
	parseInt := func(key string) *int {
		if v := headers.Get(key); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				return &i
			}
		}
		return nil
	}

	// Primary (weekly) limits
	if v := parseFloat("x-codex-primary-used-percent"); v != nil {
		snapshot.PrimaryUsedPercent = v
		hasData = true
	}
	if v := parseInt("x-codex-primary-reset-after-seconds"); v != nil {
		snapshot.PrimaryResetAfterSeconds = v
		hasData = true
	}
	if v := parseInt("x-codex-primary-window-minutes"); v != nil {
		snapshot.PrimaryWindowMinutes = v
		hasData = true
	}

	// Secondary (5h) limits
	if v := parseFloat("x-codex-secondary-used-percent"); v != nil {
		snapshot.SecondaryUsedPercent = v
		hasData = true
	}
	if v := parseInt("x-codex-secondary-reset-after-seconds"); v != nil {
		snapshot.SecondaryResetAfterSeconds = v
		hasData = true
	}
	if v := parseInt("x-codex-secondary-window-minutes"); v != nil {
		snapshot.SecondaryWindowMinutes = v
		hasData = true
	}

	// Overflow ratio
	if v := parseFloat("x-codex-primary-over-secondary-limit-percent"); v != nil {
		snapshot.PrimaryOverSecondaryPercent = v
		hasData = true
	}

	if !hasData {
		return nil
	}

	snapshot.UpdatedAt = time.Now().Format(time.RFC3339)
	return snapshot
}

func codexSnapshotBaseTime(snapshot *OpenAICodexUsageSnapshot, fallback time.Time) time.Time {
	if snapshot == nil {
		return fallback
	}
	if snapshot.UpdatedAt == "" {
		return fallback
	}
	base, err := time.Parse(time.RFC3339, snapshot.UpdatedAt)
	if err != nil {
		return fallback
	}
	return base
}

func codexResetAtRFC3339(base time.Time, resetAfterSeconds *int) *string {
	if resetAfterSeconds == nil {
		return nil
	}
	sec := *resetAfterSeconds
	if sec < 0 {
		sec = 0
	}
	resetAt := base.Add(time.Duration(sec) * time.Second).Format(time.RFC3339)
	return &resetAt
}

func buildCodexUsageExtraUpdates(snapshot *OpenAICodexUsageSnapshot, fallbackNow time.Time) map[string]any {
	if snapshot == nil {
		return nil
	}

	baseTime := codexSnapshotBaseTime(snapshot, fallbackNow)
	updates := make(map[string]any)

	// 保存原始 primary/secondary 字段，便于排查问题
	if snapshot.PrimaryUsedPercent != nil {
		updates["codex_primary_used_percent"] = *snapshot.PrimaryUsedPercent
	}
	if snapshot.PrimaryResetAfterSeconds != nil {
		updates["codex_primary_reset_after_seconds"] = *snapshot.PrimaryResetAfterSeconds
	}
	if snapshot.PrimaryWindowMinutes != nil {
		updates["codex_primary_window_minutes"] = *snapshot.PrimaryWindowMinutes
	}
	if snapshot.SecondaryUsedPercent != nil {
		updates["codex_secondary_used_percent"] = *snapshot.SecondaryUsedPercent
	}
	if snapshot.SecondaryResetAfterSeconds != nil {
		updates["codex_secondary_reset_after_seconds"] = *snapshot.SecondaryResetAfterSeconds
	}
	if snapshot.SecondaryWindowMinutes != nil {
		updates["codex_secondary_window_minutes"] = *snapshot.SecondaryWindowMinutes
	}
	if snapshot.PrimaryOverSecondaryPercent != nil {
		updates["codex_primary_over_secondary_percent"] = *snapshot.PrimaryOverSecondaryPercent
	}
	updates["codex_usage_updated_at"] = baseTime.Format(time.RFC3339)

	// 归一化到 5h/7d 规范字段
	if normalized := snapshot.Normalize(); normalized != nil {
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
		if reset5hAt := codexResetAtRFC3339(baseTime, normalized.Reset5hSeconds); reset5hAt != nil {
			updates["codex_5h_reset_at"] = *reset5hAt
		}
		if reset7dAt := codexResetAtRFC3339(baseTime, normalized.Reset7dSeconds); reset7dAt != nil {
			updates["codex_7d_reset_at"] = *reset7dAt
		}
	}

	return updates
}

// updateCodexUsageSnapshot 把全局额度响应头写入实际母账号。影子账号只接受独立的 Spark 额度。
func (s *OpenAIGatewayService) updateCodexUsageSnapshot(ctx context.Context, account *Account, snapshot *OpenAICodexUsageSnapshot) {
	if snapshot == nil || account == nil || account.IsShadow() {
		return
	}
	accountID := account.ID
	if s == nil || s.accountRepo == nil {
		return
	}

	now := time.Now()
	updates := buildCodexUsageExtraUpdates(snapshot, now)
	if len(updates) == 0 {
		return
	}
	if !s.getCodexSnapshotThrottle().Allow(accountID, now) {
		return
	}

	// 仅在成功落库后通知后台。提前取值，避免异步访问本轮可变的账号对象。
	notify := ResolveOpenAIAutoResetCreditConfig(account).Enabled
	go func() {
		updateCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.accountRepo.UpdateExtra(updateCtx, accountID, updates); err == nil && notify {
			notifyOpenAIAutoResetFromScheduler(accountID)
		}
	}()
}

func (s *OpenAIGatewayService) UpdateCodexUsageSnapshotFromHeaders(ctx context.Context, account *Account, headers http.Header) {
	if account == nil || account.ID <= 0 || headers == nil {
		return
	}
	if snapshot := ParseCodexRateLimitHeaders(headers); snapshot != nil {
		s.updateCodexUsageSnapshot(ctx, account, snapshot)
	}
}

// openAISubscriptionLongContextExempt 仅按实际凭据和发送模型识别上游成本豁免。
// 本站用户价格仍服从分组与渠道公开价卡，不随账号调度浮动。
func openAISubscriptionLongContextExempt(account *Account, result *OpenAIForwardResult) bool {
	if account == nil || account.Platform != PlatformOpenAI || !account.UsesOpenAICodexProtocol() || result == nil {
		return false
	}
	model := strings.TrimSpace(result.UpstreamModel)
	if model == "" {
		model = result.Model
	}
	return isOpenAIGPT61SolModel(model) || openAIAstraOrSolModelID(model) != ""
}
