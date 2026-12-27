package handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/pkg/antigravity"
	"github.com/TokenFlux/TokenRouter/internal/pkg/gemini"
	"github.com/TokenFlux/TokenRouter/internal/pkg/googleapi"
	pkghttputil "github.com/TokenFlux/TokenRouter/internal/pkg/httputil"
	"github.com/TokenFlux/TokenRouter/internal/pkg/ip"
	"github.com/TokenFlux/TokenRouter/internal/pkg/logger"
	"github.com/TokenFlux/TokenRouter/internal/server/middleware"
	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/google/uuid"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// geminiCLITmpDirRegex 用于从 Gemini CLI 请求体中提取 tmp 目录的哈希值
// 匹配格式: /Users/xxx/.gemini/tmp/[64位十六进制哈希]
var geminiCLITmpDirRegex = regexp.MustCompile(`/\.gemini/tmp/([A-Fa-f0-9]{64})`)

// GeminiV1BetaListModels 返回 Gemini 原生模型列表及当前 Key 可用的精确别名。
// @project-doc docs/domains/api_key_model_redirects.md#model_list_projection
func (h *GatewayHandler) GeminiV1BetaListModels(c *gin.Context) {
	apiKey, ok := middleware.GetAPIKeyFromContext(c)
	if !ok || apiKey == nil {
		googleError(c, http.StatusUnauthorized, "Invalid API key")
		return
	}
	listQuery, err := service.ParseGeminiListModelsQuery(c.Query("pageSize"), c.Query("pageToken"))
	if err != nil {
		googleError(c, http.StatusBadRequest, err.Error())
		return
	}

	if apiKey.IsComposite || apiKey.SmartRouting {
		requiredPlatform := service.PlatformGemini
		if forcePlatform, ok := middleware.GetForcePlatformFromContext(c); ok && forcePlatform == service.PlatformAntigravity {
			requiredPlatform = service.PlatformAntigravity
		}
		models := h.compositeRequestableModels(c, apiKey, requiredPlatform, true)
		out := make([]gemini.Model, 0, len(models))
		for _, model := range models {
			out = append(out, gemini.Model{
				Name:                       "models/" + model,
				DisplayName:                model,
				SupportedGenerationMethods: []string{"generateContent", "streamGenerateContent"},
			})
		}
		c.JSON(http.StatusOK, gemini.ModelsListResponse{Models: out})
		return
	}
	// 检查平台：优先使用强制平台（/antigravity 路由），否则要求 gemini 分组
	forcePlatform, hasForcePlatform := middleware.GetForcePlatformFromContext(c)
	if !hasForcePlatform && (apiKey.Group == nil || apiKey.Group.Platform != service.PlatformGemini && apiKey.Group.Platform != service.PlatformAntigravity) {
		googleError(c, http.StatusBadRequest, "API key group platform is not gemini")
		return
	}

	// 强制 antigravity 模式：返回 antigravity 支持的模型列表
	if forcePlatform == service.PlatformAntigravity {
		writeGeminiModelsListWithAPIKeyAliases(c, antigravity.FallbackGeminiModelsList(), apiKey)
		return
	}

	// 独立 Antigravity 分组沿用当前账号/渠道目录，不依赖客户端使用专用路径。
	if apiKey.Group != nil && apiKey.Group.Platform == service.PlatformAntigravity {
		models := h.antigravityGeminiModels(c, apiKey)
		payload := gemini.ModelsListResponse{Models: make([]gemini.Model, 0, len(models))}
		for _, model := range models {
			payload.Models = append(payload.Models, gemini.FallbackModel(model))
		}
		writeGeminiModelsListWithAPIKeyAliases(c, payload, apiKey)
		return
	}
	if models, ok := customGeminiModelsList(apiKey.Group); ok {
		writeGeminiModelsListWithAPIKeyAliases(c, models, apiKey)
		return
	}
	// 分组内 Gemini 账号都声明了模型映射时，列表与 /v1/models 同源（渠道映射、限制与账号映射），不透传单个账号的上游列表。
	if models, ok := h.declaredGeminiModels(c, apiKey); ok {
		payload := gemini.ModelsListResponse{Models: make([]gemini.Model, 0, len(models))}
		for _, model := range models {
			payload.Models = append(payload.Models, gemini.FallbackModel(model))
		}
		writeGeminiModelsListWithAPIKeyAliases(c, payload, apiKey)
		return
	}

	account, err := h.geminiCompatService.SelectAccountForModelsEndpoints(c.Request.Context(), apiKey.GroupID)
	if err != nil {
		// 没有 gemini 账户，检查是否有 antigravity 账户可用
		hasAntigravity, _ := h.geminiCompatService.HasAntigravityAccounts(c.Request.Context(), apiKey.GroupID)
		if hasAntigravity {
			// antigravity 账户使用静态模型列表
			writeGeminiModelsListWithAPIKeyAliases(c, gemini.FallbackModelsList(), apiKey)
			return
		}
		markOpsRoutingCapacityLimitedIfNoAvailable(c, err)
		googleError(c, http.StatusServiceUnavailable, "No available Gemini accounts: "+err.Error())
		return
	}

	res, err := h.geminiCompatService.ForwardListModelsWithQuery(c.Request.Context(), account, listQuery)
	if err != nil {
		googleError(c, http.StatusBadGateway, err.Error())
		return
	}
	if shouldFallbackGeminiModels(res) {
		writeGeminiModelsListWithAPIKeyAliases(c, gemini.FallbackModelsList(), apiKey)
		return
	}
	res.Body = appendAPIKeyAliasesToGeminiModelsJSON(res.Body, apiKey.ModelMapping)
	writeUpstreamResponse(c, res)
}

// writeGeminiModelsListWithAPIKeyAliases 返回 Gemini 列表并追加当前可请求目标的精确别名。
func writeGeminiModelsListWithAPIKeyAliases(c *gin.Context, payload any, apiKey *service.APIKey) {
	body, err := json.Marshal(payload)
	if err != nil {
		googleError(c, http.StatusInternalServerError, "Failed to encode models")
		return
	}
	if apiKey != nil {
		body = appendAPIKeyAliasesToGeminiModelsJSON(body, apiKey.ModelMapping)
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", body)
}

// appendAPIKeyAliasesToGeminiModelsJSON 克隆目标元数据，仅改写 Gemini 协议的模型字段。
func appendAPIKeyAliasesToGeminiModelsJSON(body []byte, mapping map[string]string) []byte {
	if len(body) == 0 || len(mapping) == 0 {
		return body
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return body
	}
	var models []map[string]json.RawMessage
	if err := json.Unmarshal(payload["models"], &models); err != nil {
		return body
	}

	modelIDs := make([]string, 0, len(models))
	templates := make(map[string]map[string]json.RawMessage, len(models))
	for _, model := range models {
		var name string
		if err := json.Unmarshal(model["name"], &name); err != nil {
			continue
		}
		modelID := strings.TrimPrefix(strings.TrimSpace(name), "models/")
		if modelID == "" {
			continue
		}
		modelIDs = append(modelIDs, modelID)
		if _, exists := templates[modelID]; !exists {
			templates[modelID] = model
		}
	}

	for _, alias := range service.AvailableAPIKeyModelAliases(modelIDs, mapping) {
		template, exists := templates[mapping[alias]]
		if !exists {
			continue
		}
		cloned := make(map[string]json.RawMessage, len(template))
		for key, value := range template {
			cloned[key] = value
		}
		cloned["name"], _ = json.Marshal("models/" + alias)
		cloned["displayName"], _ = json.Marshal(alias)
		models = append(models, cloned)
	}

	encodedModels, err := json.Marshal(models)
	if err != nil {
		return body
	}
	payload["models"] = encodedModels
	updated, err := json.Marshal(payload)
	if err != nil {
		return body
	}
	return updated
}

func customGeminiModelsList(group *service.Group) (gemini.ModelsListResponse, bool) {
	if group == nil || !group.CustomModelsListEnabled() {
		return gemini.ModelsListResponse{}, false
	}
	models := make([]gemini.Model, 0, len(group.ModelsListConfig.Models))
	for _, modelID := range group.ModelsListConfig.Models {
		models = append(models, gemini.FallbackModel(modelID))
	}
	return gemini.ModelsListResponse{Models: models}, true
}

// GeminiV1BetaGetModel proxies:
// GET /v1beta/models/{model}
func (h *GatewayHandler) GeminiV1BetaGetModel(c *gin.Context) {
	apiKey, ok := middleware.GetAPIKeyFromContext(c)
	if !ok || apiKey == nil {
		googleError(c, http.StatusUnauthorized, "Invalid API key")
		return
	}
	// 检查平台：优先使用强制平台（/antigravity 路由），否则要求 gemini 分组
	forcePlatform, hasForcePlatform := middleware.GetForcePlatformFromContext(c)
	if !hasForcePlatform && (apiKey.Group == nil || apiKey.Group.Platform != service.PlatformGemini && apiKey.Group.Platform != service.PlatformAntigravity) {
		googleError(c, http.StatusBadRequest, "API key group platform is not gemini")
		return
	}

	modelName := strings.TrimPrefix(strings.TrimSpace(c.Param("model")), "/")
	if modelName == "" {
		googleError(c, http.StatusBadRequest, "Missing model in URL")
		return
	}
	// 模型名会被拼进上游 URL 的 path，先在入口校验片段合规性，
	// 见 service/upstream_path_guard.go。
	if !service.IsSafeGeminiModelPathSegment(modelName) {
		googleError(c, http.StatusBadRequest, "Invalid model in URL")
		return
	}

	if apiKey.Group != nil && apiKey.Group.Platform == service.PlatformAntigravity {
		models := service.AppendAPIKeyModelAliases(h.antigravityGeminiModels(c, apiKey), apiKey.ModelMapping)
		for _, model := range models {
			if model == modelName {
				c.JSON(http.StatusOK, gemini.FallbackModel(modelName))
				return
			}
		}
		googleError(c, http.StatusNotFound, "Model not found")
		return
	}
	// 强制 antigravity 模式：返回 antigravity 模型信息
	if forcePlatform == service.PlatformAntigravity {
		c.JSON(http.StatusOK, antigravity.FallbackGeminiModel(modelName))
		return
	}
	// 与列表同源判断模型是否存在：账号都声明映射时不再让单个账号的上游决定。
	if models, ok := h.declaredGeminiModels(c, apiKey); ok {
		for _, model := range service.AppendAPIKeyModelAliases(models, apiKey.ModelMapping) {
			if model == modelName {
				c.JSON(http.StatusOK, gemini.FallbackModel(modelName))
				return
			}
		}
		googleError(c, http.StatusNotFound, "models/"+modelName+" is not found")
		return
	}

	account, err := h.geminiCompatService.SelectAccountForModelsEndpoints(c.Request.Context(), apiKey.GroupID)
	if err != nil {
		// 没有 gemini 账户，检查是否有 antigravity 账户可用
		hasAntigravity, _ := h.geminiCompatService.HasAntigravityAccounts(c.Request.Context(), apiKey.GroupID)
		if hasAntigravity {
			// antigravity 账户使用静态模型信息
			c.JSON(http.StatusOK, gemini.FallbackModel(modelName))
			return
		}
		markOpsRoutingCapacityLimitedIfNoAvailable(c, err)
		googleError(c, http.StatusServiceUnavailable, "No available Gemini accounts: "+err.Error())
		return
	}

	res, err := h.geminiCompatService.ForwardGetModel(c.Request.Context(), account, modelName)
	if err != nil {
		googleError(c, http.StatusBadGateway, err.Error())
		return
	}
	if shouldFallbackGeminiModel(modelName, res) {
		c.JSON(http.StatusOK, gemini.FallbackModel(modelName))
		return
	}
	writeUpstreamResponse(c, res)
}

// GeminiV1BetaModels proxies Gemini native REST endpoints like:
// POST /v1beta/models/{model}:generateContent
// POST /v1beta/models/{model}:streamGenerateContent?alt=sse
// @project-doc docs/interfaces/gemini_upstream.md#gemini_protocol_dispatch
func (h *GatewayHandler) GeminiV1BetaModels(c *gin.Context) {
	h.forwardGeminiNative(c, false)
}

// GeminiV1BetaInteractions 复用原生分组权限、内容审查、账号调度、故障转移与计费。
func (h *GatewayHandler) GeminiV1BetaInteractions(c *gin.Context) {
	h.forwardGeminiNative(c, true)
}

func (h *GatewayHandler) forwardGeminiNative(c *gin.Context, interactions bool) {
	defer finishImageAttemptRequest(c, func() { googleError(c, http.StatusGatewayTimeout, "Image generation timed out") })
	apiKey, ok := middleware.GetAPIKeyFromContext(c)
	if !ok || apiKey == nil {
		googleError(c, http.StatusUnauthorized, "Invalid API key")
		return
	}
	authSubject, ok := middleware.GetAuthSubjectFromContext(c)
	if !ok {
		googleError(c, http.StatusInternalServerError, "User context not found")
		return
	}
	reqLog := requestLogger(
		c,
		"handler.gemini_v1beta.models",
		zap.Int64("user_id", authSubject.UserID),
		zap.Int64("api_key_id", apiKey.ID),
		zap.Any("group_id", apiKey.GroupID),
	)

	// 检查平台：优先使用强制平台（/antigravity 路由，中间件已设置 request.Context），否则要求 gemini 分组
	if !middleware.HasForcePlatform(c) {
		if apiKey.Group == nil || apiKey.Group.Platform != service.PlatformGemini && apiKey.Group.Platform != service.PlatformAntigravity {
			googleError(c, http.StatusBadRequest, "API key group platform is not gemini")
			return
		}
	}

	if interactions && (middleware.HasForcePlatform(c) || apiKey.Group == nil || apiKey.Group.Platform != service.PlatformGemini) {
		googleError(c, http.StatusBadRequest, "Interactions requires a Gemini group")
		return
	}

	var modelName, action, previousInteractionID string
	var stream bool
	var err error
	if !interactions {
		modelName, action, err = parseGeminiModelAction(strings.TrimPrefix(c.Param("modelAction"), "/"))
		if err != nil {
			googleError(c, http.StatusNotFound, err.Error())
			return
		}
		// URL 里的模型名最终会被拼进上游 /v1beta/models/{model}:{action}，
		// 先在入口校验片段合规性，见 service/upstream_path_guard.go。
		if !service.IsSafeGeminiModelPathSegment(modelName) {
			googleError(c, http.StatusBadRequest, "Invalid model in URL")
			return
		}

		stream = action == "streamGenerateContent"

	}

	body, err := pkghttputil.ReadRequestBodyWithPrealloc(c.Request)
	if err != nil {
		if maxErr, ok := extractMaxBytesError(err); ok {
			googleError(c, http.StatusRequestEntityTooLarge, buildBodyTooLargeMessage(maxErr.Limit))
			return
		}
		googleError(c, http.StatusBadRequest, "Failed to read request body")
		return
	}
	if len(body) == 0 {
		googleError(c, http.StatusBadRequest, "Request body is empty")
		return
	}

	if interactions {
		action = "interactions"
		modelName, previousInteractionID, stream, err = service.ParseGeminiInteractionRequest(body)
		if err != nil {
			googleError(c, http.StatusBadRequest, err.Error())
			return
		}
	}
	reqLog = reqLog.With(zap.String("model", modelName), zap.String("action", action), zap.Bool("stream", stream))
	setOpsRequestContext(c, modelName, stream)
	setOpsEndpointContext(c, "", int16(service.RequestTypeFromLegacy(stream, false)))
	// 用户提示词替换必须早于内容审计、会话 hash 和转发，避免审计与上游请求不一致。
	body = h.gatewayService.ApplyUserPromptReplacement(c.Request.Context(), body, "gemini")
	// 在选账号之前确定变体，避免限流查询与真正转发使用不同模型键。
	selectionCtx := service.WithGeminiNativeAccountSelection(c.Request.Context())
	c.Request = c.Request.WithContext(service.WithAntigravityThinkingLevelFromBody(selectionCtx, body))

	pendingModeration, moderationDecision := prepareContentModeration(c, reqLog, h.contentModerationService, apiKey, authSubject, service.ContentModerationProtocolGemini, modelName, body)
	if decision := moderationDecision; decision != nil && decision.Blocked {
		googleError(c, contentModerationStatus(decision), decision.Message)
		return
	}

	// 解析渠道级模型映射
	channelMapping, _ := h.gatewayService.ResolveChannelMappingAndRestrict(c.Request.Context(), apiKey.GroupID, modelName)
	reqModel := modelName // 保存映射前的原始模型名
	if action != "countTokens" && geminiImageGenerationRejected(c, apiKey, body, reqModel, channelMapping.MappedModel) {
		googleError(c, http.StatusBadRequest, service.ImageGenerationPermissionMessage())
		return
	}
	if channelMapping.Mapped {
		modelName = channelMapping.MappedModel
	}

	// 引用显式缓存的请求只能发往持有该缓存的账号，且不参与会话粘性与换号。
	cachedContentBinding, body, ok := h.resolveGeminiCachedContentBinding(c, reqLog, apiKey, modelName, body)
	if !ok {
		return
	}

	// Get subscription (may be nil)
	subscription, _ := middleware.GetSubscriptionFromContext(c)

	// For Gemini native API, do not send Claude-style ping frames.
	geminiConcurrency := NewConcurrencyHelper(h.concurrencyHelper.concurrencyService, SSEPingFormatNone, 0)

	// 1) user concurrency slot
	streamStarted := false
	if h.errorPassthroughService != nil {
		service.BindErrorPassthroughService(c, h.errorPassthroughService)
	}
	userReleaseFunc, err := geminiConcurrency.AcquireUserSlotWithWait(c, authSubject.UserID, authSubject.Concurrency, stream, &streamStarted)
	if err != nil {
		reqLog.Warn("gemini.user_slot_acquire_failed", zap.Error(err))
		googleError(c, http.StatusTooManyRequests, err.Error())
		return
	}
	// 确保请求取消时也会释放槽位，避免长连接被动中断造成泄漏
	userReleaseFunc = wrapReleaseOnDone(c.Request.Context(), userReleaseFunc)
	if userReleaseFunc != nil {
		defer userReleaseFunc()
	}

	// 2) billing eligibility check (after wait)
	if err := h.billingCacheService.CheckBillingEligibility(c.Request.Context(), apiKey.User, apiKey, apiKey.Group, subscription, service.QuotaPlatform(c.Request.Context(), apiKey)); err != nil {
		reqLog.Info("gemini.billing_eligibility_check_failed", zap.Error(err))
		status, code, message, retryAfter := billingErrorDetails(err)
		if retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		googleErrorWithType(c, status, code, "", message)
		return
	}

	// 3) select account (sticky session based on request body)
	// 优先使用 Gemini CLI 的会话标识（privileged-user-id + tmp 目录哈希）
	sessionHash := ""
	if !interactions && cachedContentBinding == nil {
		sessionHash = extractGeminiCLISessionHash(c, body)
	}
	explicitGeminiCLISession := sessionHash != ""
	if !interactions && sessionHash == "" && cachedContentBinding == nil {
		// 其他客户端：按 API Key + 模型 + tools + systemInstruction + 第一条 user contents 的 parts 生成内容哈希，
		// 对话追加轮次时哈希保持不变，避免每轮换号丢失上游缓存（仅同步上游的哈希部分，保留 ForceCacheBilling）。
		sessionHash = service.GenerateGeminiContentSessionHash(apiKey.ID, reqModel, body)
	}
	sessionKey := sessionHash
	if sessionHash != "" {
		sessionKey = "gemini:" + sessionHash
	}
	if previousInteractionID != "" {
		sessionKey = geminiInteractionStickyKey(apiKey.ID, previousInteractionID)
	}
	if explicitGeminiCLISession {
		if err := h.ensureGatewaySessionIsolation(c.Request.Context(), apiKey, authSubject.UserID, service.SessionIsolationSourceGemini, sessionKey); handleGeminiSessionIsolationError(c, err) {
			return
		}
	}

	// 查询粘性会话绑定的账号 ID（用于检测账号切换）
	var sessionBoundAccountID int64
	if sessionKey != "" {
		sessionBoundAccountID, _ = h.gatewayService.GetCachedSessionAccountID(c.Request.Context(), apiKey.GroupID, sessionKey)
		if sessionBoundAccountID > 0 {
			prefetchedGroupID := int64(0)
			if apiKey.GroupID != nil {
				prefetchedGroupID = *apiKey.GroupID
			}
			ctx := service.WithPrefetchedStickySession(c.Request.Context(), sessionBoundAccountID, prefetchedGroupID, h.metadataBridgeEnabled())
			c.Request = c.Request.WithContext(ctx)
		}
	}

	// === Gemini 内容摘要会话 Fallback 逻辑 ===
	// 当原有会话标识无效时（sessionBoundAccountID == 0），尝试基于内容摘要链匹配
	var geminiDigestChain string
	var geminiPrefixHash string
	var geminiSessionUUID string
	var matchedDigestChain string
	useDigestFallback := !interactions && sessionBoundAccountID == 0 && cachedContentBinding == nil

	if useDigestFallback {
		// 解析 Gemini 请求体
		var geminiReq antigravity.GeminiRequest
		if err := json.Unmarshal(body, &geminiReq); err == nil && len(geminiReq.Contents) > 0 {
			// 生成摘要链
			geminiDigestChain = service.BuildGeminiDigestChain(&geminiReq)
			if geminiDigestChain != "" {
				// 生成前缀 hash
				userAgent := c.GetHeader("User-Agent")
				clientIP := ip.GetClientIP(c)
				platform := ""
				if apiKey.Group != nil {
					platform = apiKey.Group.Platform
				}
				geminiPrefixHash = service.GenerateGeminiPrefixHash(
					authSubject.UserID,
					apiKey.ID,
					clientIP,
					userAgent,
					platform,
					modelName,
				)

				// 查找会话
				foundUUID, foundAccountID, foundMatchedChain, found := h.gatewayService.FindGeminiSession(
					c.Request.Context(),
					derefGroupID(apiKey.GroupID),
					geminiPrefixHash,
					geminiDigestChain,
				)
				if found {
					matchedDigestChain = foundMatchedChain
					sessionBoundAccountID = foundAccountID
					geminiSessionUUID = foundUUID
					reqLog.Info("gemini.digest_fallback_matched",
						zap.String("session_uuid_prefix", safeShortPrefix(foundUUID, 8)),
						zap.Int64("account_id", foundAccountID),
						zap.String("digest_chain", truncateDigestChain(geminiDigestChain)),
					)

					// 关键：如果原 sessionKey 为空，使用 prefixHash + uuid 作为 sessionKey
					// 这样 SelectAccountWithLoadAwareness 的粘性会话逻辑会优先使用匹配到的账号
					if sessionKey == "" {
						sessionKey = service.GenerateGeminiDigestSessionKey(geminiPrefixHash, foundUUID)
					}
					// 摘要匹配只是当前请求的候选，成功转发后才写入持久绑定。
					c.Request = c.Request.WithContext(service.WithPrefetchedStickySession(c.Request.Context(), foundAccountID, derefGroupID(apiKey.GroupID), h.metadataBridgeEnabled()))
				} else {
					// 生成新的会话 UUID
					geminiSessionUUID = uuid.New().String()
					// 为新会话也生成 sessionKey（用于后续请求的粘性会话）
					if sessionKey == "" {
						sessionKey = service.GenerateGeminiDigestSessionKey(geminiPrefixHash, geminiSessionUUID)
					}
				}
			}
		}
	}

	// 判断是否真的绑定了粘性会话：有 sessionKey 且已经绑定到某个账号
	hasBoundSession := sessionKey != "" && sessionBoundAccountID > 0
	cleanedForUnknownBinding := false
	sessionRequiresCleanForGemini := false

	// 会话只允许原 Key 在原分组续接，禁止缓存未命中时换账号重放上游状态。
	if previousInteractionID != "" && !hasBoundSession {
		googleError(c, http.StatusNotFound, "Previous interaction not found or expired")
		return
	}
	maxAccountSwitches := h.maxAccountSwitchesGemini
	requireOriginalAccount := cachedContentBinding != nil || previousInteractionID != ""
	var skippedIncompatible bool
	var cachedContentExclusions map[int64]struct{}
	if cachedContentBinding != nil {
		// 缓存只存在于绑定账号：排除分组内其余账号，失败不换号。
		sessionBoundAccountID = cachedContentBinding.AccountID
		c.Request = c.Request.WithContext(service.WithGeminiCachedContentBound(c.Request.Context()))
	}
	if requireOriginalAccount {
		maxAccountSwitches = 0
		cachedContentExclusions, err = h.gatewayService.GeminiExplicitCacheExclusions(c.Request.Context(), apiKey.GroupID, sessionBoundAccountID)
		if err != nil {
			reqLog.Warn("gemini.cached_content.list_accounts_failed", zap.Error(err))
			googleError(c, http.StatusServiceUnavailable, geminiCachedContentUnavailableMessage)
			return
		}
	}
	fs := NewFailoverState(maxAccountSwitches, hasBoundSession)
	fs.SetBoundAccountID(sessionBoundAccountID)
	slotRetry := &accountSlotReschedule{excluded: fs.FailedAccountIDs, switches: &fs.SwitchCount, maximum: fs.MaxSwitches, requiredAccount: requireOriginalAccount}

	// 只有 Antigravity 账号实际需要同号重试或限流预检查时才读取快照。
	c.Request = c.Request.WithContext(h.gatewayService.WithSingleAntigravityAccountGroupProbe(c.Request.Context(), apiKey.GroupID))

	for {
		// 通用调度器会自行执行 R -> C，这里必须传原始模型，避免把 C 再做一次渠道映射。
		excludedAccountIDs := fs.FailedAccountIDs
		if cachedContentExclusions != nil {
			excludedAccountIDs = mergeAccountIDSets(cachedContentExclusions, fs.FailedAccountIDs)
		}
		selection, err := h.gatewayService.SelectAccountWithLoadAwareness(service.WithGatewayStickyOnSuccess(c.Request.Context()), apiKey.GroupID, sessionKey, reqModel, excludedAccountIDs, "", int64(0)) // Gemini 不使用会话限制
		if err == nil && requireOriginalAccount && selection.Account.ID != sessionBoundAccountID {
			if selection.Acquired && selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}
			err = service.ErrNoAvailableAccounts
		}
		if err != nil {
			// 选号期间取消不能改写成容量不足，也不能开始下一次上游请求。
			if failoverClientGone(c) {
				return
			}
			if previousInteractionID != "" {
				googleError(c, http.StatusServiceUnavailable, "Previous interaction account is unavailable")
				return
			}
			if skippedIncompatible && fs.LastFailoverErr == nil && fs.SwitchCount == 0 {
				googleError(c, http.StatusBadRequest, "No compatible Gemini accounts available for Interactions API")
				return
			}
			if cachedContentBinding != nil {
				if fs.LastFailoverErr != nil {
					h.handleGeminiCachedContentFailoverExhausted(c, fs.LastFailoverErr)
					return
				}
				markOpsRoutingCapacityLimited(c)
				googleError(c, http.StatusServiceUnavailable, geminiCachedContentUnavailableMessage)
				return
			}
			if len(fs.FailedAccountIDs) == 0 {
				if handleGeminiGroupModelUnsupportedError(c, err) {
					return
				}
				cls := classifyNoAccountErrorFromGin(c, h.gatewayService, apiKey, reqModel, reqModel, service.PlatformGemini)
				if !cls.ModelNotFound {
					markOpsRoutingCapacityLimitedIfNoAvailable(c, err)
				}
				message := cls.Message
				if !cls.ModelNotFound {
					message = "No available Gemini accounts: " + err.Error()
				}
				googleError(c, cls.Status, message)
				return
			}
			if fs.LastFailoverErr == nil && slotRetry.writeExhausted(func(status int, _, _, message string) {
				markOpsRoutingCapacityLimited(c)
				googleError(c, status, message)
			}) {
				return
			}
			action := fs.HandleSelectionExhausted(c.Request.Context())
			switch action {
			case FailoverContinue:
				ctx := service.WithSingleAccountRetry(c.Request.Context(), true, h.metadataBridgeEnabled())
				c.Request = c.Request.WithContext(ctx)
				continue
			case FailoverCanceled:
				failoverClientGone(c)
				return
			default: // FailoverExhausted
				h.handleGeminiFailoverExhausted(c, fs.LastFailoverErr)
				return
			}
		}
		account := selection.Account
		if interactions && !service.IsGeminiInteractionsSupportedAccount(account) {
			if selection.Acquired && selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}
			skippedIncompatible = true
			fs.FailedAccountIDs[account.ID] = struct{}{}
			continue
		}
		if account.Platform == service.PlatformAntigravity && !service.IsAntigravityGeminiAccountModel(c.Request.Context(), account, modelName) {
			if selection.Acquired && selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}
			googleError(c, http.StatusBadRequest, "Requested model does not support the Gemini protocol")
			return
		}
		setOpsSelectedAccount(c, account.ID, account.Platform)

		// 检测账号切换：如果粘性会话绑定的账号与当前选择的账号不同，清除 thoughtSignature
		// 注意：Gemini 原生 API 的 thoughtSignature 与具体上游账号强相关；跨账号透传会导致 400。
		if !interactions && sessionBoundAccountID > 0 && sessionBoundAccountID != account.ID {
			reqLog.Info("gemini.sticky_session_account_switched",
				zap.Int64("from_account_id", sessionBoundAccountID),
				zap.Int64("to_account_id", account.ID),
				zap.Bool("clean_thought_signature", service.GeminiNativeAllowsDummyThoughtSignature(account, modelName, body)),
			)
			sessionRequiresCleanForGemini = true
			sessionBoundAccountID = account.ID
		} else if sessionKey != "" && sessionBoundAccountID == 0 && !cleanedForUnknownBinding && bytes.Contains(body, []byte(`"thoughtSignature"`)) {
			// 无缓存绑定但请求里已有 thoughtSignature：常见于缓存丢失/TTL 过期后，客户端继续携带旧签名。
			// 为避免第一次转发就 400，这里做一次确定性清理，让新账号重新生成签名链路。
			reqLog.Info("gemini.sticky_session_binding_missing",
				zap.Bool("clean_thought_signature", service.GeminiNativeAllowsDummyThoughtSignature(account, modelName, body)),
			)
			sessionRequiresCleanForGemini = true
			cleanedForUnknownBinding = true
			sessionBoundAccountID = account.ID
		} else if sessionBoundAccountID == 0 {
			// 记录本次请求中首次选择到的账号，便于同一请求内 failover 时检测切换。
			sessionBoundAccountID = account.ID
		}

		// 4) account concurrency slot
		accountReleaseFunc := selection.ReleaseFunc
		if !selection.Acquired {
			if selection.WaitPlan == nil {
				markOpsRoutingCapacityLimited(c)
				googleError(c, http.StatusServiceUnavailable, "No available Gemini accounts")
				return
			}
			accountWaitCounted := false
			canWait, err := geminiConcurrency.IncrementAccountWaitCount(c.Request.Context(), account.ID, selection.WaitPlan.MaxWaiting)
			if err != nil {
				reqLog.Warn("gemini.account_wait_counter_increment_failed", zap.Int64("account_id", account.ID), zap.Error(err))
			} else if !canWait {
				reqLog.Info("gemini.account_wait_queue_full",
					zap.Int64("account_id", account.ID),
					zap.Int("max_waiting", selection.WaitPlan.MaxWaiting),
				)
				slotRetry.excluded = fs.FailedAccountIDs
				if slotRetry.handleCapacity(c, account.ID, http.StatusTooManyRequests, gatewayQueueFullCode, "Too many pending requests, please retry later") {
					continue
				}
				googleError(c, http.StatusTooManyRequests, "Too many pending requests, please retry later")
				return
			}
			if err == nil && canWait {
				accountWaitCounted = true
			}
			defer func() {
				if accountWaitCounted {
					geminiConcurrency.DecrementAccountWaitCount(c.Request.Context(), account.ID)
				}
			}()

			accountReleaseFunc, err = geminiConcurrency.AcquireAccountSlotWithWaitTimeout(
				c,
				account.ID,
				selection.WaitPlan.MaxConcurrency,
				slotRetry.waitTimeout(selection.WaitPlan.Timeout),
				stream,
				&streamStarted,
			)
			if err != nil {
				reqLog.Warn("gemini.account_slot_acquire_failed", zap.Int64("account_id", account.ID), zap.Error(err))
				// 在下一次选号前释放当前等待计数，不能等整个请求结束才回收。
				if accountWaitCounted {
					geminiConcurrency.DecrementAccountWaitCount(c.Request.Context(), account.ID)
					accountWaitCounted = false
				}
				if failoverClientGone(c) {
					return
				}
				status, _, code, message := concurrencyErrorResponse(err, "account")
				slotRetry.excluded = fs.FailedAccountIDs
				if slotRetry.handleCapacity(c, account.ID, status, code, message) {
					continue
				}
				// 本地并发服务故障保留503，仅真实满槽或等待超时返回429。
				googleErrorWithType(c, status, googleClientErrorType(status), code, message)
				return
			}
			if accountWaitCounted {
				geminiConcurrency.DecrementAccountWaitCount(c.Request.Context(), account.ID)
				accountWaitCounted = false
			}

		}
		// 账号槽位/等待计数需要在超时或断开时安全回收
		accountReleaseFunc = wrapReleaseOnDone(c.Request.Context(), accountReleaseFunc)

		if decision := selectedAccountBlock(c, pendingModeration, account.ID, accountReleaseFunc); decision != nil {
			if streamStarted {
				service.MarkOpsStreamError(c, contentModerationErrorCode(decision), decision.Message, contentModerationStatus(decision))
				c.SSEvent("", gin.H{"error": gin.H{"code": contentModerationStatus(decision), "message": decision.Message, "status": googleapi.HTTPStatusToGoogleStatus(contentModerationStatus(decision))}})
				c.Writer.Flush()
			} else {
				googleError(c, contentModerationStatus(decision), decision.Message)
			}
			return
		}

		attemptBody := body
		if sessionRequiresCleanForGemini && service.GeminiNativeAllowsDummyThoughtSignature(account, modelName, body) {
			attemptBody = service.CleanGeminiNativeThoughtSignatures(body)
		}

		// 5) forward (根据平台分流)
		var result *service.ForwardResult
		requestCtx := c.Request.Context()
		if fs.SwitchCount > 0 {
			requestCtx = service.WithAccountSwitchCount(requestCtx, fs.SwitchCount, h.metadataBridgeEnabled())
		}
		sessionGroupID := derefGroupID(apiKey.GroupID)
		var interactionID string
		if interactions {
			result, interactionID, err = h.geminiCompatService.ForwardInteractions(requestCtx, c, account, modelName, stream, body)
		} else if account.Platform == service.PlatformAntigravity && account.Type != service.AccountTypeAPIKey {
			result, err = h.antigravityGatewayService.ForwardGemini(
				requestCtx,
				c,
				account,
				modelName,
				action,
				stream,
				attemptBody,
				hasBoundSession,
				service.WithForwardGeminiSession(sessionGroupID, sessionKey),
			)
		} else {
			result, err = h.geminiCompatService.ForwardNative(requestCtx, c, account, modelName, action, stream, attemptBody)
		}
		if accountReleaseFunc != nil {
			accountReleaseFunc()
		}
		// Gemini 客户端取消且尚无可结算结果时静默结束，不把本地断连记作账号失败。
		// 已收集用量的中断由转发层返回 result，仍继续下方结算。
		if account.Platform == service.PlatformGemini && err != nil && result == nil && errors.Is(c.Request.Context().Err(), context.Canceled) {
			failoverClientGone(c)
			return
		}
		unbilledUpstreamFailure := err == nil && smartRoutingGeminiFailureWithoutUsage(c, apiKey, result)
		// HTTP 200 的带内错误也属于失败，普通 Key 与智能路由必须使用同一调度健康标准。
		semanticFailure, hasSemanticFailure := service.GetOpsStreamError(c)
		upstreamFailed := hasSemanticFailure && semanticFailure.CountTowardsSLA && !semanticFailure.RequestScoped
		h.gatewayService.ReportAdvancedAccountScheduleResult(selection, account.ID, err == nil && !upstreamFailed, result)
		if err != nil {
			var failoverErr *service.UpstreamFailoverError
			if errors.As(err, &failoverErr) {
				failoverAction := fs.HandleFailoverError(c.Request.Context(), h.gatewayService, account.ID, account.Platform, account.GetPoolModeRetryCount(), failoverErr)
				switch failoverAction {
				case FailoverContinue:
					h.gatewayService.RecordAdvancedAccountSwitch(selection)
					continue
				case FailoverExhausted:
					if cachedContentBinding != nil {
						h.handleGeminiCachedContentFailoverExhausted(c, fs.LastFailoverErr)
						return
					}
					h.handleGeminiFailoverExhausted(c, fs.LastFailoverErr)
					return
				case FailoverCanceled:
					failoverClientGone(c)
					return
				}
			}
			// ForwardNative already wrote the response
			reqLog.Error("gemini.forward_failed", zap.Int64("account_id", account.ID), zap.Error(err))
			return
		}
		// 原生 HTTP 200 错误信封已被智能写入器暂存，不能安排零用量成功结算关闭换组窗口。
		// 有输出时写入器仍禁止重放；有实际计量时继续现有结算，避免丢失上游成本。
		if unbilledUpstreamFailure {
			return
		}

		// 捕获请求信息（用于异步记录，避免在 goroutine 中访问 gin.Context）
		userAgent := c.GetHeader("User-Agent")
		clientIP := ip.GetClientIP(c)

		if !upstreamFailed {
			if bindErr := h.gatewayService.CommitSuccessfulSticky(c.Request.Context(), selection, sessionKey); bindErr != nil {
				reqLog.Warn("gateway.bind_sticky_session_failed", zap.Int64("account_id", account.ID), zap.Error(bindErr))
			}
		}

		if !upstreamFailed && interactionID != "" {
			bindCtx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 5*time.Second)
			bindErr := h.gatewayService.BindStickySession(bindCtx, apiKey.GroupID, geminiInteractionStickyKey(apiKey.ID, interactionID), account.ID)
			cancel()
			if bindErr != nil {
				reqLog.Warn("gemini.interaction_binding_failed", zap.Int64("account_id", account.ID), zap.Error(bindErr))
			}
		}

		// 保存 Gemini 内容摘要会话（用于 Fallback 匹配）
		if !upstreamFailed && useDigestFallback && geminiDigestChain != "" && geminiPrefixHash != "" {
			if err := h.gatewayService.SaveGeminiSession(
				c.Request.Context(),
				derefGroupID(apiKey.GroupID),
				geminiPrefixHash,
				geminiDigestChain,
				geminiSessionUUID,
				account.ID,
				matchedDigestChain,
			); err != nil {
				reqLog.Warn("gemini.digest_session_save_failed", zap.Int64("account_id", account.ID), zap.Error(err))
			}
		}

		// 使用量记录通过有界 worker 池提交，避免请求热路径创建无界 goroutine。
		requestPayloadHash := service.HashUsageRequestPayload(attemptBody)
		inboundEndpoint := GetInboundEndpoint(c)
		upstreamEndpoint := GetUpstreamEndpoint(c, account.Platform)
		// ForceCacheBilling 提前拍成标量，避免 worker 闭包保活 failover 状态里的响应体。
		forceCacheBilling := fs.ForceCacheBillingFor(account.ID)
		quotaPlatform := service.QuotaPlatform(c.Request.Context(), apiKey)
		clientSessionID := service.ExtractClientSessionID(c)
		h.submitUsageRecordTask(c, func(ctx context.Context) {
			// 长上下文阶梯由价格目录驱动，统一计费路径会根据模型与分组开关处理。
			if err := h.gatewayService.RecordUsage(ctx, &service.RecordUsageInput{
				Result:             result,
				QuotaPlatform:      quotaPlatform,
				APIKey:             apiKey,
				User:               apiKey.User,
				Account:            account,
				Subscription:       subscription,
				InboundEndpoint:    inboundEndpoint,
				UpstreamEndpoint:   upstreamEndpoint,
				UserAgent:          userAgent,
				IPAddress:          clientIP,
				RequestPayloadHash: requestPayloadHash,
				RequestBody:        body,
				ForceCacheBilling:  forceCacheBilling,
				APIKeyService:      h.apiKeyService,
				ClientSessionID:    clientSessionID,
				ChannelUsageFields: channelMapping.ToUsageFields(reqModel, result.UpstreamModel),
			}); err != nil {
				logger.L().With(
					zap.String("component", "handler.gemini_v1beta.models"),
					zap.Int64("user_id", authSubject.UserID),
					zap.Int64("api_key_id", apiKey.ID),
					zap.Any("group_id", apiKey.GroupID),
					zap.String("model", modelName),
					zap.Int64("account_id", account.ID),
				).Error("gemini.record_usage_failed", zap.Error(err))
			}
		})
		reqLog.Debug("gemini.request_completed",
			zap.Int64("account_id", account.ID),
			zap.Int("switch_count", fs.SwitchCount),
		)
		return
	}
}

// smartRoutingGeminiFailureWithoutUsage 仅跳过真实带内失败的零用量成功后处理。
// 请求级策略拒绝不借用历史错误；普通 Key 同样不能将上游带内失败伪记为零费用成功。
func smartRoutingGeminiFailureWithoutUsage(c *gin.Context, key *service.APIKey, result *service.ForwardResult) bool {
	if key == nil || result == nil {
		return false
	}
	failure, exists := service.GetOpsStreamError(c)
	if !exists || failure.RequestScoped || failure.UpstreamStatus < http.StatusBadRequest || failure.UpstreamStatus > 599 || len(failure.UpstreamErrors) == 0 {
		return false
	}
	latest := failure.UpstreamErrors[len(failure.UpstreamErrors)-1]
	if latest == nil || latest.UpstreamStatusCode != failure.UpstreamStatus {
		return false
	}
	usage := result.Usage
	return usage.InputTokens == 0 && usage.OutputTokens == 0 && usage.CacheCreationInputTokens == 0 &&
		usage.CacheReadInputTokens == 0 && usage.CacheCreation5mTokens == 0 && usage.CacheCreation1hTokens == 0 &&
		usage.ImageOutputTokens == 0 && result.ImageCount == 0 && len(result.ImageOutputSizes) == 0 &&
		len(result.ImageSizeBreakdown) == 0 && !result.HasSearchUsage() && result.AudioUsage == nil
}

func parseGeminiModelAction(rest string) (model string, action string, err error) {
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", "", &pathParseError{"missing path"}
	}

	// Standard: {model}:{action}
	if i := strings.Index(rest, ":"); i > 0 && i < len(rest)-1 {
		return rest[:i], rest[i+1:], nil
	}

	// Fallback: {model}/{action}
	if i := strings.Index(rest, "/"); i > 0 && i < len(rest)-1 {
		return rest[:i], rest[i+1:], nil
	}

	return "", "", &pathParseError{"invalid model action path"}
}

func (h *GatewayHandler) handleGeminiFailoverExhausted(c *gin.Context, failoverErr *service.UpstreamFailoverError) {
	if failoverErr == nil {
		googleError(c, http.StatusBadGateway, "Upstream request failed")
		return
	}

	statusCode := failoverErr.StatusCode
	responseBody := failoverErr.ResponseBody

	// 先检查透传规则
	if h.errorPassthroughService != nil && len(responseBody) > 0 {
		if rule := h.errorPassthroughService.MatchRule(service.PlatformGemini, statusCode, responseBody); rule != nil {
			// 确定响应状态码
			respCode := statusCode
			if !rule.PassthroughCode && rule.ResponseCode != nil {
				respCode = *rule.ResponseCode
			}

			// 确定响应消息
			msg := service.ExtractUpstreamErrorMessage(responseBody)
			if !rule.PassthroughBody && rule.CustomMessage != nil {
				msg = *rule.CustomMessage
			}

			if rule.SkipMonitoring {
				c.Set(service.OpsSkipPassthroughKey, true)
			}

			// 按透传规则改写的是上游错误，不登记本地错误类型。
			googleErrorWithType(c, respCode, "", "", msg)
			return
		}
	}

	// 记录原始上游状态码，以便 ops 错误日志捕获真实的上游错误
	upstreamMsg := service.ExtractUpstreamErrorMessage(responseBody)
	service.SetOpsUpstreamError(c, statusCode, upstreamMsg, "")

	// 使用默认的错误映射
	status, message := mapGeminiUpstreamError(statusCode)
	googleError(c, status, message)
}

func mapGeminiUpstreamError(statusCode int) (int, string) {
	switch statusCode {
	case 401:
		return http.StatusBadGateway, "Upstream authentication failed, please contact administrator"
	case 403:
		return http.StatusBadGateway, "Upstream access forbidden, please contact administrator"
	case 429:
		return http.StatusTooManyRequests, "Upstream rate limit exceeded, please retry later"
	case 529:
		return http.StatusServiceUnavailable, "Upstream service overloaded, please retry later"
	case 500, 502, 503, 504:
		return http.StatusBadGateway, "Upstream service temporarily unavailable"
	default:
		return http.StatusBadGateway, "Upstream request failed"
	}
}

type pathParseError struct{ msg string }

func (e *pathParseError) Error() string { return e.msg }

// googleError 以 Google 错误格式回写网关产生的错误，并按状态码向 ops 登记错误类型：
// 4xx 为客户端请求问题，其余状态码不登记（按平台错误统计）。
func googleError(c *gin.Context, status int, message string) {
	googleErrorWithType(c, status, googleClientErrorType(status), "", message)
}

// googlePlatformError 以 Google 错误格式回写由平台侧原因（如管理员未完成配置）导致的错误，ops 按平台错误统计。
func googlePlatformError(c *gin.Context, status int, message string) {
	googleErrorWithType(c, status, "", "", message)
}

// googleErrorWithType 以 Google 错误格式回写错误，并向 ops 登记错误类型与错误码（Google 错误体没有 type 字段），
// 与 Claude / OpenAI 格式错误同口径分类；errType 为空时不登记。
func googleErrorWithType(c *gin.Context, status int, errType, code, message string) {
	service.SetOpsLocalErrorType(c, errType, code)
	c.JSON(status, gin.H{
		"error": gin.H{
			"code":    status,
			"message": message,
			"status":  googleapi.HTTPStatusToGoogleStatus(status),
		},
	})
}

// handleGeminiGroupModelUnsupportedError 将分组模型限制转换为 Google API 风格错误。
func handleGeminiGroupModelUnsupportedError(c *gin.Context, err error) bool {
	var modelErr *service.GroupModelUnsupportedError
	if !errors.As(err, &modelErr) {
		return false
	}
	service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
	googleError(c, http.StatusForbidden, modelErr.Error())
	return true
}

func writeUpstreamResponse(c *gin.Context, res *service.UpstreamHTTPResult) {
	if res == nil {
		googleError(c, http.StatusBadGateway, "Empty upstream response")
		return
	}
	for k, vv := range res.Headers {
		// Avoid overriding content-length and hop-by-hop headers.
		if strings.EqualFold(k, "Content-Length") || strings.EqualFold(k, "Transfer-Encoding") || strings.EqualFold(k, "Connection") {
			continue
		}
		for _, v := range vv {
			c.Writer.Header().Add(k, v)
		}
	}
	contentType := res.Headers.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}
	c.Data(res.StatusCode, contentType, res.Body)
}

func shouldFallbackGeminiModels(res *service.UpstreamHTTPResult) bool {
	if res == nil {
		return true
	}
	if res.StatusCode != http.StatusUnauthorized && res.StatusCode != http.StatusForbidden {
		return false
	}
	if strings.Contains(strings.ToLower(res.Headers.Get("Www-Authenticate")), "insufficient_scope") {
		return true
	}
	if strings.Contains(strings.ToLower(string(res.Body)), "insufficient authentication scopes") {
		return true
	}
	if strings.Contains(strings.ToLower(string(res.Body)), "access_token_scope_insufficient") {
		return true
	}
	return false
}

func shouldFallbackGeminiModel(modelName string, res *service.UpstreamHTTPResult) bool {
	if shouldFallbackGeminiModels(res) {
		return true
	}
	if res == nil || res.StatusCode != http.StatusNotFound {
		return false
	}
	return gemini.HasFallbackModel(modelName)
}

// extractGeminiCLISessionHash 从 Gemini CLI 请求中提取会话标识。
// 组合 x-gemini-api-privileged-user-id header 和请求体中的 tmp 目录哈希。
//
// 会话标识生成策略：
//  1. 从请求体中提取 tmp 目录哈希（64位十六进制）
//  2. 从 header 中提取 privileged-user-id（UUID）
//  3. 组合两者生成 SHA256 哈希作为最终的会话标识
//
// 如果找不到 tmp 目录哈希，返回空字符串（不使用粘性会话）。
//
// extractGeminiCLISessionHash extracts session identifier from Gemini CLI requests.
// Combines x-gemini-api-privileged-user-id header with tmp directory hash from request body.
func extractGeminiCLISessionHash(c *gin.Context, body []byte) string {
	// 1. 从请求体中提取 tmp 目录哈希
	match := geminiCLITmpDirRegex.FindSubmatch(body)
	if len(match) < 2 {
		return "" // 没有找到 tmp 目录，不使用粘性会话
	}
	tmpDirHash := string(match[1])

	// 2. 提取 privileged-user-id
	privilegedUserID := strings.TrimSpace(c.GetHeader("x-gemini-api-privileged-user-id"))

	// 3. 组合生成最终的 session hash
	if privilegedUserID != "" {
		// 组合两个标识符：privileged-user-id + tmp 目录哈希
		combined := privilegedUserID + ":" + tmpDirHash
		hash := sha256.Sum256([]byte(combined))
		return hex.EncodeToString(hash[:])
	}

	// 如果没有 privileged-user-id，直接使用 tmp 目录哈希
	return tmpDirHash
}

// truncateDigestChain 截断摘要链用于日志显示
func truncateDigestChain(chain string) string {
	if len(chain) <= 50 {
		return chain
	}
	return chain[:50] + "..."
}

// safeShortPrefix 返回字符串前 n 个字符；长度不足时返回原字符串。
// 用于日志展示，避免切片越界。
func safeShortPrefix(value string, n int) string {
	if n <= 0 || len(value) <= n {
		return value
	}
	return value[:n]
}

// derefGroupID 安全解引用 *int64，nil 返回 0
func derefGroupID(groupID *int64) int64 {
	if groupID == nil {
		return 0
	}
	return *groupID
}

func googleClientErrorType(status int) string {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	default:
		return ""
	}
}

// googleConcurrencyError 沿用现有并发限制分类并返回 Google 协议错误。
func googleConcurrencyError(c *gin.Context, err error, slotType string) {
	status, errType, code, message := concurrencyErrorResponse(err, slotType)
	googleErrorWithType(c, status, errType, code, message)
}

// declaredGeminiModels 在分组内每个可调度 Gemini 账号都声明了模型映射时，返回与 /v1/models 同一解析链路的模型；
// 解析结果为空、查询失败或有账号未声明映射时返回 false，由调用方回落到原有的选号透传。
func (h *GatewayHandler) declaredGeminiModels(c *gin.Context, apiKey *service.APIKey) ([]string, bool) {
	if h.gatewayService == nil || h.geminiCompatService == nil || apiKey == nil || apiKey.Group == nil || apiKey.Group.Platform != service.PlatformGemini {
		return nil, false
	}
	declared, err := h.geminiCompatService.AllGeminiAccountsDeclareModels(c.Request.Context(), apiKey.GroupID)
	if err != nil || !declared {
		return nil, false
	}
	models := service.RequestableModelIDs(h.gatewayService.ResolveRequestableModels(c.Request.Context(), apiKey.GroupID, service.PlatformGemini).Models)
	if len(models) == 0 {
		return nil, false
	}
	return models, true
}

// antigravityGeminiModels 从当前分组可请求目录保留映射到 Gemini 的型号。
func (h *GatewayHandler) antigravityGeminiModels(c *gin.Context, apiKey *service.APIKey) []string {
	if h.gatewayService == nil || apiKey.Group == nil {
		return nil
	}
	resolution := h.gatewayService.ResolveRequestableModels(c.Request.Context(), apiKey.GroupID, service.PlatformAntigravity)
	models := service.RequestableModelIDs(resolution.Models)
	if apiKey.Group.CustomModelsListEnabled() {
		models = filterModelsByCustomList(models, nil, apiKey.Group.ModelsListConfig.Models)
	}
	return h.gatewayService.FilterAntigravityGeminiModels(c.Request.Context(), apiKey.GroupID, models)
}

// 不在缓存键中暴露交互标识，按 API Key 隔离同组用户。
func geminiInteractionStickyKey(apiKeyID int64, interactionID string) string {
	return service.GeminiInteractionStickyKey(apiKeyID, interactionID)
}
