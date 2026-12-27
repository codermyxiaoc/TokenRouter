package service

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/pkg/antigravity"
	"github.com/TokenFlux/TokenRouter/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type antigravityCompatProtocol uint8

const (
	antigravityCompatChatCompletions antigravityCompatProtocol = iota
	antigravityCompatResponses
)

const (
	// AntigravityCredentialRejectedClientMessage 是可安全返回给客户端的认证修复提示。
	AntigravityCredentialRejectedClientMessage = "Antigravity rejected the OAuth credential after refresh; reauthorize the account and verify project_id"
	// AntigravityCredentialRejectedReason 标识上游拒绝已刷新 OAuth 凭据。
	AntigravityCredentialRejectedReason GatewayFailureReason = "antigravity_oauth_credential_rejected"
)

// antigravityCompatMaxTokens 限制兼容层发送给 Anthropic 上游的最大输出 token，
// 避免客户端的大数值超过 Antigravity 接口可接受的范围。
const antigravityCompatMaxTokens = 64000

type antigravityCompatRequest struct {
	protocol          antigravityCompatProtocol
	originalBody      []byte
	claudeBody        []byte
	originalModel     string
	clientStream      bool
	includeUsage      bool
	startTime         time.Time
	reasoningEffort   *string
	clientToolMapping apicompat.ResponsesClientToolMapping
}

type antigravityCompatUpstreamCall struct {
	request      antigravityCompatRequest
	ctx          context.Context
	billingModel string
	prefix       string
	proxyURL     string
	accessToken  string
	geminiBody   []byte
}

// ForwardAsChatCompletions 使用 Antigravity 原生 OAuth 账号转发 Chat Completions 请求。
func (s *AntigravityGatewayService) ForwardAsChatCompletions(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	_ *ParsedRequest,
) (*ForwardResult, error) {
	if err := s.validateAntigravityCompatAccount(c, account); err != nil {
		return nil, err
	}

	var request apicompat.ChatCompletionsRequest
	if json.Unmarshal(body, &request) != nil {
		return nil, s.writeAntigravityCompatError(c, http.StatusBadRequest, "invalid_request_error", "Failed to parse request body")
	}
	if strings.TrimSpace(request.Model) == "" {
		return nil, s.writeAntigravityCompatError(c, http.StatusBadRequest, "invalid_request_error", "model is required")
	}

	responsesRequest, err := apicompat.ChatCompletionsToResponsesForGeminiWithMinOutputTokens(
		&request,
		configuredMinOutputTokens(settingServiceConfig(s.settingService)),
	)
	if err != nil {
		if writeChatInputAudioValidationError(c, err) {
			return nil, err
		}
		return nil, s.writeAntigravityCompatError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
	}
	claudeRequest, err := convertAntigravityCompatResponsesToAnthropic(responsesRequest)
	if err != nil {
		return nil, s.writeAntigravityCompatError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
	}
	preserveChatCompletionTokenLimit(&request, claudeRequest)
	claudeRequest.Stream = request.Stream
	claudeBody, err := json.Marshal(claudeRequest)
	if err != nil {
		return nil, fmt.Errorf("marshal anthropic request: %w", err)
	}
	claudeBody = prepareAntigravityCompatTools(c, claudeBody)
	// 与实际发送共用目标模型解析，避免别名或思考档位改变后错放音频。
	thinkingEnabled := claudeRequest.Thinking != nil &&
		(claudeRequest.Thinking.Type == "enabled" || claudeRequest.Thinking.Type == "adaptive")
	modelCtx := withAntigravityThinkingLevel(WithThinkingEnabled(ctx, thinkingEnabled, false), geminiThinkingLevelFromClaudeBody(claudeBody, (*antigravity.ThinkingConfig)(claudeRequest.Thinking)))
	mappedModel := resolveFinalAntigravityModelKey(modelCtx, account, request.Model)
	if !strings.HasPrefix(strings.ToLower(mappedModel), "gemini-") {
		if err := responsesRequest.RejectChatInputAudio(); err != nil {
			writeChatInputAudioValidationError(c, err)
			return nil, err
		}
	}

	return s.forwardAntigravityCompat(ctx, c, account, antigravityCompatRequest{
		protocol:        antigravityCompatChatCompletions,
		originalBody:    body,
		claudeBody:      claudeBody,
		originalModel:   request.Model,
		clientStream:    request.Stream,
		includeUsage:    request.StreamOptions != nil && request.StreamOptions.IncludeUsage,
		startTime:       time.Now(),
		reasoningEffort: extractCCReasoningEffortFromBody(body),
	})
}

// ForwardAsResponses 使用 Antigravity 原生 OAuth 账号转发 Responses 请求。
func (s *AntigravityGatewayService) ForwardAsResponses(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	_ *ParsedRequest,
) (*ForwardResult, error) {
	if err := s.validateAntigravityCompatAccount(c, account); err != nil {
		return nil, err
	}

	adaptedBody, clientToolMapping, err := adaptResponsesClientToolsForAnthropic(body)
	if err != nil {
		return nil, s.writeAntigravityCompatError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
	}

	var request apicompat.ResponsesRequest
	if json.Unmarshal(adaptedBody, &request) != nil {
		return nil, s.writeAntigravityCompatError(c, http.StatusBadRequest, "invalid_request_error", "Failed to parse request body")
	}
	if strings.TrimSpace(request.Model) == "" {
		return nil, s.writeAntigravityCompatError(c, http.StatusBadRequest, "invalid_request_error", "model is required")
	}

	claudeRequest, err := convertAntigravityCompatResponsesToAnthropic(&request)
	if err != nil {
		return nil, s.writeAntigravityCompatError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
	}
	claudeRequest.Stream = request.Stream
	claudeBody, err := json.Marshal(claudeRequest)
	if err != nil {
		return nil, fmt.Errorf("marshal anthropic request: %w", err)
	}
	claudeBody = prepareAntigravityCompatTools(c, claudeBody)

	return s.forwardAntigravityCompat(ctx, c, account, antigravityCompatRequest{
		protocol:          antigravityCompatResponses,
		originalBody:      body,
		claudeBody:        claudeBody,
		originalModel:     request.Model,
		clientStream:      request.Stream,
		startTime:         time.Now(),
		reasoningEffort:   ExtractResponsesReasoningEffortFromBody(body),
		clientToolMapping: clientToolMapping,
	})
}

// Chat 和 Responses 共用此入口。通用转换会把系统块拼在一起，因此逐块识别身份开场句，
// 只改写指令和系统角色文本，保留普通消息、工具定义及参数原文。
// @project-doc docs/interfaces/antigravity_upstream.md#antigravity_protocol_dispatch
func convertAntigravityCompatResponsesToAnthropic(request *apicompat.ResponsesRequest) (*apicompat.AnthropicRequest, error) {
	// 保留调用方请求原文，按原始字节位置一次性应用所有系统提示词修改。
	normalized := *request
	normalized.Instructions = antigravity.NeutralizeSystemIdentity(request.Instructions)
	var edits []jsonSpanEdit
	collectNeutralized := func(text gjson.Result) {
		if text.Type != gjson.String {
			return
		}
		neutral := antigravity.NeutralizeSystemIdentity(text.String())
		if neutral == text.String() {
			return
		}
		if edit, ok := newJSONSpanEdit(text, string(appendSJSONString(nil, neutral))); ok {
			edits = append(edits, edit)
		}
	}
	if root := parseRawJSONView(request.Input); root.IsArray() {
		root.ForEach(func(_, item gjson.Result) bool {
			role := item.Get("role").String()
			if role != "system" && role != "developer" {
				return true
			}
			content := item.Get("content")
			if content.Type == gjson.String {
				collectNeutralized(content)
				return true
			}
			if !content.IsArray() {
				return true
			}
			content.ForEach(func(_, part gjson.Result) bool {
				switch part.Get("type").String() {
				case "text", "input_text", "output_text":
					collectNeutralized(part.Get("text"))
				}
				return true
			})
			return true
		})
	}
	if len(edits) > 0 {
		if rewritten, ok := applyJSONSpanEdits(request.Input, edits); ok {
			normalized.Input = rewritten
		}
	}
	return apicompat.ResponsesToAnthropicRequest(&normalized)
}

func (s *AntigravityGatewayService) validateAntigravityCompatAccount(c *gin.Context, account *Account) error {
	if account != nil && account.Platform == PlatformAntigravity && account.Type == AccountTypeOAuth {
		return nil
	}
	return s.writeAntigravityCompatError(
		c,
		http.StatusBadRequest,
		"invalid_request_error",
		"native OAuth account required for antigravity compatibility mode",
	)
}

func preserveChatCompletionTokenLimit(request *apicompat.ChatCompletionsRequest, claudeRequest *apicompat.AnthropicRequest) {
	if request == nil || claudeRequest == nil {
		return
	}
	limit := request.MaxTokens
	if request.MaxCompletionTokens != nil {
		limit = request.MaxCompletionTokens
	}
	if limit != nil && *limit > 0 {
		claudeRequest.MaxTokens = min(*limit, antigravityCompatMaxTokens)
	}
}

// prepareAntigravityCompatTools 保留 fork 的工具名混淆与缓存断点语义，并刷新回程映射。
func prepareAntigravityCompatTools(c *gin.Context, body []byte) []byte {
	rewrite := buildToolNameRewriteFromBody(body)
	if c != nil {
		// failover 可能复用同一个 gin.Context，因此即使本次不改名也要清除旧映射。
		c.Set(toolNameRewriteKey, rewrite)
	}
	return applyToolNameRewriteToBody(body, rewrite)
}

func (s *AntigravityGatewayService) forwardAntigravityCompat(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	request antigravityCompatRequest,
) (*ForwardResult, error) {
	call, err := s.prepareAntigravityCompatCall(ctx, c, account, request)
	if err != nil {
		return nil, err
	}

	result, err := s.antigravityRetryLoop(antigravityRetryLoopParams{
		ctx:             call.ctx,
		prefix:          call.prefix,
		account:         account,
		proxyURL:        call.proxyURL,
		accessToken:     call.accessToken,
		action:          "streamGenerateContent",
		body:            call.geminiBody,
		c:               c,
		httpUpstream:    s.httpUpstream,
		settingService:  s.settingService,
		accountRepo:     s.accountRepo,
		handleError:     s.handleUpstreamError,
		requestedModel:  request.originalModel,
		isStickySession: false,
		groupID:         0,
		sessionHash:     "",
	})
	if err != nil {
		return nil, s.handleAntigravityCompatTransportError(c, err)
	}

	return s.consumeAntigravityCompatResponse(call.ctx, c, account, call, result.resp)
}

func (s *AntigravityGatewayService) prepareAntigravityCompatCall(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	request antigravityCompatRequest,
) (*antigravityCompatUpstreamCall, error) {
	var claudeRequest antigravity.ClaudeRequest
	if json.Unmarshal(request.claudeBody, &claudeRequest) != nil {
		return nil, s.writeAntigravityCompatError(c, http.StatusBadRequest, "invalid_request_error", "Invalid request body")
	}

	thinkingEnabled := claudeRequest.Thinking != nil &&
		(claudeRequest.Thinking.Type == "enabled" || claudeRequest.Thinking.Type == "adaptive")
	modelCtx := withAntigravityThinkingLevel(WithThinkingEnabled(ctx, thinkingEnabled, false), geminiThinkingLevelFromClaudeBody(request.claudeBody, claudeRequest.Thinking))
	mappedModel := resolveFinalAntigravityModelKey(modelCtx, account, request.originalModel)
	if mappedModel == "" {
		MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalFeatureGate)
		message := fmt.Sprintf("model %s not in whitelist", request.originalModel)
		return nil, s.writeAntigravityCompatError(c, http.StatusForbidden, "permission_error", message)
	}
	if geminiImageGenerationDenied(c, nil, request.originalModel, mappedModel) {
		return nil, s.writeAntigravityCompatError(c, http.StatusBadRequest, "invalid_request_error", ImageGenerationPermissionMessage())
	}
	var imagePolicyErr error
	ctx, imagePolicyErr = prepareGeminiImageAttempt(modelCtx, c, s.imageCooldownStore(), account, nil, mappedModel, request.originalModel)
	if imagePolicyErr != nil {
		return nil, imagePolicyErr
	}
	if s.tokenProvider == nil {
		return nil, s.writeAntigravityCompatError(c, http.StatusBadGateway, "api_error", "Antigravity token provider not configured")
	}
	accessToken, err := s.tokenProvider.GetAccessToken(ctx, account)
	if err != nil {
		return nil, &UpstreamFailoverError{
			StatusCode:   http.StatusBadGateway,
			ResponseBody: []byte(`{"error":{"type":"authentication_error","message":"Failed to get upstream access token"},"type":"error"}`),
		}
	}

	projectID, err := resolveAntigravityProjectID(account)
	if err != nil {
		_ = s.writeAntigravityCompatError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	geminiBody, err := s.buildAntigravityCompatGeminiBody(modelCtx, request.claudeBody, &claudeRequest, projectID, mappedModel)
	if err != nil {
		return nil, s.writeAntigravityCompatError(c, http.StatusBadRequest, "invalid_request_error", "Invalid request")
	}

	request.reasoningEffort = ApplyThinkingEnabledFallback(request.reasoningEffort, request.originalBody, mappedModel)
	return &antigravityCompatUpstreamCall{
		request:      request,
		ctx:          ctx,
		billingModel: mappedModel,
		prefix:       logPrefix(getSessionID(c), account.Name),
		proxyURL:     antigravityCompatProxyURL(account),
		accessToken:  accessToken,
		geminiBody:   geminiBody,
	}, nil
}

func (s *AntigravityGatewayService) buildAntigravityCompatGeminiBody(
	ctx context.Context,
	claudeBody []byte,
	claudeRequest *antigravity.ClaudeRequest,
	projectID string,
	mappedModel string,
) ([]byte, error) {
	if strings.HasPrefix(strings.ToLower(mappedModel), "gemini-") {
		// 本项目注入身份补丁时不再二次处理归属头，转换阶段仅剥离严格匹配的首行。
		body, err := buildGeminiGenerateContent(claudeBody, mappedModel, false, stripClaudeBillingHeaderLine)
		if err != nil {
			return nil, err
		}
		body, err = enableMixedGeminiToolInvocations(body)
		if err != nil {
			return nil, err
		}
		body = ensureGeminiFunctionCallThoughtSignatures(body)
		// 与 Gemini 兼容入口一致，按 output_config.effort / thinking 写入 thinkingConfig。
		includeThoughts := claudeRequest != nil && claudeRequest.Stream
		if s.settingService != nil && s.settingService.cfg != nil && s.settingService.cfg.Gateway.AntigravityGeminiOmitIncludeThoughts {
			includeThoughts = false
		}
		body = applyGeminiCompatThinkingConfig(body, claudeBody, mappedModel, includeThoughts)
		body, err = injectIdentityPatchToGeminiRequest(body)
		if err != nil {
			return nil, err
		}
		if cleaned, cleanErr := cleanGeminiRequest(body); cleanErr == nil {
			body = cleaned
		}
		return s.wrapV1InternalRequest(projectID, mappedModel, body)
	}

	options := s.getClaudeTransformOptions(ctx)
	options.EnableIdentityPatch = true
	return antigravity.TransformClaudeToGeminiWithOptions(claudeRequest, projectID, mappedModel, options)
}

// enableMixedGeminiToolInvocations 保留客户端函数，去除 v1internal 不支持混用的内置搜索与执行。
func enableMixedGeminiToolInvocations(body []byte) ([]byte, error) {
	var request map[string]any
	// 保留未知数值字段精度，工具清理不能改写其它请求参数。
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.UseNumber()
	if err := decoder.Decode(&request); err != nil {
		return nil, err
	}

	tools, ok := request["tools"].([]any)
	if !ok || len(tools) == 0 {
		return body, nil
	}

	hasFunctionDeclarations := false
	for _, rawTool := range tools {
		tool, ok := rawTool.(map[string]any)
		if !ok {
			continue
		}
		declarations, hasFunctions := tool["functionDeclarations"].([]any)
		if hasFunctions && len(declarations) > 0 {
			hasFunctionDeclarations = true
			break
		}
	}
	if !hasFunctionDeclarations {
		return body, nil
	}

	filtered := make([]any, 0, len(tools))
	droppedBuiltin := false
	for _, rawTool := range tools {
		tool, ok := rawTool.(map[string]any)
		if !ok {
			filtered = append(filtered, rawTool)
			continue
		}
		if _, hasSearch := tool["googleSearch"]; hasSearch {
			delete(tool, "googleSearch")
			droppedBuiltin = true
		}
		if _, hasCodeExecution := tool["codeExecution"]; hasCodeExecution {
			delete(tool, "codeExecution")
			droppedBuiltin = true
		}
		if len(tool) == 0 {
			continue
		}
		filtered = append(filtered, tool)
	}
	if !droppedBuiltin {
		return body, nil
	}

	request["tools"] = filtered
	if toolConfig, ok := request["toolConfig"].(map[string]any); ok {
		delete(toolConfig, "includeServerSideToolInvocations")
		delete(toolConfig, "include_server_side_tool_invocations")
		if len(toolConfig) == 0 {
			delete(request, "toolConfig")
		}
	}
	return json.Marshal(request)
}

func antigravityCompatProxyURL(account *Account) string {
	if account.ProxyID == nil || account.Proxy == nil {
		return ""
	}
	return account.Proxy.URL()
}

func (s *AntigravityGatewayService) handleAntigravityCompatTransportError(c *gin.Context, err error) error {
	if ImageAttemptHasPolicy(c.Request.Context()) {
		var imageFailure *UpstreamFailoverError
		if errors.As(err, &imageFailure) || c.Request.Context().Err() != nil {
			return err
		}
	}

	if switchErr, ok := IsAntigravityAccountSwitchError(err); ok {
		return switchErr.failoverError()
	}
	if c.Request.Context().Err() != nil {
		return s.writeAntigravityCompatError(c, http.StatusBadGateway, "client_disconnected", "Client disconnected before upstream response")
	}
	return s.writeAntigravityCompatError(c, http.StatusBadGateway, "upstream_error", "Upstream request failed after retries")
}

func (s *AntigravityGatewayService) consumeAntigravityCompatResponse(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	call *antigravityCompatUpstreamCall,
	resp *http.Response,
) (*ForwardResult, error) {
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, s.handleAntigravityCompatHTTPError(ctx, c, account, call, resp)
	}

	requestID := resp.Header.Get("x-request-id")
	if requestID != "" {
		c.Header("x-request-id", requestID)
	}
	beginUpstreamResponseModelObservation(c)
	streamResult, err := s.consumeAntigravityCompatSuccess(c, call, resp)
	if err != nil {
		return nil, err
	}
	if streamResult.usage == nil {
		streamResult.usage = &ClaudeUsage{}
	}

	return &ForwardResult{
		RequestID:             requestID,
		UpstreamHeaders:       resp.Header,
		Usage:                 *streamResult.usage,
		Model:                 call.request.originalModel,
		UpstreamModel:         call.billingModel,
		UpstreamResponseModel: observedUpstreamResponseModel(c),
		Stream:                call.request.clientStream,
		Duration:              time.Since(call.request.startTime),
		FirstTokenMs:          streamResult.firstTokenMs,
		ReasoningEffort:       call.request.reasoningEffort,
		ClientDisconnect:      streamResult.clientDisconnect,
	}, nil
}

func (s *AntigravityGatewayService) consumeAntigravityCompatSuccess(
	c *gin.Context,
	call *antigravityCompatUpstreamCall,
	resp *http.Response,
) (*antigravityStreamResult, error) {
	if call.request.clientStream {
		if call.request.protocol == antigravityCompatChatCompletions {
			return s.handleChatCompletionsStreamingFromAntigravity(
				c,
				resp,
				call.request.startTime,
				call.request.originalModel,
				call.request.includeUsage,
			)
		}
		return s.handleResponsesStreamingFromAntigravity(
			c,
			resp,
			call.request.startTime,
			call.request.originalModel,
			call.request.clientToolMapping,
		)
	}

	if call.request.protocol == antigravityCompatChatCompletions {
		return s.handleChatCompletionsNonStreamingFromAntigravity(c, resp, call.request.startTime, call.request.originalModel)
	}
	return s.handleResponsesNonStreamingFromAntigravity(
		c,
		resp,
		call.request.startTime,
		call.request.originalModel,
		call.request.clientToolMapping,
	)
}

func (s *AntigravityGatewayService) handleAntigravityCompatHTTPError(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	call *antigravityCompatUpstreamCall,
	resp *http.Response,
) error {
	body := s.readUpstreamErrorBody(resp)
	s.handleUpstreamErrorAfterRetryLoop(
		ctx,
		c,
		call.prefix,
		account,
		resp.StatusCode,
		resp.Header,
		body,
		call.request.originalModel,
		0,
		"",
		false,
	)
	if s.shouldFailoverUpstreamError(resp.StatusCode) {
		message := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractAntigravityErrorMessage(body)))
		event := OpsUpstreamErrorEvent{
			Platform:           account.Platform,
			AccountID:          account.ID,
			AccountName:        account.Name,
			UpstreamStatusCode: resp.StatusCode,
			UpstreamRequestID:  resp.Header.Get("x-request-id"),
			Kind:               "failover",
			Message:            message,
			Detail:             s.getUpstreamErrorDetail(body),
		}
		if resp.StatusCode == http.StatusUnauthorized {
			event.Stage = string(GatewayFailureStageAccountAuth)
			event.Scope = string(GatewayFailureScopeAccount)
			event.Reason = string(AntigravityCredentialRejectedReason)
			appendOpsUpstreamError(c, event)
			return antigravityCredentialRejectedError(resp, body)
		}
		appendOpsUpstreamError(c, event)
		return &UpstreamFailoverError{
			StatusCode:      resp.StatusCode,
			ResponseBody:    body,
			ResponseHeaders: resp.Header.Clone(),
		}
	}
	return s.writeMappedAntigravityCompatError(c, account, resp.StatusCode, resp.Header.Get("x-request-id"), body)
}

func antigravityCredentialRejectedError(resp *http.Response, body []byte) *UpstreamFailoverError {
	return &UpstreamFailoverError{
		StatusCode:        resp.StatusCode,
		ResponseBody:      body,
		ResponseHeaders:   resp.Header.Clone(),
		Stage:             GatewayFailureStageAccountAuth,
		Scope:             GatewayFailureScopeAccount,
		Reason:            AntigravityCredentialRejectedReason,
		NextAccountAction: NextAccountRetry,
		ClientStatusCode:  http.StatusBadGateway,
		ClientMessage:     AntigravityCredentialRejectedClientMessage,
	}
}

func (s *AntigravityGatewayService) writeAntigravityCompatError(
	c *gin.Context,
	status int,
	errType string,
	message string,
) error {
	// 组合池从 OpenAI 委派链换号而来时，心跳可能已提交 SSE 响应头。
	if gatewaySSEStarted(c) {
		writeGatewayCCError(c, status, errType, message)
		return errors.New(message)
	}
	MarkResponseCommitted(c)
	c.JSON(status, gin.H{
		"error": gin.H{
			"message": message,
			"type":    errType,
			"param":   nil,
			"code":    nil,
		},
	})
	return errors.New(message)
}

func (s *AntigravityGatewayService) writeMappedAntigravityCompatError(
	c *gin.Context,
	account *Account,
	upstreamStatus int,
	upstreamRequestID string,
	body []byte,
) error {
	MarkResponseCommitted(c)
	message := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractAntigravityErrorMessage(body)))
	setOpsUpstreamError(c, upstreamStatus, message, s.getUpstreamErrorDetail(body))
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: upstreamStatus,
		UpstreamRequestID:  upstreamRequestID,
		Kind:               "http_error",
		Message:            message,
	})
	if gatewaySSEStarted(c) {
		writeGatewayCCError(c, mapUpstreamStatusCode(upstreamStatus), "upstream_error", getPassthroughOrDefault(message, "Upstream request failed"))
		return fmt.Errorf("upstream error: %d %s", upstreamStatus, message)
	}
	c.JSON(mapUpstreamStatusCode(upstreamStatus), gin.H{
		"error": gin.H{
			"message": getPassthroughOrDefault(message, "Upstream request failed"),
			"type":    "upstream_error",
			"param":   nil,
			"code":    nil,
		},
	})
	return fmt.Errorf("upstream error: %d %s", upstreamStatus, message)
}

func (s *AntigravityGatewayService) handleChatCompletionsNonStreamingFromAntigravity(
	c *gin.Context,
	resp *http.Response,
	startTime time.Time,
	originalModel string,
) (*antigravityStreamResult, error) {
	claudeResponse, result, err := s.collectClaudeStreamResponse(c, resp, startTime, originalModel)
	if err != nil {
		return nil, s.mapAntigravityCompatCollectionError(c, err)
	}
	var anthropicResponse apicompat.AnthropicResponse
	if json.Unmarshal(claudeResponse, &anthropicResponse) != nil {
		return nil, s.writeAntigravityCompatError(c, http.StatusBadGateway, "upstream_error", "Failed to parse upstream response")
	}
	responsesResponse := apicompat.AnthropicToResponsesResponse(&anthropicResponse)
	chatResponse := apicompat.ResponsesToChatCompletions(responsesResponse, originalModel)
	payload, err := json.Marshal(chatResponse)
	if err != nil {
		return nil, s.writeAntigravityCompatError(c, http.StatusBadGateway, "upstream_error", "Failed to serialize upstream response")
	}
	payload = reverseToolNamesIfPresent(c, payload)
	c.Data(http.StatusOK, "application/json; charset=utf-8", payload)
	return result, nil
}

func (s *AntigravityGatewayService) handleResponsesNonStreamingFromAntigravity(
	c *gin.Context,
	resp *http.Response,
	startTime time.Time,
	originalModel string,
	clientToolMapping apicompat.ResponsesClientToolMapping,
) (*antigravityStreamResult, error) {
	claudeResponse, result, err := s.collectClaudeStreamResponse(c, resp, startTime, originalModel)
	if err != nil {
		return nil, s.mapAntigravityCompatCollectionError(c, err)
	}
	var anthropicResponse apicompat.AnthropicResponse
	if json.Unmarshal(claudeResponse, &anthropicResponse) != nil {
		return nil, s.writeAntigravityCompatError(c, http.StatusBadGateway, "upstream_error", "Failed to parse upstream response")
	}
	responsesResponse := apicompat.AnthropicToResponsesResponse(&anthropicResponse)
	responsesResponse.Model = originalModel
	payload, err := json.Marshal(responsesResponse)
	if err != nil {
		return nil, s.writeAntigravityCompatError(c, http.StatusBadGateway, "upstream_error", "Failed to serialize upstream response")
	}
	payload = reverseToolNamesIfPresent(c, payload)
	payload, _, err = apicompat.RestoreResponsesClientToolPayload(payload, clientToolMapping)
	if err != nil {
		return nil, s.writeAntigravityCompatError(c, http.StatusBadGateway, "upstream_error", "Failed to restore client tools")
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", payload)
	return result, nil
}

func (s *AntigravityGatewayService) mapAntigravityCompatCollectionError(c *gin.Context, err error) error {
	var failoverError *UpstreamFailoverError
	if errors.As(err, &failoverError) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, antigravity.ErrMalformedFunctionCall) {
		return s.writeAntigravityCompatError(c, http.StatusBadGateway, "malformed_function_call", err.Error())
	}
	if strings.Contains(err.Error(), "stream data interval timeout") {
		return s.writeAntigravityCompatError(c, http.StatusBadGateway, "upstream_timeout", "Upstream stream data interval timeout")
	}
	if errors.Is(err, bufio.ErrTooLong) {
		return s.writeAntigravityCompatError(c, http.StatusBadGateway, "response_too_large", "Upstream response line too long")
	}
	return s.writeAntigravityCompatError(c, http.StatusBadGateway, "upstream_error", "Failed to parse upstream response")
}
