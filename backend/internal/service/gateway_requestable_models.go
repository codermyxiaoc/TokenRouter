package service

import (
	"context"
	"log/slog"
	"sort"
	"strings"

	"github.com/TokenFlux/TokenRouter/internal/pkg/qoder"
)

// RequestableModel 描述客户端可请求的模型，以及模型广场应使用的定价模型。
type RequestableModel struct {
	ID               string
	PricingModel     string
	PricingAmbiguous bool
}

// RequestableModelsResult 是分组模型解析结果。
// Restricted 用于区分渠道限制后的空结果与旧版“没有显式模型”语义。
type RequestableModelsResult struct {
	Models                   []RequestableModel
	Restricted               bool
	HadExplicitAccountModels bool // 用于保持 /v1/models 的历史响应字段结构。
}

// ResolveRequestableModels 统一解析模型列表中的 R -> C -> U 链路。
// 只有至少一个平台匹配账号能够处理的客户端模型才会出现在结果中。
func (s *GatewayService) ResolveRequestableModels(ctx context.Context, groupID *int64, platform string) RequestableModelsResult {
	return s.resolveGatewayCatalog(ctx, groupID, platform, nil, nil)
}

// ResolveOpenAIModelCatalog 复用可请求模型路径，在同一次账号读取中附加 Codex 能力。
func (s *GatewayService) ResolveOpenAIModelCatalog(ctx context.Context, group *Group, catalog CodexModelCatalog) RequestableModelsResult {
	if group == nil || group.Platform != PlatformOpenAI {
		return RequestableModelsResult{Restricted: true}
	}
	return s.resolveGatewayCatalog(ctx, &group.ID, PlatformOpenAI, group, catalog)
}

// 这里只检查分组对账号身份的固定要求。临时冷却、限流和并发占用不改变已配置的模型身份。
func accountMeetsGroupIdentityRequirements(account *Account, group *Group) bool {
	return (!group.RequireOAuthOnly || account.IsOAuth()) && (!group.RequirePrivacySet || account.IsPrivacySet())
}

// 普通、复合和智能 Key 必须在生成候选与合并窗口前使用同一批合格账号。
func filterOpenAICatalogAccounts(accounts []Account, group *Group) []Account {
	if group == nil || group.Platform != PlatformOpenAI || (!group.RequirePrivacySet && !group.RequireOAuthOnly) {
		return accounts
	}
	eligible := make([]Account, 0, len(accounts))
	for i := range accounts {
		if accountMeetsGroupIdentityRequirements(&accounts[i], group) {
			eligible = append(eligible, accounts[i])
		}
	}
	return eligible
}

func (s *GatewayService) resolveGatewayCatalog(ctx context.Context, groupID *int64, platform string, group *Group, catalog CodexModelCatalog) RequestableModelsResult {
	if s == nil || s.accountRepo == nil {
		return RequestableModelsResult{}
	}

	baseModels := s.GetAvailableModels(ctx, groupID, platform)
	accounts, err := s.modelCatalogAccounts(ctx, groupID, platform, s.useSharedModelCatalog(ctx, platform))
	if err != nil {
		slog.Warn("failed to load accounts for requestable model resolution",
			"group_id", derefGroupID(groupID),
			"platform", platform,
			"error", err)
		fallback := requestableModelsFallback(baseModels, platform)
		if group != nil {
			// 账号加载失败时不能用平台默认清单承诺生图能力。
			visible := fallback.Models[:0]
			for _, model := range fallback.Models {
				if !IsGPTImageGenerationModel(model.ID) && !planPreviewImageModelDenied(group, model.ID) {
					visible = append(visible, model)
				}
			}
			fallback.Models = visible
		}
		fallback.HadExplicitAccountModels = len(baseModels) > 0
		return fallback
	}
	result, _ := s.resolveRequestableModelsFromSnapshot(ctx, groupID, platform, baseModels, accounts, group, catalog.observer())
	return result
}

// resolveRequestableModelsWithAccounts 使用已预取账号解析模型，供模型广场避免逐分组重复查询。
func (s *GatewayService) resolveRequestableModelsWithAccounts(
	ctx context.Context,
	groupID *int64,
	platform string,
	baseModels []string,
	accounts []Account,
) RequestableModelsResult {
	result, _ := s.resolveRequestableModelsFromSnapshot(ctx, groupID, platform, baseModels, accounts, nil, nil)
	return result
}

// resolveRequestableModelsFromSnapshot 同时返回兼容性回退目录和加载错误，购买预览只接受成功解析的目录。
func (s *GatewayService) resolveRequestableModelsFromSnapshot(
	ctx context.Context, groupID *int64, platform string, baseModels []string, accounts []Account, previewGroup *Group,
	observe func(string, *Account, string),
) (RequestableModelsResult, error) {
	accounts = filterRequestableModelAccounts(accounts, platform)
	if previewGroup != nil && previewGroup.Platform == PlatformOpenAI && (previewGroup.RequirePrivacySet || previewGroup.RequireOAuthOnly) {
		accounts = filterOpenAICatalogAccounts(accounts, previewGroup)
		// 分组缓存未按账号资格拆分，改由本次过滤后的快照生成候选，避免其他账号带入别名。
		baseModels = nil
	} else if previewGroup != nil && previewGroup.RequirePrivacySet {
		// 先筛账号再生成候选，未确认隐私的账号不能把自己的别名或默认型号带入套餐。
		eligible := make([]Account, 0, len(accounts))
		for i := range accounts {
			if accounts[i].IsPrivacySet() {
				eligible = append(eligible, accounts[i])
			}
		}
		accounts = eligible
	}
	// 账号查询成功但没有平台匹配账号时必须保持空结果；渠道读取失败不能凭空补入默认模型。
	if len(accounts) == 0 {
		return RequestableModelsResult{}, nil
	}
	currentAccountModels := configuredRequestModelsFromAccounts(accounts, platform)
	hadExplicitAccountModels := len(baseModels) > 0 || len(currentAccountModels) > 0
	// 缓存层可能暂时为空或滞后，当前查询成功时仍要纳入账号白名单模型。
	accountCandidateModels := make([]string, 0, len(baseModels)+len(currentAccountModels))
	accountCandidateModels = append(accountCandidateModels, baseModels...)
	accountCandidateModels = append(accountCandidateModels, currentAccountModels...)

	var channel *Channel
	channelPlatform := strings.TrimSpace(platform)
	var err error
	if groupID != nil && s.channelService != nil {
		channel, err = s.channelService.GetChannelForGroup(ctx, *groupID)
		if err != nil {
			slog.Warn("failed to load channel for requestable model resolution",
				"group_id", *groupID,
				"platform", platform,
				"error", err)
			fallbackModels := mergeRequestableModelCandidates(accountCandidateModels, accounts, nil, channelPlatform)
			// 账号快照有效，渠道读取失败也不能借默认目录或价格条目扩大该账号声明。
			fallback := RequestableModelsResult{HadExplicitAccountModels: hadExplicitAccountModels}
			for _, model := range fallbackModels {
				if platform == PlatformAnthropic && normalizeClaudeCodeLongContextModel(model) != model {
					continue
				}
				if resolved, ok := s.resolveRequestableModelWithObserver(ctx, groupID, nil, accounts, model, previewGroup, observe); ok {
					fallback.Models = append(fallback.Models, resolved)
				}
			}
			fallback.Restricted = len(fallback.Models) == 0
			return fallback, err
		}
		if cachedPlatform := strings.TrimSpace(s.channelService.GetGroupPlatform(ctx, *groupID)); cachedPlatform != "" {
			channelPlatform = cachedPlatform
		}
	}

	candidates := mergeRequestableModelCandidates(accountCandidateModels, accounts, channel, channelPlatform)
	result := RequestableModelsResult{
		Restricted:               channel != nil && channel.RestrictModels,
		HadExplicitAccountModels: hadExplicitAccountModels,
	}
	if len(candidates) == 0 || len(accounts) == 0 {
		result.Restricted = true
		return result, nil
	}

	result.Models = make([]RequestableModel, 0, len(candidates))
	scopes := s.anthropicWindowAccounts(accounts, platform, groupID)
	var variants []string
	for _, requestedModel := range candidates {
		if len(scopes) > 0 && normalizeClaudeCodeLongContextModel(requestedModel) != requestedModel {
			variants = append(variants, requestedModel)
			continue
		}
		if resolved, ok := s.resolveRequestableModelWithObserver(ctx, groupID, channel, accounts, requestedModel, previewGroup, observe); ok {
			result.Models = append(result.Models, resolved)
			if len(scopes) > 0 {
				variants = append(variants, requestedModel+claudeCodeLongContextModelSuffix)
			}
		}
	}
	result.Models = s.expandAnthropicWindows(ctx, groupID, channel, accounts, scopes, previewGroup, result.Models, variants)
	// 账号已明确排除全部候选时，未绑定分组的入口也不能复活平台默认型号。
	if len(result.Models) == 0 {
		result.Restricted = true
	}
	return result, nil
}

// configuredRequestModelsFromAccounts 复用 GetAvailableModels 的显式模型聚合规则。
func configuredRequestModelsFromAccounts(accounts []Account, platform string) []string {
	modelSet := make(map[string]struct{})
	hasConfiguredModels := false
	for i := range accounts {
		account := &accounts[i]
		if platform != "" && !accountMatchesModelListPlatform(account, platform) {
			continue
		}
		requestModels := account.GetConfiguredRequestModels()
		if len(requestModels) == 0 {
			continue
		}
		hasConfiguredModels = true
		for _, model := range requestModels {
			if !mixedAccountModelVisible(account, platform, model) {
				continue
			}
			modelSet[model] = struct{}{}
		}
	}
	if !hasConfiguredModels {
		return nil
	}
	models := make([]string, 0, len(modelSet))
	for model := range modelSet {
		models = append(models, model)
	}
	sort.Strings(models)
	return models
}

// listRequestableModelAccounts 保持与 GetAvailableModels 相同的账号查询边界。
func (s *GatewayService) listRequestableModelAccounts(ctx context.Context, groupID *int64) ([]Account, error) {
	if s == nil || s.accountRepo == nil {
		return nil, nil
	}
	if groupID != nil {
		return s.accountRepo.ListSchedulableByGroupID(ctx, *groupID)
	}
	return s.accountRepo.ListSchedulable(ctx)
}

func filterRequestableModelAccounts(accounts []Account, platform string) []Account {
	platform = strings.TrimSpace(platform)
	if platform == "" {
		return accounts
	}
	filtered := make([]Account, 0, len(accounts))
	for i := range accounts {
		if accountMatchesModelListPlatform(&accounts[i], platform) {
			filtered = append(filtered, accounts[i])
		}
	}
	return filtered
}

// mergeRequestableModelCandidates 按既有候选、渠道配置、账号配置和默认模型的顺序合并候选。
// 通配符只参与后续匹配，不会作为模型 ID 返回。
func mergeRequestableModelCandidates(baseModels []string, accounts []Account, channel *Channel, platform string) []string {
	if platform == PlatformTypeSafe {
		// 价格、过期缓存及私有部署映射值不能自行声明公开的结构化型号。
		return typeSafePublicModelCandidates(accounts, channel)
	}
	candidates := make([]string, 0, len(baseModels)+16)
	seen := make(map[string]struct{}, len(baseModels)+16)
	appendModels := func(models ...string) {
		for _, model := range models {
			model = strings.TrimSpace(model)
			if model == "" || strings.Contains(model, "*") {
				continue
			}
			key := strings.ToLower(model)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			candidates = append(candidates, model)
		}
	}

	appendModels(baseModels...)
	if channel != nil {
		for i := range channel.ModelPricing {
			pricing := &channel.ModelPricing[i]
			if pricing.Platform == platform && !pricing.IsModelDetailsOnly() {
				// 说明只修饰已有模型目录，不凭空增加可调用模型。
				appendModels(pricing.Models...)
			}
		}
		if mapping := channel.ModelMapping[platform]; len(mapping) > 0 {
			appendModels(sortedModelMappingSources(mapping)...)
		}
	}

	hasUnrestrictedAccount := false
	hasUnrestrictedQoderGlobal := false
	hasUnrestrictedQoderCN := false
	for i := range accounts {
		account := &accounts[i]
		for _, model := range sortedModelMappingSources(account.GetModelMapping()) {
			if mixedAccountModelVisible(account, platform, model) {
				appendModels(model)
			}
		}
		if accountHasUnrestrictedModelScope(account) {
			hasUnrestrictedAccount = true
			if platform == PlatformQoder && account.Platform == PlatformQoder {
				if site, err := qoderSiteForAccount(account); err == nil && site == qoder.SiteCN {
					hasUnrestrictedQoderCN = true
				} else {
					hasUnrestrictedQoderGlobal = true
				}
			}
		}
	}
	if hasUnrestrictedAccount {
		if platform == PlatformQoder {
			if hasUnrestrictedQoderGlobal {
				appendModels(qoder.DefaultRequestModelIDsForSite(qoder.SiteGlobal)...)
			}
			if hasUnrestrictedQoderCN {
				appendModels(qoder.DefaultRequestModelIDsForSite(qoder.SiteCN)...)
			}
		} else {
			for _, model := range defaultRequestModelIDsForPlatform(platform) {
				for i := range accounts {
					if accountHasUnrestrictedModelScope(&accounts[i]) && (channel != nil || accountDeclaresCatalogModel(&accounts[i], model)) {
						appendModels(model)
						break
					}
				}
			}
		}
	}
	if channel == nil {
		// 没有渠道映射时可直接过滤陈旧缓存候选；有渠道时必须等实际 C 型号解析后再判断。
		filtered := make([]string, 0, len(candidates))
		for _, model := range candidates {
			for i := range accounts {
				if accountDeclaresCatalogModel(&accounts[i], model) {
					filtered = append(filtered, model)
					break
				}
			}
		}
		return filtered
	}
	return candidates
}

func sortedModelMappingSources(mapping map[string]string) []string {
	if len(mapping) == 0 {
		return nil
	}
	models := make([]string, 0, len(mapping))
	for model := range mapping {
		models = append(models, model)
	}
	sort.Slice(models, func(i, j int) bool {
		left := strings.ToLower(models[i])
		right := strings.ToLower(models[j])
		if left != right {
			return left < right
		}
		return models[i] < models[j]
	})
	return models
}

func accountHasUnrestrictedModelScope(account *Account) bool {
	if account == nil {
		return false
	}
	mapping := account.GetModelMapping()
	whitelist, _ := account.finalModelWhitelist(mapping)
	if len(whitelist) > 0 {
		return false
	}
	// Antigravity 仍以映射命中表示平台能力，存在映射时不能视作支持全部默认模型。
	return account.Platform != PlatformAntigravity || len(mapping) == 0
}

func requestableModelsFallback(models []string, platform string) RequestableModelsResult {
	if platform == PlatformTypeSafe {
		// 调度数据暂不可读时不能把缓存中的私有映射目标当成公开型号。
		return RequestableModelsResult{Restricted: true}
	}
	// OpenAI 非 nil 空目录是账号过滤的权威结果，区别于未知目录的默认回退。
	if len(models) == 0 && !(platform == PlatformOpenAI && models != nil) {
		models = defaultRequestModelIDsForPlatform(platform)
	}
	result := RequestableModelsResult{
		Models:     make([]RequestableModel, 0, len(models)),
		Restricted: platform == PlatformOpenAI && models != nil && len(models) == 0,
	}
	seen := make(map[string]struct{}, len(models))
	for _, model := range models {
		model = strings.TrimSpace(model)
		if model == "" || strings.Contains(model, "*") || (platform == PlatformAnthropic && normalizeClaudeCodeLongContextModel(model) != model) {
			continue
		}
		key := strings.ToLower(model)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		result.Models = append(result.Models, RequestableModel{ID: model, PricingModel: model})
	}
	return result
}

func (s *GatewayService) resolveRequestableModel(
	ctx context.Context,
	groupID *int64,
	channel *Channel,
	accounts []Account,
	requestedModel string,
	previewGroup *Group,
) (RequestableModel, bool) {
	return s.resolveRequestableModelWithObserver(ctx, groupID, channel, accounts, requestedModel, previewGroup, nil)
}

// 广场只观察所有准入过滤后的实际映射目标，不能用定价型号反推账号能力。
func (s *GatewayService) resolveRequestableModelWithObserver(
	ctx context.Context, groupID *int64, channel *Channel, accounts []Account, requestedModel string, previewGroup *Group,
	observe func(string, *Account, string),
) (RequestableModel, bool) {
	channelMappedModel := requestedModel
	channelMapped := false
	billingSource := BillingModelSourceRequested
	if groupID != nil && channel != nil && s.channelService != nil {
		mapping := s.channelService.ResolveChannelMapping(ctx, *groupID, requestedModel)
		channelMapped = mapping.Mapped
		if mapped := strings.TrimSpace(mapping.MappedModel); mapped != "" {
			channelMappedModel = mapped
		}
		billingSource = mapping.BillingModelSource
		if billingSource == "" {
			billingSource = BillingModelSourceChannelMapped
		}
	}

	// Gemini 在入站时也检查原始型号；其余图片入口用渠道改写后的路由型号判断。
	if GeminiImageGenerationDenied(previewGroup, nil, requestedModel) || planPreviewImageModelDenied(previewGroup, channelMappedModel) {
		return RequestableModel{}, false
	}
	if channel != nil && channel.RestrictModels && billingSource != BillingModelSourceUpstream {
		pricingModel := billingModelForRestriction(billingSource, requestedModel, channelMappedModel)
		if s.requestableModelRestricted(ctx, groupID, pricingModel) {
			return RequestableModel{}, false
		}
	}

	upstreamModels := make([]string, 0, len(accounts))
	for i := range accounts {
		account := &accounts[i]
		if account.IsTypeSafe() {
			if !typeSafeDeclaration(channel, requestedModel).accepts(account) {
				continue
			}
		} else if !accountDeclaresChannelCatalogModel(account, channelMappedModel, channelMapped) {
			continue
		}
		if !s.isRoutingModelSupportedByAccountWithContext(ctx, account, channelMappedModel) {
			continue
		}
		for _, upstreamModel := range s.resolveAccountUpstreamModelsForListing(ctx, account, channelMappedModel) {
			// 同一别名可能在其他账号映射为文本模型，仅排除当前不可用的图片路径。
			if planPreviewImageModelDenied(previewGroup, upstreamModel) || codexImageTargetMismatch(account, requestedModel, upstreamModel) {
				continue
			}
			// 渠道和账号映射均完成后过滤，不按客户端别名误伤有效替代型号。
			if IsRetiredOpenAISubscriptionModel(account, upstreamModel) {
				continue
			}
			if channel != nil && channel.RestrictModels && billingSource == BillingModelSourceUpstream &&
				s.requestableModelRestricted(ctx, groupID, upstreamModel) {
				continue
			}
			if account.IsTypeSafe() {
				// 与真实结算使用同一公开价目；先完成上面的渠道、账号准入检查。
				return RequestableModel{ID: requestedModel, PricingModel: requestedModel}, true
			}
			if observe != nil {
				observe(requestedModel, account, upstreamModel)
			}
			upstreamModels = append(upstreamModels, upstreamModel)
		}
	}
	if len(upstreamModels) == 0 {
		return RequestableModel{}, false
	}

	resolved := RequestableModel{ID: requestedModel}
	switch billingSource {
	case BillingModelSourceRequested:
		resolved.PricingModel = requestedModel
	case BillingModelSourceUpstream:
		resolved.PricingModel, resolved.PricingAmbiguous = uniquePricingModel(upstreamModels)
	default:
		resolved.PricingModel = channelMappedModel
	}
	return resolved, true
}

// planPreviewImageModelDenied 使用对应平台的专用图片型号规则。可选生图工具不影响文本模型本身。
func planPreviewImageModelDenied(group *Group, model string) bool {
	if GroupAllowsImageGeneration(group) {
		return false
	}
	switch group.Platform {
	case PlatformOpenAI:
		return isOpenAIImageGenerationModel(model) || isAPIKeyOnlyImagesModel(model)
	case PlatformGrok:
		return isGrokImageGenerationModel(model)
	default:
		return GeminiImageGenerationDenied(group, nil, model)
	}
}

// resolveAccountUpstreamModelsForListing 返回静态模型列表可能产生的最终上游模型。
// Antigravity thinking 由请求体决定，因此需要同时纳入普通版和 thinking 版。
func (s *GatewayService) resolveAccountUpstreamModelsForListing(ctx context.Context, account *Account, requestedModel string) []string {
	models := make([]string, 0, 2)
	seen := make(map[string]struct{}, 2)
	appendModel := func(model string) {
		model = strings.TrimSpace(model)
		if model == "" {
			return
		}
		key := strings.ToLower(model)
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		models = append(models, model)
	}

	if account != nil && account.Platform == PlatformAntigravity {
		plainCtx := WithThinkingEnabled(ctx, false, false)
		if account.modelRateLimitAllowsScheduling(plainCtx, requestedModel) &&
			s.isRoutingModelSupportedByAccountWithContext(plainCtx, account, requestedModel) {
			appendModel(resolveAccountUpstreamModel(plainCtx, account, requestedModel))
		}
		thinkingCtx := WithThinkingEnabled(ctx, true, false)
		if account.modelRateLimitAllowsScheduling(thinkingCtx, requestedModel) &&
			s.isRoutingModelSupportedByAccountWithContext(thinkingCtx, account, requestedModel) {
			appendModel(resolveAccountUpstreamModel(thinkingCtx, account, requestedModel))
		}
		return models
	}
	if account == nil || !account.modelRateLimitAllowsScheduling(ctx, requestedModel) {
		return models
	}
	appendModel(resolveAccountUpstreamModel(ctx, account, requestedModel))
	return models
}

func (s *GatewayService) requestableModelRestricted(ctx context.Context, groupID *int64, pricingModel string) bool {
	if groupID == nil || s == nil || s.channelService == nil {
		return false
	}
	pricingModel = strings.TrimSpace(pricingModel)
	if pricingModel == "" || !s.channelService.IsModelRestricted(ctx, *groupID, pricingModel) {
		return false
	}
	return true
}

func uniquePricingModel(models []string) (string, bool) {
	var selected string
	selectedKey := ""
	for _, model := range models {
		model = strings.TrimSpace(model)
		if model == "" {
			continue
		}
		key := strings.ToLower(model)
		if selectedKey == "" {
			selected = model
			selectedKey = key
			continue
		}
		if key != selectedKey {
			return "", true
		}
	}
	return selected, false
}

// RequestableModelIDs 返回保持解析顺序的客户端模型 ID。
func RequestableModelIDs(models []RequestableModel) []string {
	ids := make([]string, 0, len(models))
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	return ids
}

// mixedAccountModelVisible 只限制 Gemini 混合账号的目录，避免混入 Claude 模型；原生账号别名不受影响。
func mixedAccountModelVisible(account *Account, platform, model string) bool {
	return platform != PlatformGemini || account.Platform != PlatformAntigravity || strings.HasPrefix(strings.ToLower(strings.TrimPrefix(model, "models/")), "gemini-")
}
