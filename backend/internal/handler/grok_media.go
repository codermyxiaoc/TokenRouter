package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/pkg/ctxkey"
	pkghttputil "github.com/TokenFlux/TokenRouter/internal/pkg/httputil"
	"github.com/TokenFlux/TokenRouter/internal/pkg/ip"
	"github.com/TokenFlux/TokenRouter/internal/pkg/logger"
	middleware2 "github.com/TokenFlux/TokenRouter/internal/server/middleware"
	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// GrokImages 通过 Grok 分组处理 xAI 图片生成和编辑。
func (h *OpenAIGatewayHandler) GrokImages(c *gin.Context) {
	ctx, cancel := service.WithImageAttemptPolicy(c.Request.Context(), service.DefaultPublicImageAttemptTimeout)
	defer cancel()
	c.Request = c.Request.WithContext(ctx)
	endpoint := service.GrokMediaEndpointImagesGenerations
	if strings.Contains(c.Request.URL.Path, "/images/edits") {
		endpoint = service.GrokMediaEndpointImagesEdits
	}
	h.handleGrokMedia(c, endpoint, "")
}

// GrokVideoGeneration 通过 Grok 分组处理 xAI 视频生成。
func (h *OpenAIGatewayHandler) GrokVideoGeneration(c *gin.Context) {
	h.handleGrokMedia(c, service.GrokMediaEndpointVideosGenerations, "")
}

// GrokVideoEdit 通过 Grok 分组处理 xAI 异步视频编辑。
func (h *OpenAIGatewayHandler) GrokVideoEdit(c *gin.Context) {
	h.handleGrokMedia(c, service.GrokMediaEndpointVideosEdits, "")
}

// GrokVideoExtension 通过 Grok 分组处理 xAI 异步视频扩展。
func (h *OpenAIGatewayHandler) GrokVideoExtension(c *gin.Context) {
	h.handleGrokMedia(c, service.GrokMediaEndpointVideosExtensions, "")
}

// GrokVideoStatus 通过 Grok 分组查询 xAI 视频状态。
func (h *OpenAIGatewayHandler) GrokVideoStatus(c *gin.Context) {
	h.handleGrokMedia(c, service.GrokMediaEndpointVideoStatus, c.Param("request_id"))
}

// GrokVideoContent 通过任务绑定的上游账号代理可下载的视频内容。
func (h *OpenAIGatewayHandler) GrokVideoContent(c *gin.Context) {
	h.handleGrokMedia(c, service.GrokMediaEndpointVideoContent, c.Param("request_id"))
}

// CreativeGrokVideoTask 只返回原持久任务，私有桥不启动第二个轮询或扣费流程。
func (h *OpenAIGatewayHandler) CreativeGrokVideoTask(ctx context.Context, userID, keyID int64, id string) (*service.LegacyVideoTask, error) {
	if h == nil || h.gatewayService == nil {
		return nil, service.ErrCanvasUnavailable
	}
	return h.gatewayService.CreativeGrokVideoTask(ctx, userID, keyID, id)
}

// SetMediaTaskObserver 在装配时注入列表投影存储，不改变视频网关的查询与结算流程。
func (h *OpenAIGatewayHandler) SetMediaTaskObserver(observer service.MediaTaskObserver) {
	h.mediaTaskObserver = observer
}

// observeVideoTask 记录经过既有任务归属校验后的安全元数据；存储故障不能改写上游响应。
func (h *OpenAIGatewayHandler) observeVideoTask(c *gin.Context, endpoint service.GrokMediaEndpoint, requestID string, key *service.APIKey, _ int64, account *service.Account, result *service.OpenAIForwardResult, createdAt string, requestModel string) {
	if h.mediaTaskObserver == nil || result == nil || result.MediaTaskObservation == nil || key == nil || account == nil {
		return
	}
	observation := *result.MediaTaskObservation
	observation.TaskID = firstNonEmptyString(requestID, result.ResponseID)
	if endpoint.IsSeedance() {
		observation.TaskID = strings.TrimPrefix(observation.TaskID, "seedance:")
	}
	if observation.TaskID == "" {
		return
	}
	// 列表归属沿用使用记录中的 Key 成员；团队付款人只参与原任务鉴权与结算。
	observation.UserID, observation.APIKeyID = key.UserID, key.ID
	if key.GroupID != nil {
		id := *key.GroupID
		observation.GroupID = &id
	}
	accountID := account.ID
	observation.AccountID = &accountID
	if isGrokVideoCreateEndpoint(endpoint) {
		observation.Model = clientRequestedModel(c, requestModel)
		observation.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
		if observation.CreatedAt.IsZero() {
			observation.CreatedAt = time.Now().UTC()
		}
		expiresAt := observation.CreatedAt.Add(24 * time.Hour)
		observation.ExpiresAt = &expiresAt
	}
	// 只有已有可计费用量的完成观测关联账单 ID，完成状态本身不代表已成功扣费。
	if result.VideoCount > 0 || (endpoint.IsSeedance() && result.Usage.OutputTokens > 0) {
		billingID := observation.TaskID
		if endpoint.IsSeedance() {
			billingID = service.SeedanceTaskKey(billingID)
		}
		observation.RequestID = service.StableGrokVideoBillingRequestID(billingID)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 2*time.Second)
	defer cancel()
	if err := h.mediaTaskObserver.ObserveMediaTask(ctx, observation); err != nil {
		logger.L().Warn("media_task.observation_failed", zap.String("source", observation.Source), zap.String("task_id", observation.TaskID), zap.Error(err))
	}
	// 缓存是独立的尽力写入，共享观测预算，不改变上游响应、原有扣费或并发释放。
	if observer, ok := h.mediaTaskObserver.(service.MediaTaskVideoPreviewObserver); ok && result.MediaTaskVideoPreview != nil {
		if err := observer.ObserveMediaTaskVideoPreview(ctx, observation, result.MediaTaskVideoPreview); err != nil {
			logger.L().Warn("media_task.preview_cache_failed", zap.String("source", observation.Source), zap.String("task_id", observation.TaskID))
		}
	}
}

func (h *OpenAIGatewayHandler) handleGrokMedia(c *gin.Context, endpoint service.GrokMediaEndpoint, requestID string) {
	platform := service.PlatformGrok
	noAccountCode, noAccountMessage := "grok_media_no_eligible_account", "No eligible Grok media accounts"
	if endpoint.IsSeedance() {
		platform = service.PlatformOpenAI
		noAccountCode, noAccountMessage = "seedance_no_eligible_account", "No eligible Seedance accounts"
	}
	streamStarted := false
	defer h.recoverResponsesPanic(c, &streamStarted)

	requestStart := time.Now()
	apiKey, ok := middleware2.GetAPIKeyFromContext(c)
	if !ok {
		h.errorResponse(c, http.StatusUnauthorized, "authentication_error", "Invalid API key")
		return
	}
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		h.errorResponse(c, http.StatusInternalServerError, "api_error", "User context not found")
		return
	}

	reqLog := requestLogger(
		c,
		"handler.openai_gateway.grok_media",
		zap.Int64("user_id", subject.UserID),
		zap.Int64("api_key_id", apiKey.ID),
		zap.Any("group_id", apiKey.GroupID),
		zap.String("endpoint", string(endpoint)),
	)
	if !h.ensureResponsesDependencies(c, reqLog) {
		return
	}

	var body []byte
	var err error
	if endpoint.RequiresRequestBody() {
		body, err = pkghttputil.ReadRequestBodyWithPrealloc(c.Request)
		if err != nil {
			if maxErr, ok := extractMaxBytesError(err); ok {
				h.errorResponse(c, http.StatusRequestEntityTooLarge, "invalid_request_error", buildBodyTooLargeMessage(maxErr.Limit))
				return
			}
			h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Failed to read request body")
			return
		}
		if len(body) == 0 {
			h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Request body is empty")
			return
		}
	}

	contentType := c.GetHeader("Content-Type")
	requestInfo := service.ParseGrokMediaRequest(contentType, body)
	if endpoint == service.GrokMediaEndpointImagesEdits {
		if err := requestInfo.ValidateEditSourceCount(); err != nil {
			h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
	}
	if endpoint == service.SeedanceEndpointDelete && h.gatewayService.HasLegacyVideoRecovery() {
		// 删除只发送一次，成功响应须等原任务删除事实写入后再提交。
		service.DeferSeedanceResponse(c)
	}
	if isGrokVideoCreateEndpoint(endpoint) && h.gatewayService.HasLegacyVideoRecovery() {
		if err := h.gatewayService.CheckLegacyVideoStorage(c.Request.Context()); err != nil {
			h.errorResponse(c, http.StatusServiceUnavailable, "task_storage_unavailable", "Task storage is temporarily unavailable")
			return
		}
		// 成功响应先缓存，持久化原任务归属与资金快照后再返回客户端。
		service.DeferSeedanceResponse(c)
	}

	if endpoint == service.SeedanceEndpointCreate {
		requestInfo, err = service.ParseSeedanceRequest(body)
		if err != nil {
			h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
	}
	requestModel := requestInfo.Model
	routingModel := service.NormalizeGrokMediaModelForEndpoint(endpoint, requestModel, requestInfo.HasInputImage())
	if endpoint.IsGenerationRequest() && strings.TrimSpace(requestModel) == "" {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}
	if endpoint.IsVideoLookupRequest() && strings.TrimSpace(requestID) == "" {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "request_id is required")
		return
	}

	reqLog = reqLog.With(zap.String("model", requestModel))
	setOpsRequestContext(c, requestModel, false)
	setOpsEndpointContext(c, "", int16(service.RequestTypeSync))
	boundLookupAccountID := int64(0)
	compositeIdentityLookup := endpoint.IsVideoLookupRequest() && (apiKey.IsComposite || apiKey.SmartRouting) && apiKey.GroupID == nil
	if compositeIdentityLookup {
		apiKey, boundLookupAccountID, err = h.resolveCompositeMediaVideoAPIKey(
			c.Request.Context(), apiKey, requestID, subject.UserID, platform,
		)
		if err != nil || apiKey == nil || boundLookupAccountID <= 0 {
			reqLog.Info("grok_media.video_lookup_owner_binding_missing", zap.Error(err))
			h.errorResponse(c, http.StatusNotFound, "not_found_error", "Video request not found")
			return
		}
		// 查询请求没有模型，依据创建任务时保存的分组缓存恢复精确路由上下文。
		c.Set(string(middleware2.ContextKeyAPIKey), apiKey)
		middleware2.SetOpsFallbackAPIKey(c, apiKey)
		requestCtx := context.WithValue(c.Request.Context(), ctxkey.Group, apiKey.Group)
		c.Request = c.Request.WithContext(requestCtx)
		reqLog = reqLog.With(zap.Any("resolved_group_id", apiKey.GroupID))
	}

	var pendingModeration *service.ContentModerationAccountCheck
	if endpoint.IsGenerationRequest() {
		if !service.GroupAllowsImageGeneration(apiKey.Group) {
			h.errorResponse(c, http.StatusForbidden, "permission_error", service.ImageGenerationPermissionMessage())
			return
		}
		if moderationBody := requestInfo.ModerationBody(); len(moderationBody) > 0 {
			var decision *service.ContentModerationDecision
			pendingModeration, decision = prepareContentModeration(c, reqLog, h.contentModerationService, apiKey, subject, service.ContentModerationProtocolOpenAIImages, requestModel, moderationBody)
			if decision != nil && decision.Blocked {
				h.errorResponse(c, contentModerationStatus(decision), contentModerationErrorCode(decision), decision.Message)
				return
			}
		}
		imageReleaseFunc, acquired := h.acquireImageGenerationSlot(c, streamStarted)
		if !acquired {
			return
		}
		if imageReleaseFunc != nil {
			defer imageReleaseFunc()
		}
	}
	if endpoint == service.SeedanceEndpointCreate {
		if err := h.gatewayService.CheckSeedanceTaskStorage(c.Request.Context()); err != nil {
			reqLog.Error("seedance.task_storage_unavailable", zap.Error(err))
			h.errorResponse(c, http.StatusServiceUnavailable, "seedance_task_storage_unavailable", "Task storage is temporarily unavailable")
			return
		}
	}

	if h.errorPassthroughService != nil {
		service.BindErrorPassthroughService(c, h.errorPassthroughService)
	}

	subscription, _ := middleware2.GetSubscriptionFromContext(c)
	service.SetOpsLatencyMs(c, service.OpsAuthLatencyMsKey, time.Since(requestStart).Milliseconds())

	userReleaseFunc, acquired := h.acquireResponsesUserSlot(c, subject.UserID, subject.Concurrency, false, &streamStarted, reqLog)
	if !acquired {
		return
	}
	if userReleaseFunc != nil {
		defer userReleaseFunc()
	}

	// 已有任务查询只恢复归属和结算，不因创建后的余额变化阻断状态读取。
	skipBilling := compositeIdentityLookup || (endpoint.IsSeedance() && endpoint.IsVideoLookupRequest()) ||
		(endpoint.IsVideoLookupRequest() && service.IsCreativeGrokVideoRead(c.Request.Context(), apiKey, requestID))
	if !skipBilling {
		if err := h.billingCacheService.CheckBillingEligibility(c.Request.Context(), apiKey.User, apiKey, apiKey.Group, subscription, service.QuotaPlatform(c.Request.Context(), apiKey)); err != nil {
			reqLog.Info("grok_media.billing_eligibility_check_failed", zap.Error(err))
			status, code, message, retryAfter := billingErrorDetails(err)
			if retryAfter > 0 {
				c.Header("Retry-After", strconv.Itoa(retryAfter))
			}
			h.errorResponse(c, status, code, message)
			return
		}
	}

	sessionSeed := body
	if len(sessionSeed) == 0 && strings.TrimSpace(requestID) != "" {
		sessionSeed = []byte(requestID)
	}
	sessionHash := h.gatewayService.GenerateExplicitSessionHash(c, sessionSeed)
	if endpoint.IsVideoLookupRequest() {
		sessionHash = service.GrokMediaVideoRequestSessionHash(requestID, subject.UserID, apiKey.ID)
		if boundLookupAccountID <= 0 {
			boundLookupAccountID, err = h.gatewayService.ResolveGrokMediaVideoRequestAccount(
				c.Request.Context(), apiKey.GroupID, requestID, subject.UserID, apiKey.ID,
			)
			if err != nil || boundLookupAccountID <= 0 {
				reqLog.Info("grok_media.video_lookup_owner_binding_missing", zap.Error(err))
				h.errorResponse(c, http.StatusNotFound, "not_found_error", "Video request not found")
				return
			}
		}
	}
	requestCtx := c.Request.Context()
	channelMapping, _ := h.gatewayService.ResolveChannelMappingAndRestrict(requestCtx, apiKey.GroupID, routingModel)
	forwardBody, forwardContentType, err := applyGrokMediaChannelMapping(body, contentType, channelMapping)
	if err != nil {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Failed to rewrite request model")
		return
	}
	imageBilling := &asyncImageBillingState{gateway: h.gatewayService}
	defer imageBilling.finish(c, reqLog)
	failedAccountIDs := make(map[int64]struct{})
	var shortestImageCooldown time.Duration
	sameAccountRetryCount := make(map[int64]int)
	var lastFailoverErr *service.UpstreamFailoverError
	var oauth429FailoverState service.OpenAIOAuth429FailoverState
	mediaEligibilityRejected := false
	switchCount := 0
	videoCreateStartedAt := ""
	if isGrokVideoCreateEndpoint(endpoint) {
		videoCreateStartedAt = service.GrokVideoPendingCreatedAtNow()
	}
	maxAccountSwitches := h.maxAccountSwitches
	if maxAccountSwitches <= 0 {
		maxAccountSwitches = 3
	}
	// 方舟原生入口允许内部换号，但最终失败仍保留最后一个上游的状态与正文。
	finishMediaFailover := func(failure *service.UpstreamFailoverError, started bool) {
		if endpoint == service.SeedanceEndpointCreate && !started && h.gatewayService.CommitSeedanceFailoverResponse(c, failure) {
			return
		}
		h.handleFailoverExhausted(c, failure, started)
	}
	routingStart := time.Now()
	requiredCapability := grokMediaRequiredCapability(endpoint)
	// 调度器可能已占用并发槽，所有后续拒绝、换号和取消路径都必须接管释放。
	var accountReleaseFunc func()
	releaseAccount := func() {
		if accountReleaseFunc != nil {
			accountReleaseFunc()
			accountReleaseFunc = nil
		}
	}
	defer releaseAccount()

	for {
		releaseAccount()
		if imageAttemptDeadlineExceeded(c, requestCtx) || failoverClientGone(c) {
			return
		}
		var selection *service.AccountSelectionResult
		var scheduleDecision service.OpenAIAccountScheduleDecision
		if boundLookupAccountID > 0 {
			selection, scheduleDecision, err = h.gatewayService.SelectMediaVideoRequestAccount(
				requestCtx, apiKey.GroupID, sessionHash, boundLookupAccountID, routingModel, platform,
			)
		} else {
			selection, scheduleDecision, err = h.gatewayService.SelectAccountWithSchedulerForCapability(
				requestCtx, apiKey.GroupID, "", sessionHash, routingModel, failedAccountIDs,
				service.OpenAIUpstreamTransportHTTPSSE, requiredCapability, false, false, platform,
			)
		}
		if selection != nil && selection.Acquired {
			selection.ReleaseFunc = wrapReleaseOnDone(requestCtx, selection.ReleaseFunc)
			accountReleaseFunc = selection.ReleaseFunc
		}
		if err != nil {
			if imageAttemptDeadlineExceeded(c, requestCtx) || failoverClientGone(c) {
				reqLog.Info("grok_media.account_select_aborted_client_disconnected", zap.Error(err))
				return
			}
			if shortestImageCooldown > 0 && errors.Is(err, service.ErrNoAvailableAccounts) {
				service.MarkImageAttemptGroupUnsent(requestCtx)
				c.Header("Retry-After", strconv.Itoa(max(1, int((shortestImageCooldown+time.Second-1)/time.Second))))
				h.errorResponse(c, http.StatusServiceUnavailable, "image_models_cooling_down", "Compatible image accounts are temporarily cooling down")
				return
			}
			if boundLookupAccountID > 0 && errors.Is(err, service.ErrNoAvailableAccounts) {
				h.errorResponse(c, http.StatusNotFound, "not_found_error", "Video request not found")
				return
			}
			reqLog.Warn("grok_media.account_select_failed",
				zap.Error(err),
				zap.Int("excluded_account_count", len(failedAccountIDs)),
			)
			if endpoint.IsGenerationRequest() && errors.Is(err, service.ErrNoAvailableAccounts) &&
				(len(failedAccountIDs) == 0 || (mediaEligibilityRejected && lastFailoverErr == nil)) {
				markOpsRoutingCapacityLimitedIfNoAvailable(c, err)
				h.errorResponse(c, http.StatusServiceUnavailable, noAccountCode, noAccountMessage)
				return
			}
			if len(failedAccountIDs) == 0 {
				cls := classifyNoAccountErrorFromGin(c, h.gatewayService, apiKey, requestModel, routingModel, platform)
				if !cls.ModelNotFound {
					markOpsRoutingCapacityLimitedIfNoAvailable(c, err)
				}
				h.errorResponse(c, cls.Status, cls.ErrType, cls.Message)
				return
			}
			if lastFailoverErr != nil {
				finishMediaFailover(lastFailoverErr, false)
			} else {
				h.errorResponse(c, http.StatusBadGateway, "api_error", "Upstream request failed")
			}
			return
		}
		if selection == nil || selection.Account == nil {
			if endpoint.IsGenerationRequest() {
				markOpsRoutingCapacityLimited(c)
				h.errorResponse(c, http.StatusServiceUnavailable, noAccountCode, noAccountMessage)
				return
			}
			cls := classifyNoAccountErrorFromGin(c, h.gatewayService, apiKey, requestModel, routingModel, platform)
			if !cls.ModelNotFound {
				markOpsRoutingCapacityLimited(c)
			}
			h.errorResponse(c, cls.Status, cls.ErrType, cls.Message)
			return
		}
		if imageAttemptDeadlineExceeded(c, requestCtx) || failoverClientGone(c) {
			return
		}
		if boundLookupAccountID > 0 && selection.Account.ID != boundLookupAccountID {
			reqLog.Warn("grok_media.video_lookup_bound_account_unavailable",
				zap.Int64("bound_account_id", boundLookupAccountID),
				zap.Int64("selected_account_id", selection.Account.ID),
			)
			h.errorResponse(c, http.StatusNotFound, "not_found_error", "Video request not found")
			return
		}

		reqLog.Debug("grok_media.account_schedule_decision",
			zap.String("layer", scheduleDecision.Layer),
			zap.Bool("sticky_session_hit", scheduleDecision.StickySessionHit),
			zap.Int("candidate_count", scheduleDecision.CandidateCount),
			zap.Int("top_k", scheduleDecision.TopK),
			zap.Int64("latency_ms", scheduleDecision.LatencyMs),
			zap.Float64("load_skew", scheduleDecision.LoadSkew),
		)

		account := selection.Account
		finalImageModel, imageOperation := "", "generate"
		if endpoint == service.GrokMediaEndpointImagesEdits {
			imageOperation = "edit"
		}
		if service.ImageAttemptHasPolicy(requestCtx) {
			mappedModel := routingModel
			if channelMapping.MappedModel != "" {
				mappedModel = channelMapping.MappedModel
			}
			finalImageModel = service.ImageAttemptAccountModel(requestCtx, account, mappedModel)
			if cooldown := h.gatewayService.ImageModelCooldownRemaining(requestCtx, account.ID, finalImageModel, imageOperation); cooldown > 0 {
				if shortestImageCooldown == 0 || cooldown < shortestImageCooldown {
					shortestImageCooldown = cooldown
				}
				releaseAccount()
				failedAccountIDs[account.ID] = struct{}{}
				continue
			}
		}
		if endpoint.IsGenerationRequest() && !endpoint.IsSeedance() {
			eligible, eligibilityReason, eligibilityErr := h.ensureGrokMediaAccountEligibility(requestCtx, account)
			if !eligible {
				releaseAccount()
				mediaEligibilityRejected = true
				failedAccountIDs[account.ID] = struct{}{}
				reqLog.Warn("grok_media.account_eligibility_rejected",
					zap.Int64("account_id", account.ID),
					zap.String("reason", eligibilityReason),
					zap.Bool("probe_failed", eligibilityErr != nil),
				)
				if switchCount >= maxAccountSwitches {
					markOpsRoutingCapacityLimited(c)
					h.errorResponse(c, http.StatusServiceUnavailable, "grok_media_no_eligible_account", "No eligible Grok media accounts")
					return
				}
				switchCount++
				continue
			}
		}
		if imageAttemptDeadlineExceeded(c, requestCtx) || failoverClientGone(c) {
			return
		}
		sessionHash = ensureOpenAIPoolModeSessionHash(sessionHash, account)
		setOpsSelectedAccount(c, account.ID, account.Platform)

		admissionSessionHash := sessionHash
		if boundLookupAccountID > 0 {
			// 查询已存在视频时，等待槽位不能以文字会话的 TTL 覆盖任务绑定。
			admissionSessionHash = ""
		}
		var accountAcquired bool
		accountReleaseFunc, accountAcquired = h.acquireResponsesAccountSlot(c, apiKey.GroupID, admissionSessionHash, selection, false, &streamStarted, reqLog)
		if !accountAcquired {
			return
		}

		if decision := selectedAccountBlock(c, pendingModeration, account.ID, nil); decision != nil {
			h.errorResponse(c, contentModerationStatus(decision), contentModerationErrorCode(decision), decision.Message)
			return
		}

		if endpoint == service.GrokMediaEndpointImagesGenerations || endpoint == service.GrokMediaEndpointImagesEdits {
			// 视频与查询保持既有账务路径，只有异步固定价图片会返回非空预占。
			if err := imageBilling.prepare(requestCtx, apiKey, account, subscription, requestModel, requestInfo.N, requestInfo.SizeTier, channelMapping); err != nil {
				releaseAccount()
				status, code, message, retryAfter := billingErrorDetails(err)
				if retryAfter > 0 {
					c.Header("Retry-After", strconv.Itoa(retryAfter))
				}
				h.errorResponse(c, status, code, message)
				return
			}
		}

		service.SetOpsLatencyMs(c, service.OpsRoutingLatencyMsKey, time.Since(routingStart).Milliseconds())
		forwardStart := time.Now()
		writerSizeBeforeForward := c.Writer.Size()
		result, err := func() (*service.OpenAIForwardResult, error) {
			defer releaseAccount()
			if endpoint.IsSeedance() {
				return h.gatewayService.ForwardSeedance(requestCtx, c, account, endpoint, requestID, forwardBody)
			}
			imageBilling.startForward(c)
			return h.gatewayService.ForwardGrokMedia(requestCtx, c, account, endpoint, requestID, forwardBody, forwardContentType)
		}()
		if err != nil && endpoint == service.GrokMediaEndpointVideoContent {
			service.MarkCreativeGrokVideoContentError(requestCtx)
		}

		forwardDurationMs := time.Since(forwardStart).Milliseconds()
		upstreamLatencyMs, _ := getContextInt64(c, service.OpsUpstreamLatencyMsKey)
		responseLatencyMs := forwardDurationMs
		if upstreamLatencyMs > 0 && forwardDurationMs > upstreamLatencyMs {
			responseLatencyMs = forwardDurationMs - upstreamLatencyMs
		}
		service.SetOpsLatencyMs(c, service.OpsResponseLatencyMsKey, responseLatencyMs)

		if err != nil {
			imageBilling.forwardFailed(c, err)
		}
		if err != nil && (result == nil || result.ImageCount <= 0) {
			if service.ImageAttemptHasPolicy(requestCtx) {
				if h.retryImageOnDifferentAccount(c, requestCtx, account, finalImageModel, imageOperation, err, writerSizeBeforeForward) {
					failedAccountIDs[account.ID] = struct{}{}
					h.gatewayService.RecordOpenAIAccountSwitchForSelection(selection)
					if !errors.As(err, &lastFailoverErr) {
						lastFailoverErr = &service.UpstreamFailoverError{StatusCode: http.StatusBadGateway}
					}
					continue
				}
				return
			}
			if imageBilling.reservation != nil && imageBilling.uncertain {
				// 传输中断不能证明上游未生成，保留预占并停止切号，避免重复生成。
				if !service.IsResponseCommitted(c) && c.Writer.Size() == writerSizeBeforeForward {
					h.errorResponse(c, http.StatusBadGateway, "upstream_error", "Image generation outcome is unknown")
				}
				reqLog.Warn("grok_media.image_billing_reconciliation_required", zap.Error(err))
				return
			}
			var failoverErr *service.UpstreamFailoverError
			if errors.As(err, &failoverErr) {
				if imageAttemptDeadlineExceeded(c, requestCtx) || failoverClientGone(c) {
					reqLog.Info("grok_media.failover_aborted_client_disconnected",
						zap.Int64("account_id", account.ID),
						zap.Int("upstream_status", failoverErr.StatusCode),
					)
					return
				}
				if failoverErr.ShouldReportAccountScheduleFailure() {
					h.gatewayService.ReportOpenAIAccountScheduleResult(account, grokMediaScheduleModel(account, routingModel, nil), false, nil)
				}
				if c.Writer.Size() != writerSizeBeforeForward {
					finishMediaFailover(failoverErr, true)
					return
				}
				if !failoverErr.ShouldRetryNextAccount() {
					finishMediaFailover(failoverErr, false)
					return
				}
				if endpoint.IsVideoLookupRequest() {
					finishMediaFailover(failoverErr, false)
					return
				}
				if failoverErr.RetryableOnSameAccount {
					retryLimit := effectiveSameAccountRetryLimit(failoverErr, account)
					if sameAccountRetryAllowed(failoverErr, sameAccountRetryCount[account.ID], retryLimit) {
						sameAccountRetryCount[account.ID]++
						retryDelay := sameAccountRetryDelayFor(failoverErr, sameAccountRetryCount[account.ID])
						reqLog.Warn("grok_media.pool_mode_same_account_retry",
							zap.Int64("account_id", account.ID),
							zap.Int("upstream_status", failoverErr.StatusCode),
							zap.Int("retry_limit", sameAccountRetryLogLimit(failoverErr, retryLimit)),
							zap.Int("retry_count", sameAccountRetryCount[account.ID]),
							zap.Duration("retry_delay", retryDelay),
							zap.Duration("retry_budget_remaining", sameAccountRetryBudgetRemaining(failoverErr)),
						)
						select {
						case <-requestCtx.Done():
							return
						case <-time.After(retryDelay):
						}
						continue
					}
				}
				h.gatewayService.RecordOpenAIAccountSwitchForSelection(selection)
				failedAccountIDs[account.ID] = struct{}{}
				lastFailoverErr = failoverErr
				if switchCount >= maxAccountSwitches {
					finishMediaFailover(failoverErr, false)
					return
				}
				switchCount++
				if h.gatewayService.ShouldStopOpenAIOAuth429Failover(account, failoverErr.StatusCode, switchCount, &oauth429FailoverState) {
					finishMediaFailover(failoverErr, false)
					return
				}
				reqLog.Warn("grok_media.upstream_failover_switching",
					zap.Int64("account_id", account.ID),
					zap.Int("upstream_status", failoverErr.StatusCode),
					zap.Int("switch_count", switchCount),
					zap.Int("max_switches", maxAccountSwitches),
				)
				continue
			}
			h.gatewayService.ReportOpenAIAccountScheduleResult(account, grokMediaScheduleModel(account, routingModel, nil), false, nil)
			if !service.IsResponseCommitted(c) && c.Writer.Size() == writerSizeBeforeForward {
				h.errorResponse(c, http.StatusBadGateway, "upstream_error", "Upstream request failed")
			}
			reqLog.Warn("grok_media.forward_failed",
				zap.Int64("account_id", account.ID),
				zap.Error(err),
			)
			return
		}

		if isGrokVideoCreateEndpoint(endpoint) && h.gatewayService.HasLegacyVideoRecovery() && (result == nil || strings.TrimSpace(result.ResponseID) == "") {
			h.errorResponse(c, http.StatusBadGateway, "task_id_missing", "Upstream did not return a task ID; submission outcome is unknown. Do not automatically resubmit.")
			return
		}
		if endpoint == service.SeedanceEndpointDelete && h.gatewayService.HasLegacyVideoRecovery() {
			persistCtx, cancel := context.WithTimeout(context.WithoutCancel(requestCtx), 10*time.Second)
			source, taskID := service.LegacyVideoTaskIdentity(requestID)
			groupID := int64(0)
			if apiKey.GroupID != nil {
				groupID = *apiKey.GroupID
			}
			task := &service.LegacyVideoTask{Source: source, TaskID: taskID, UserID: apiKey.UserID,
				BillingUserID: subject.UserID, APIKeyID: apiKey.ID, GroupID: groupID, AccountID: account.ID}
			storageErr := h.gatewayService.RecordLegacyVideoDeletion(persistCtx, task)
			if storageErr != nil {
				storageErr = h.gatewayService.RecordLegacyVideoDeletion(persistCtx, task)
			}
			cancel()
			if storageErr != nil {
				reqLog.Error("video.deletion_persistence_failed", zap.String("task_id", taskID), zap.Error(storageErr))
				c.JSON(http.StatusServiceUnavailable, gin.H{"id": taskID, "error": gin.H{
					"code": "TaskStorageUnavailable", "message": "Upstream task already deleted; do not resubmit. Contact the administrator with this task ID.",
				}})
				return
			}
			h.gatewayService.CommitSeedanceResponse(c)
		}
		h.gatewayService.ReportOpenAIAccountScheduleResult(account, grokMediaScheduleModel(account, routingModel, result), true, nil)
		if !isGrokVideoCreateEndpoint(endpoint) {
			h.observeVideoTask(c, endpoint, requestID, apiKey, subject.UserID, account, result, videoCreateStartedAt, requestModel)
		}
		if isGrokVideoCreateEndpoint(endpoint) && strings.TrimSpace(result.ResponseID) != "" {
			// 上游已创建付费任务，客户端断连不能中止本地保存。
			persistCtx, cancel := context.WithTimeout(context.WithoutCancel(requestCtx), 10*time.Second)
			defer cancel()
			pending := service.GrokVideoPendingBilling{
				Model: requestModel, BillingModel: firstNonEmptyString(result.BillingModel, requestModel),
				UpstreamModel: result.UpstreamModel, VideoResolution: result.VideoResolution,
				VideoDurationSeconds: result.VideoDurationSeconds,
				OriginalModel:        clientRequestedModel(c, requestModel), CreatedAt: videoCreateStartedAt,
			}
			if endpoint.IsSeedance() || h.gatewayService.HasLegacyVideoRecovery() {
				pending.SeedanceBilling = newSeedanceBillingSnapshot(apiKey, subscription, channelMapping)
				pending.SeedanceBilling.OriginalModel = pending.OriginalModel
				pending.SeedanceBilling.TeamID = apiKey.TeamID
				pending.SeedanceBilling.InboundEndpoint = GetInboundEndpoint(c)
				pending.SeedanceBilling.UpstreamEndpoint = GetUpstreamEndpoint(c, account.Platform)
				pending.SeedanceBilling.QuotaPlatform = service.QuotaPlatform(requestCtx, apiKey)
			}
			var storageErr error
			if h.gatewayService.HasLegacyVideoRecovery() {
				source, taskID := service.LegacyVideoTaskIdentity(result.ResponseID)
				createdAt, _ := time.Parse(time.RFC3339Nano, videoCreateStartedAt)
				groupID := int64(0)
				if apiKey.GroupID != nil {
					groupID = *apiKey.GroupID
				}
				task := &service.LegacyVideoTask{Source: source, TaskID: taskID, UserID: apiKey.UserID,
					BillingUserID: subject.UserID, APIKeyID: apiKey.ID, GroupID: groupID, AccountID: account.ID,
					Pending: &pending, Model: pending.OriginalModel, Status: "queued", BillingStatus: "pending",
					CreatedAt: createdAt, NextPollAt: time.Now().Add(5 * time.Second)}
				// 内部发送标记只绑定精确用户、原 Key 与分组，由仓储随原任务原子落库。
				task.CreativeExecutionID = service.CreativeGrokVideoExecutionID(requestCtx, apiKey.UserID, apiKey.ID, groupID)
				storageErr = h.gatewayService.TrackLegacyVideoTask(persistCtx, task)
				if storageErr != nil {
					storageErr = h.gatewayService.TrackLegacyVideoTask(persistCtx, task)
				}
			}
			bindingErr := h.gatewayService.BindGrokMediaVideoRequestAccount(persistCtx, apiKey.GroupID, result.ResponseID, subject.UserID, apiKey.ID, account.ID)
			pendingErr := h.gatewayService.StoreGrokVideoPendingBilling(persistCtx, result.ResponseID, subject.UserID, apiKey.ID, pending)
			if !h.gatewayService.HasLegacyVideoRecovery() {
				if bindingErr != nil {
					bindingErr = h.gatewayService.BindGrokMediaVideoRequestAccount(persistCtx, apiKey.GroupID, result.ResponseID, subject.UserID, apiKey.ID, account.ID)
				}
				if pendingErr != nil {
					pendingErr = h.gatewayService.StoreGrokVideoPendingBilling(persistCtx, result.ResponseID, subject.UserID, apiKey.ID, pending)
				}
				storageErr = errors.Join(bindingErr, pendingErr)
			}
			// 先保存完整恢复快照再展示，避免历史回填抢先导入缺少账务依据的新任务。
			h.observeVideoTask(c, endpoint, requestID, apiKey, subject.UserID, account, result, videoCreateStartedAt, requestModel)
			if endpoint.IsSeedance() || h.gatewayService.HasLegacyVideoRecovery() {
				if storageErr != nil {
					// 已受理的任务必须保留 ID，不能误导客户端自动重发付费生成。
					reqLog.Error("video.task_persistence_failed", zap.String("task_id", result.ResponseID), zap.Error(storageErr))
					c.JSON(http.StatusServiceUnavailable, gin.H{"id": strings.TrimPrefix(result.ResponseID, "seedance:"), "error": gin.H{
						"code": "TaskStorageUnavailable", "message": "Upstream task already created; do not resubmit. Contact the administrator with this task ID.",
					}})
					return
				}
				h.gatewayService.CommitSeedanceResponse(c)
			}
		}
		if endpoint == service.SeedanceEndpointStatus {
			// 成功响应可能已被客户端读完并关闭连接，完成任务的结算准备不能随之取消。
			billingCtx, cancelBilling := context.WithTimeout(context.WithoutCancel(requestCtx), 5*time.Second)
			billResult, snapshot := prepareSeedanceCompletionBilling(billingCtx, h, apiKey, subject, requestID, result)
			cancelBilling()
			if billResult != nil {
				billingKey := *apiKey
				billingKey.BillingMode = snapshot.BillingMode
				billingKey.PreferredSubscriptionID = snapshot.PreferredSubscriptionID
				if snapshot.Group != nil {
					billingKey.Group = snapshot.Group
					billingKey.GroupID = &snapshot.Group.ID
				}
				originalModel := firstNonEmptyString(snapshot.OriginalModel, billResult.Model)
				recordGrokMediaUsage(c, h, reqLog, &billingKey, subject, snapshot.Subscription, account, billResult, originalModel, snapshot.ChannelMapping, body, requestID)
			}
		} else if endpoint == service.GrokMediaEndpointVideoStatus || endpoint == service.GrokMediaEndpointVideoContent {
			taskID := strings.TrimSpace(requestID)
			if billResult := prepareGrokVideoCompletionBilling(requestCtx, h, reqLog, apiKey, subject, taskID, result); billResult != nil {
				recordGrokMediaUsage(c, h, reqLog, apiKey, subject, subscription, account, billResult, billResult.Model, channelMapping, body, taskID)
			}
		} else if shouldRecordGrokMediaUsage(endpoint, requestModel, result) {
			_ = recordGrokMediaUsage(c, h, reqLog, apiKey, subject, subscription, account, result, requestModel, channelMapping, body, requestID, imageBilling)
		}
		reqLog.Debug("grok_media.request_completed",
			zap.Int64("account_id", account.ID),
			zap.Int("switch_count", switchCount),
		)
		return
	}
}

// applyGrokMediaChannelMapping 把渠道模型写入实际转发体，未命中映射时保持原请求。
func applyGrokMediaChannelMapping(body []byte, contentType string, mapping service.ChannelMappingResult) ([]byte, string, error) {
	if !mapping.Mapped || strings.TrimSpace(mapping.MappedModel) == "" {
		return body, contentType, nil
	}
	return service.RewriteGrokMediaRequestModel(body, contentType, mapping.MappedModel)
}

// resolveCompositeGrokVideoAPIKey 从任务绑定缓存中找回创建视频时使用的复合映射。
func (h *OpenAIGatewayHandler) resolveCompositeGrokVideoAPIKey(
	ctx context.Context,
	apiKey *service.APIKey,
	requestID string,
	userID int64,
) (*service.APIKey, int64, error) {
	return h.resolveCompositeMediaVideoAPIKey(ctx, apiKey, requestID, userID, service.PlatformGrok)
}

// resolveCompositeMediaVideoAPIKey 用供应商命名空间的任务绑定恢复原分组。
func (h *OpenAIGatewayHandler) resolveCompositeMediaVideoAPIKey(
	ctx context.Context, apiKey *service.APIKey, requestID string, userID int64, platform string,
) (*service.APIKey, int64, error) {
	if h == nil || h.gatewayService == nil || apiKey == nil {
		return nil, 0, errors.New("grok video request binding is unavailable")
	}
	var lookupErr error
	ownerGroupID, err := h.gatewayService.ResolveGrokMediaVideoRequestGroup(ctx, requestID, userID, apiKey.ID)
	if err == nil && ownerGroupID > 0 {
		group := compositeMediaVideoGroupSnapshot(apiKey, ownerGroupID, platform)
		groupID := ownerGroupID
		accountID, accountErr := h.gatewayService.ResolveGrokMediaVideoRequestAccount(
			ctx, &groupID, requestID, userID, apiKey.ID,
		)
		if accountErr == nil && accountID > 0 {
			selected := *apiKey
			selected.GroupID = &groupID
			selected.Group = group
			return &selected, accountID, nil
		}
		lookupErr = accountErr
	} else if err != nil {
		lookupErr = err
	}
	// 兼容新增分组归属记录前创建的任务，最多扫描当前 Key 的 20 个映射。
	for i := range apiKey.CompositeGroups {
		binding := &apiKey.CompositeGroups[i]
		if binding.Group == nil || binding.Group.Platform != platform {
			continue
		}
		groupID := binding.GroupID
		accountID, err := h.gatewayService.ResolveGrokMediaVideoRequestAccount(
			ctx, &groupID, requestID, userID, apiKey.ID,
		)
		if err != nil {
			lookupErr = err
			continue
		}
		if accountID <= 0 {
			continue
		}
		selected := *apiKey
		selected.GroupID = &groupID
		selected.Group = binding.Group
		return &selected, accountID, nil
	}
	if lookupErr == nil {
		lookupErr = errors.New("grok video request binding not found")
	}
	return nil, 0, lookupErr
}

// compositeMediaVideoGroupSnapshot 优先复用鉴权快照，映射已移除时构造仅供旧任务查询的最小分组视图。
func compositeMediaVideoGroupSnapshot(apiKey *service.APIKey, groupID int64, platform string) *service.Group {
	if apiKey != nil {
		for i := range apiKey.CompositeGroups {
			binding := &apiKey.CompositeGroups[i]
			if binding.GroupID == groupID && binding.Group != nil && binding.Group.Platform == platform {
				return binding.Group
			}
		}
	}
	return &service.Group{ID: groupID, Platform: platform, Status: service.StatusActive, Hydrated: true}
}

// ensureGrokMediaAccountEligibility 对尚无观测的 OAuth 账号执行一次请求路径探测。
func (h *OpenAIGatewayHandler) ensureGrokMediaAccountEligibility(ctx context.Context, account *service.Account) (bool, string, error) {
	if account == nil {
		return false, "missing_account", errors.New("grok media account is required")
	}
	eligible, reason := account.GrokMediaGenerationEligibility()
	if eligible || reason != "billing_unobserved" {
		return eligible, reason, nil
	}
	if h == nil || h.grokMediaEligibilityProber == nil {
		return false, "billing_probe_unavailable", errors.New("grok media eligibility probe is not configured")
	}
	return h.grokMediaEligibilityProber.ProbeMediaEligibility(ctx, account.ID)
}

// grokMediaRequiredCapability 仅限制新的媒体生成请求，状态查询必须保持可路由。
func grokMediaRequiredCapability(endpoint service.GrokMediaEndpoint) service.OpenAIEndpointCapability {
	if endpoint.IsSeedance() {
		return service.OpenAIEndpointCapabilitySeedance
	}
	if endpoint.IsGenerationRequest() {
		return service.OpenAIEndpointCapabilityGrokMediaGeneration
	}
	return ""
}

func grokMediaScheduleModel(account *service.Account, routingModel string, result *service.OpenAIForwardResult) string {
	if result != nil && strings.TrimSpace(result.UpstreamModel) != "" {
		return result.UpstreamModel
	}
	if account == nil {
		return strings.TrimSpace(routingModel)
	}
	return account.GetMappedModel(routingModel)
}

func isGrokVideoCreateEndpoint(endpoint service.GrokMediaEndpoint) bool {
	switch endpoint {
	case service.SeedanceEndpointCreate, service.GrokMediaEndpointVideosGenerations,
		service.GrokMediaEndpointVideosEdits,
		service.GrokMediaEndpointVideosExtensions:
		return true
	default:
		return false
	}
}

// shouldRecordGrokMediaUsage 只允许即时图片生成写入用量。
// 异步视频创建在此不扣费，状态或 content 首次观察到官方完成结果时再结算；
// 查询、空模型和没有实际图片输出的失败生成也不写入用量。
func shouldRecordGrokMediaUsage(endpoint service.GrokMediaEndpoint, requestModel string, result *service.OpenAIForwardResult) bool {
	if result == nil {
		return false
	}
	if isGrokVideoCreateEndpoint(endpoint) || endpoint.IsVideoLookupRequest() {
		return false
	}
	if !endpoint.IsGenerationRequest() || strings.TrimSpace(requestModel) == "" {
		return false
	}
	return result.ImageCount > 0
}

// prepareGrokVideoCompletionBilling 为官方 done 且带 video.url 的状态或 content 观察领取一次性结算权。
// 时长和模型优先使用状态响应，分辨率使用创建请求快照。
func prepareGrokVideoCompletionBilling(
	ctx context.Context,
	h *OpenAIGatewayHandler,
	reqLog *zap.Logger,
	apiKey *service.APIKey,
	subject middleware2.AuthSubject,
	taskRequestID string,
	statusResult *service.OpenAIForwardResult,
) *service.OpenAIForwardResult {
	if h == nil || h.gatewayService == nil || apiKey == nil || statusResult == nil {
		return nil
	}
	// 转发层仅在官方 done 且存在 video.url 时设置 VideoCount。
	if statusResult.VideoCount <= 0 {
		return nil
	}
	taskRequestID = strings.TrimSpace(firstNonEmptyString(taskRequestID, statusResult.ResponseID))
	if taskRequestID == "" {
		return nil
	}
	// 领取前先读取创建快照，使 Redis 丢失快照且状态无法计价时可以 fail-closed 而不消耗领取权。
	pending, loadErr := h.gatewayService.LoadGrokVideoPendingBilling(ctx, taskRequestID, subject.UserID, apiKey.ID)
	if loadErr != nil {
		reqLog.Warn("grok_media.video_pending_billing_load_failed", zap.String("request_id", taskRequestID), zap.Error(loadErr))
	}
	if pending == nil {
		// 状态响应没有分辨率；缺少创建快照时会默认 480p，因此至少要求官方状态携带时长。
		if statusResult.VideoDurationSeconds <= 0 {
			reqLog.Error("grok_media.video_billing_skipped_missing_pending",
				zap.String("request_id", taskRequestID),
				zap.String("reason", "no create-time snapshot and status has no video.duration"),
			)
			return nil
		}
		reqLog.Error("grok_media.video_billing_without_pending",
			zap.String("request_id", taskRequestID),
			zap.Int("status_duration_seconds", statusResult.VideoDurationSeconds),
			zap.String("note", "resolution falls back to default 480p; investigate pending store failures"),
		)
	}
	claimed, err := h.gatewayService.ClaimGrokVideoBilling(ctx, taskRequestID, subject.UserID, apiKey.ID)
	if err != nil {
		reqLog.Warn("grok_media.video_billing_claim_failed", zap.String("request_id", taskRequestID), zap.Error(err))
		return nil
	}
	if !claimed {
		reqLog.Debug("grok_media.video_billing_already_claimed", zap.String("request_id", taskRequestID))
		return nil
	}
	// 合并创建快照：分辨率只来自请求，模型和时长仅用于补齐状态响应缺失值。
	merged := *statusResult
	if pending != nil {
		if strings.TrimSpace(merged.Model) == "" {
			merged.Model = firstNonEmptyString(pending.BillingModel, pending.Model, pending.OriginalModel)
		}
		if strings.TrimSpace(merged.BillingModel) == "" {
			merged.BillingModel = firstNonEmptyString(pending.BillingModel, pending.Model, merged.Model)
		}
		if strings.TrimSpace(merged.UpstreamModel) == "" {
			merged.UpstreamModel = pending.UpstreamModel
		}
		// 官方状态不返回分辨率，始终优先采用创建请求值。
		if strings.TrimSpace(pending.VideoResolution) != "" {
			merged.VideoResolution = pending.VideoResolution
		}
		if merged.VideoDurationSeconds <= 0 {
			merged.VideoDurationSeconds = pending.VideoDurationSeconds
		}
		if strings.TrimSpace(merged.ResponseID) == "" {
			merged.ResponseID = taskRequestID
		}
	}
	if strings.TrimSpace(merged.Model) == "" {
		merged.Model = "grok-imagine-video"
	}
	if strings.TrimSpace(merged.BillingModel) == "" {
		merged.BillingModel = merged.Model
	}
	// 强制使用任务级持久 ID，使 usage_billing_dedup 能覆盖多次轮询和请求上下文局部 ID。
	merged.RequestID = service.StableGrokVideoBillingRequestID(firstNonEmptyString(merged.ResponseID, taskRequestID))
	merged.ResponseID = firstNonEmptyString(merged.ResponseID, taskRequestID)
	merged.VideoCount = 1
	// 纯视频结算不保留旧 ImageCount，避免误入图片计价分支。
	merged.ImageCount = 0
	// 创建请求省略分辨率时使用官方默认 480p。
	merged.VideoResolution = service.NormalizeVideoBillingResolutionOrDefault(merged.VideoResolution)
	// 状态和创建请求均未提供时长时使用官方默认 8 秒。
	merged.VideoDurationSeconds = service.NormalizeVideoBillingDurationSecondsOrDefault(merged.VideoDurationSeconds)
	// 异步视频耗时从创建受理计算到首次发现完成，不能只记录单次轮询的短耗时。
	if pending != nil {
		if e2e := service.GrokVideoE2EDuration(pending.CreatedAt, time.Now()); e2e > 0 {
			merged.Duration = e2e
		}
	}
	return &merged
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func recordGrokMediaUsage(
	c *gin.Context,
	h *OpenAIGatewayHandler,
	reqLog *zap.Logger,
	apiKey *service.APIKey,
	subject middleware2.AuthSubject,
	subscription *service.UserSubscription,
	account *service.Account,
	result *service.OpenAIForwardResult,
	requestModel string,
	channelMapping service.ChannelMappingResult,
	body []byte,
	requestID string,
	imageBilling ...*asyncImageBillingState,
) error {
	// 没有转发结果时不存在可结算用量，也不能继续读取模型元数据。
	if result == nil {
		return nil
	}
	userAgent := c.GetHeader("User-Agent")
	clientIP := ip.GetClientIP(c)
	sessionID := service.ExtractClientSessionID(c)
	payloadForHash := body
	if len(payloadForHash) == 0 && strings.TrimSpace(requestID) != "" {
		payloadForHash = []byte(requestID)
	}
	inboundEndpoint := GetInboundEndpoint(c)
	upstreamEndpoint := GetUpstreamEndpoint(c, account.Platform)
	quotaPlatform := service.QuotaPlatform(c.Request.Context(), apiKey)
	channelUsageFields := clientRequestedUsageFields(c, channelMapping, requestModel, result.UpstreamModel)
	videoTaskID := ""
	if result.VideoCount > 0 || strings.HasPrefix(result.ResponseID, "seedance:") {
		videoTaskID = strings.TrimSpace(firstNonEmptyString(requestID, result.ResponseID))
		if stable := service.StableGrokVideoBillingRequestID(firstNonEmptyString(result.ResponseID, requestID)); stable != "" {
			result.RequestID = stable
		}
		if len(body) == 0 && videoTaskID != "" {
			payloadForHash = []byte(videoTaskID)
		}
	}
	var imageState *asyncImageBillingState
	if len(imageBilling) > 0 && imageBilling[0] != nil && imageBilling[0].reservation != nil {
		imageState = imageBilling[0]
	}
	recordTask := func(ctx context.Context) error {
		billingSucceeded := false
		seedance := strings.HasPrefix(result.ResponseID, "seedance:")
		var subscriptionScopeID *int64
		if seedance && subscription != nil {
			id := subscription.ID
			subscriptionScopeID = &id
		}
		if seedance {
			// 队列任务超时、异常或结算失败都释放领取权，后续轮询仍可重试。
			defer func() {
				if !billingSucceeded {
					releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
					defer cancel()
					if err := h.gatewayService.ReleaseGrokVideoBilling(releaseCtx, videoTaskID, subject.UserID, apiKey.ID); err != nil {
						reqLog.Error("seedance.billing_claim_release_failed", zap.String("task_id", videoTaskID), zap.Error(err))
					}
				}
			}()
		}
		input := &service.OpenAIRecordUsageInput{
			Result:              result,
			APIKey:              apiKey,
			User:                apiKey.User,
			Account:             account,
			Subscription:        subscription,
			SubscriptionScopeID: subscriptionScopeID,
			InboundEndpoint:     inboundEndpoint,
			UpstreamEndpoint:    upstreamEndpoint,
			UserAgent:           userAgent,
			IPAddress:           clientIP,
			RequestPayloadHash:  service.HashUsageRequestPayload(payloadForHash),
			APIKeyService:       h.apiKeyService,
			QuotaPlatform:       quotaPlatform,
			ClientSessionID:     sessionID,
			ChannelUsageFields:  channelUsageFields,
		}
		var recordErr error
		if imageState != nil {
			recordErr = imageState.record(c, input)
		} else {
			recordErr = h.gatewayService.RecordUsage(ctx, input)
		}
		if recordErr != nil {
			if videoTaskID != "" && !seedance {
				// 结算超时后仍要归还认领权，允许下次轮询重新结算。
				releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
				defer cancel()
				if releaseErr := h.gatewayService.ReleaseGrokVideoBilling(releaseCtx, videoTaskID, subject.UserID, apiKey.ID); releaseErr != nil {
					reqLog.Warn("grok_media.video_billing_claim_release_failed",
						zap.String("request_id", videoTaskID),
						zap.Error(releaseErr),
					)
				}
			}
			logger.L().With(
				zap.String("component", "handler.openai_gateway.grok_media"),
				zap.Int64("user_id", subject.UserID),
				zap.Int64("api_key_id", apiKey.ID),
				zap.Any("group_id", apiKey.GroupID),
				zap.String("model", requestModel),
				zap.Int64("account_id", account.ID),
			).Error("grok_media.record_usage_failed", zap.Error(recordErr))
			reqLog.Debug("grok_media.record_usage_failed", zap.Error(recordErr))
			return recordErr
		}
		billingSucceeded = true
		return nil
	}
	if imageState != nil {
		return recordTask(c.Request.Context())
	}
	// 无预占的异步生图同样等图片交付后再记账，未交付不计费。
	if len(imageBilling) > 0 && imageBilling[0] != nil {
		if deferred := service.AsyncImageDeferredCaptureFromContext(c.Request.Context()); deferred != nil {
			// 记账沿用原请求上下文的值（请求 ID、载荷指纹等），只替换截止时间。
			requestCtx := context.WithoutCancel(c.Request.Context())
			if deferred.Defer(func(context.Context) error {
				ctx, cancel := context.WithTimeout(requestCtx, 10*time.Second)
				defer cancel()
				return recordTask(ctx)
			}, nil) {
				return nil
			}
		}
	}
	h.submitMediaUsageRecordTask(c, result, func(ctx context.Context) { _ = recordTask(ctx) })
	return nil
}

// submitMediaUsageRecordTask 保证已生成图片、视频及按输出计费的方舟任务不会被队列丢弃。
func (h *OpenAIGatewayHandler) submitMediaUsageRecordTask(c *gin.Context, result *service.OpenAIForwardResult, task service.UsageRecordTask) {
	if result != nil && (result.VideoCount > 0 || result.ImageCount > 0 || strings.HasPrefix(result.ResponseID, "seedance:")) {
		h.submitMandatoryUsageRecordTask(c, task)
		return
	}
	h.submitOpenAIUsageRecordTask(c, result, task)
}
