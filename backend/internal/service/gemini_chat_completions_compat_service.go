package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/pkg/apicompat"
	"github.com/TokenFlux/TokenRouter/internal/pkg/geminicli"
	"github.com/TokenFlux/TokenRouter/internal/pkg/logger"
	"github.com/TokenFlux/TokenRouter/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type geminiOpenAICompatProtocol int

const (
	geminiOpenAICompatChatCompletions geminiOpenAICompatProtocol = iota
	geminiOpenAICompatResponses
)

// ForwardAsResponses 使用 Gemini 账号承接 OpenAI Responses 请求。
// 请求、重试和错误策略与 Chat Completions 共用同一套 Gemini 上游执行器。
func (s *GeminiMessagesCompatService) ForwardAsResponses(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	_ *ParsedRequest,
) (*ForwardResult, error) {
	startTime := time.Now()

	resolvedBody, items, store, prevID, err := s.resolveGeminiResponsesPreviousHistory(ctx, c, body)
	if err != nil {
		if errors.Is(err, ErrGeminiResponsesStateNotFound) {
			return nil, s.writeGeminiResponsesError(c, http.StatusBadRequest, "invalid_request_error", "previous_response_not_found", "previous_response_id", "Previous response not found.")
		}
		if prevID != "" {
			return nil, s.writeGeminiResponsesError(c, http.StatusServiceUnavailable, "api_error", "server_error", "", "Failed to load previous response state")
		}
		return nil, s.writeGeminiResponsesError(c, http.StatusBadRequest, "invalid_request_error", "", "input", err.Error())
	}
	var turn *geminiResponsesTurn
	if store {
		turn = &geminiResponsesTurn{ctx: ctx, items: items}
	}
	adaptedBody, clientToolMapping, err := adaptResponsesClientToolsForAnthropic(resolvedBody)
	if err != nil {
		return nil, s.writeGeminiOpenAICompatError(c, geminiOpenAICompatResponses, http.StatusBadRequest, "invalid_request_error", "Failed to adapt client tools")
	}
	var responsesReq apicompat.ResponsesRequest
	if err := json.Unmarshal(adaptedBody, &responsesReq); err != nil {
		return nil, s.writeGeminiOpenAICompatError(c, geminiOpenAICompatResponses, http.StatusBadRequest, "invalid_request_error", "Failed to parse request body")
	}
	if strings.TrimSpace(responsesReq.Model) == "" {
		return nil, s.writeGeminiOpenAICompatError(c, geminiOpenAICompatResponses, http.StatusBadRequest, "invalid_request_error", "model is required")
	}

	anthropicReq, err := apicompat.ResponsesToAnthropicRequest(&responsesReq)
	if err != nil {
		return nil, s.writeGeminiOpenAICompatError(c, geminiOpenAICompatResponses, http.StatusBadRequest, "invalid_request_error", err.Error())
	}
	anthropicReq.Stream = responsesReq.Stream
	claudeBody, err := json.Marshal(anthropicReq)
	if err != nil {
		return nil, fmt.Errorf("marshal responses compat request: %w", err)
	}

	return s.forwardClaudeBodyAsOpenAICompat(
		ctx,
		c,
		account,
		claudeBody,
		responsesReq.Model,
		responsesReq.Stream,
		false,
		startTime,
		body,
		geminiOpenAICompatResponses,
		clientToolMapping, turn,
	)
}

// ForwardAsChatCompletions 使用 Gemini 账号承接 OpenAI Chat Completions 请求。
// 客户端侧保持 Chat Completions 响应格式，上游请求走 Gemini 原生端点。
func (s *GeminiMessagesCompatService) ForwardAsChatCompletions(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
) (*ForwardResult, error) {
	startTime := time.Now()

	var ccReq apicompat.ChatCompletionsRequest
	if err := json.Unmarshal(body, &ccReq); err != nil {
		return nil, s.writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", "Failed to parse request body")
	}
	if strings.TrimSpace(ccReq.Model) == "" {
		return nil, s.writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", "model is required")
	}

	originalModel := ccReq.Model
	clientStream := ccReq.Stream
	includeUsage := ccReq.StreamOptions != nil && ccReq.StreamOptions.IncludeUsage

	// 历史推理内容不回传给 Gemini：Gemini 的思考连续性由 thoughtSignature 承载。
	dropChatHistoryReasoning(ccReq.Messages)

	responsesReq, err := apicompat.ChatCompletionsToResponsesForGeminiWithMinOutputTokens(
		&ccReq,
		configuredMinOutputTokens(s.cfg),
	)
	if err != nil {
		if writeChatInputAudioValidationError(c, err) {
			return nil, err
		}
		return nil, s.writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
	}

	// Gemini 账号也可通过别名映射到 Claude，按实际协议能力判断音频支持。
	if isClaudeAnthropicModel(resolveAccountMappedModelForForward(account, originalModel)) {
		if err := responsesReq.RejectChatInputAudio(); err != nil {
			writeChatInputAudioValidationError(c, err)
			return nil, err
		}
	}

	anthropicReq, err := apicompat.ResponsesToAnthropicRequest(responsesReq)
	if err != nil {
		return nil, s.writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
	}
	anthropicReq.Stream = clientStream

	claudeBody, err := json.Marshal(anthropicReq)
	if err != nil {
		return nil, fmt.Errorf("marshal chat completions compat request: %w", err)
	}

	return s.forwardClaudeBodyAsOpenAICompat(
		ctx,
		c,
		account,
		claudeBody,
		originalModel,
		clientStream,
		includeUsage,
		startTime,
		body,
		geminiOpenAICompatChatCompletions,
		apicompat.ResponsesClientToolMapping{}, nil,
	)
}

func (s *GeminiMessagesCompatService) forwardClaudeBodyAsOpenAICompat(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	claudeBody []byte,
	originalModel string,
	clientStream bool,
	includeUsage bool,
	startTime time.Time,
	originalBody []byte,
	protocol geminiOpenAICompatProtocol,
	clientToolMapping apicompat.ResponsesClientToolMapping,
	turn *geminiResponsesTurn,
) (*ForwardResult, error) {
	beginUpstreamResponseModelObservation(c)
	var req struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.Unmarshal(claudeBody, &req); err != nil {
		return nil, s.writeGeminiOpenAICompatError(c, protocol, http.StatusBadRequest, "invalid_request_error", "Failed to parse request body")
	}
	if strings.TrimSpace(req.Model) == "" {
		return nil, s.writeGeminiOpenAICompatError(c, protocol, http.StatusBadRequest, "invalid_request_error", "model is required")
	}

	// 两种 OpenAI 兼容入口都遵循 C -> U，OAuth 账号不能绕过账号映射。
	mappedModel := resolveAccountMappedModelForForward(account, req.Model)

	geminiReq, err := convertClaudeMessagesToGeminiGenerateContent(claudeBody, mappedModel)
	if err != nil {
		return nil, s.writeGeminiOpenAICompatError(c, protocol, http.StatusBadRequest, "invalid_request_error", err.Error())
	}
	if geminiImageGenerationDenied(c, geminiReq, originalModel, req.Model, mappedModel) {
		return nil, s.writeGeminiOpenAICompatError(c, protocol, http.StatusBadRequest, "invalid_request_error", ImageGenerationPermissionMessage())
	}
	var imagePolicyErr error
	ctx, imagePolicyErr = prepareGeminiImageAttempt(ctx, c, s.imageCooldownStore(), account, geminiReq, mappedModel, originalModel)
	if imagePolicyErr != nil {
		return nil, imagePolicyErr
	}
	geminiReq = ensureGeminiFunctionCallThoughtSignatures(geminiReq)
	geminiReq = applyGeminiCompatThinkingConfig(geminiReq, claudeBody, mappedModel, clientStream)
	// 从原请求恢复协议转换后丢失的结构化输出配置。
	formatPath := "response_format"
	if protocol == geminiOpenAICompatResponses {
		formatPath = "text.format"
	}
	if responseFormat := gjson.GetBytes(originalBody, formatPath); responseFormat.Exists() {
		geminiReq = applyGeminiChatResponseFormat(geminiReq, json.RawMessage(responseFormat.Raw), mappedModel)
	}

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	useUpstreamStream := clientStream
	if account.Type == AccountTypeOAuth && !clientStream && strings.TrimSpace(account.GetCredential("project_id")) != "" {
		useUpstreamStream = true
	}

	buildReq, requestIDHeader := s.buildGeminiChatCompletionsUpstreamRequestFunc(
		account,
		mappedModel,
		geminiReq,
		clientStream,
		useUpstreamStream,
	)

	var resp *http.Response
	var checkedPolicy *ErrorPolicyResult // 每次响应单独检查，最终处理复用结果。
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
			return nil, s.writeGeminiOpenAICompatError(c, protocol, http.StatusBadGateway, "upstream_error", err.Error())
		}
		requestIDHeader = idHeader

		resp, err = doGeminiImageAwareRequest(ctx, s.httpUpstream, upstreamReq, proxyURL, account, s.cache, mappedModel, GeminiImageAttemptOperation(geminiReq))
		if err != nil {
			return nil, s.handleUpstreamTransportError(ctx, c, account, err)
		}

		checked, rebuilt := s.checkErrorPolicyInLoop(ctx, account, resp, mappedModel)
		resp = rebuilt
		checkedPolicy = checked
		if checked != nil && *checked != ErrorPolicyNone {
			break
		}

		if resp.StatusCode >= 400 && !ImageAttemptHasPolicy(ctx) && s.shouldRetryGeminiUpstreamError(account, resp.StatusCode) {
			respBody := s.readUpstreamErrorBody(resp)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusForbidden && isGeminiInsufficientScope(resp.Header, respBody) {
				resp = &http.Response{
					StatusCode: resp.StatusCode,
					Header:     resp.Header.Clone(),
					Body:       io.NopCloser(bytes.NewReader(respBody)),
				}
				break
			}
			if resp.StatusCode == http.StatusTooManyRequests {
				s.handleGeminiUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody)
			}
			if attempt < maxAttempts {
				upstreamReqID := resp.Header.Get(requestIDHeader)
				if upstreamReqID == "" {
					upstreamReqID = resp.Header.Get("x-goog-request-id")
				}
				upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
				upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  upstreamReqID,
					Kind:               "retry",
					Message:            upstreamMsg,
				})
				logger.LegacyPrintf("service.gemini_chat_completions", "Gemini account %d: upstream status %d, retry %d/%d", account.ID, resp.StatusCode, attempt, maxAttempts)
				if err := sleepGeminiBackoff(ctx, attempt); err != nil {
					return nil, err
				}
				continue
			}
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

	// 转换与平台策略可调整档位，计费以实际 Gemini 请求为准。
	reasoningEffort := extractGeminiReasoningEffortFromBody(geminiReq)

	if resp.StatusCode >= 400 {
		respBody := s.readUpstreamErrorBody(resp)
		decision := s.applyGeminiUpstreamErrorPolicy(ctx, account, resp.StatusCode, resp.Header, respBody, mappedModel, checkedPolicy)
		evBody := unwrapIfNeeded(account.Type == AccountTypeOAuth, respBody)
		if decision.Policy == ErrorPolicyCustomSkipped || decision.Policy == ErrorPolicyPoolBypassed {
			if failoverErr := s.skippedErrorPolicyFailoverError(c, account, resp.StatusCode, respBody, requestID); failoverErr != nil {
				return nil, failoverErr
			}
			if decision.Policy == ErrorPolicyCustomSkipped {
				return nil, s.writeGeminiCustomCodeSkippedError(c, account, resp.StatusCode, requestID, respBody, func() {
					_ = s.writeChatCompletionsError(c, http.StatusInternalServerError, "api_error", geminiCustomCodeSkippedClientMessage)
				})
			}
			return nil, s.writeGeminiOpenAICompatMappedError(c, account, resp.StatusCode, requestID, evBody, protocol)
		}
		if decision.ShouldReturnGenericError() {
			genericBody := []byte(`{"error":{"message":"Upstream gateway error"}}`)
			return nil, s.writeGeminiOpenAICompatMappedError(c, account, http.StatusInternalServerError, requestID, genericBody, protocol)
		}

		msg400 := strings.ToLower(strings.TrimSpace(extractUpstreamErrorMessage(respBody)))
		googleConfigError := resp.StatusCode == http.StatusBadRequest && isGoogleProjectConfigError(msg400)
		if decision.ShouldFailover(account, resp.StatusCode, googleConfigError || isUpstreamModelNotFoundError(resp.StatusCode, respBody) || s.shouldFailoverGeminiUpstreamError(resp.StatusCode)) {
			upstreamMsg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(evBody)))
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
				Platform:           account.Platform,
				AccountID:          account.ID,
				AccountName:        account.Name,
				UpstreamStatusCode: resp.StatusCode,
				UpstreamRequestID:  requestID,
				Kind:               "failover",
				Message:            upstreamMsg,
				Reason:             upstreamModelNotFoundEventReason(resp.StatusCode, respBody),
			})
			return nil, &UpstreamFailoverError{
				StatusCode:             resp.StatusCode,
				ResponseBody:           evBody,
				RetryableOnSameAccount: decision.RetryableOnSameAccount(account, resp.StatusCode),
			}
		}

		return nil, s.writeGeminiOpenAICompatMappedError(c, account, resp.StatusCode, requestID, evBody, protocol)
	}

	if err := s.prepareGeminiResponseFailover(ctx, c, account, resp, mappedModel, requestID, useUpstreamStream, geminiReq); err != nil {
		return nil, err
	}
	var usage *ClaudeUsage
	var firstTokenMs *int
	clientDisconnect := false
	streamFinished := false
	if clientStream {
		streamRes, err := s.handleOpenAICompatStreamingResponseFromGemini(c, resp, startTime, originalModel, account.Type == AccountTypeOAuth, includeUsage, protocol, clientToolMapping, turn)
		if err != nil {
			return nil, err
		}
		usage = streamRes.usage
		firstTokenMs = streamRes.firstTokenMs
		clientDisconnect = streamRes.clientDisconnect
		streamFinished = streamRes.finished
	} else if useUpstreamStream {
		collected, usageObj, _, err := collectGeminiSSEObserved(resp.Body, account.Type == AccountTypeOAuth, func(raw []byte) {
			observeGeminiResponseModel(c, raw)
		})
		if err != nil {
			return nil, s.writeGeminiOpenAICompatError(c, protocol, http.StatusBadGateway, "upstream_error", "Failed to read upstream stream")
		}
		collectedBytes, _ := json.Marshal(collected)
		if protocol == geminiOpenAICompatResponses {
			responsesResp, usageObj2, convertErr := geminiResponseToResponses(collected, originalModel, collectedBytes, usageObj)
			if convertErr != nil {
				return nil, s.writeGeminiOpenAICompatError(c, protocol, http.StatusBadGateway, "upstream_error", "Failed to parse upstream response")
			}
			if err = s.writeGeminiResponsesResponse(c, resp, responsesResp, clientToolMapping, turn); err != nil {
				return nil, err
			}
			usage = usageObj2
		} else {
			chatResp, usageObj2, convertErr := geminiResponseToChatCompletions(collected, originalModel, collectedBytes, usageObj)
			if convertErr != nil {
				return nil, s.writeGeminiOpenAICompatError(c, protocol, http.StatusBadGateway, "upstream_error", "Failed to parse upstream response")
			}
			if responseBytes, marshalErr := json.Marshal(chatResp); marshalErr == nil {
				c.Data(http.StatusOK, "application/json; charset=utf-8", responseBytes)
			} else {
				c.JSON(http.StatusOK, chatResp)
			}
			usage = usageObj2
		}
	} else {
		var usageResp *ClaudeUsage
		if protocol == geminiOpenAICompatResponses {
			usageResp, err = s.handleResponsesNonStreamingResponseFromGemini(c, resp, originalModel, account.Type == AccountTypeOAuth, clientToolMapping, turn)
		} else {
			usageResp, err = s.handleChatCompletionsNonStreamingResponseFromGemini(c, resp, originalModel, account.Type == AccountTypeOAuth)
		}
		if err != nil {
			return nil, err
		}
		usage = usageResp
	}

	if usage == nil {
		usage = &ClaudeUsage{}
	}

	imageCount := 0
	imageInputSize := s.extractImageInputSize(geminiReq)
	imageSize := normalizeOpenAIImageSizeTier(imageInputSize)
	if isImageGenerationModel(originalModel) {
		imageCount = 1
	}
	// 客户端在收到结束分片前断开时只计已送达的图片：Chat 流不向客户端转发图片。
	if clientDisconnect && !streamFinished {
		imageCount = 0
	}

	return &ForwardResult{
		RequestID:             requestID,
		UpstreamHeaders:       resp.Header,
		Usage:                 *usage,
		Model:                 originalModel,
		UpstreamModel:         mappedModel,
		UpstreamResponseModel: observedUpstreamResponseModel(c),
		Stream:                clientStream,
		Duration:              time.Since(startTime),
		FirstTokenMs:          firstTokenMs,
		ReasoningEffort:       reasoningEffort,
		ImageCount:            imageCount,
		ImageSize:             imageSize,
		ImageInputSize:        imageInputSize,
		ClientDisconnect:      clientDisconnect,
		// Vertex 多区域端点按 1.1 倍计价，只作用于默认模型价。
		UpstreamPriceMultiplier: VertexUpstreamPriceMultiplier(account, mappedModel, ""),
	}, nil
}

func (s *GeminiMessagesCompatService) buildGeminiChatCompletionsUpstreamRequestFunc(
	account *Account,
	mappedModel string,
	geminiReq []byte,
	clientStream bool,
	useUpstreamStream bool,
) (func(context.Context) (*http.Request, string, error), string) {
	switch account.Type {
	case AccountTypeAPIKey:
		return func(ctx context.Context) (*http.Request, string, error) {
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
			if clientStream {
				action = "streamGenerateContent"
			}
			fullURL, err := buildGeminiAIStudioModelActionURL(normalizedBaseURL, mappedModel, action, clientStream)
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
		}, "x-request-id"

	case AccountTypeOAuth:
		return func(ctx context.Context) (*http.Request, string, error) {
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

			if projectID != "" {
				baseURL, err := s.validateUpstreamBaseURL(geminicli.GeminiCliBaseURL)
				if err != nil {
					return nil, "", err
				}
				fullURL := fmt.Sprintf("%s/v1internal:%s", strings.TrimRight(baseURL, "/"), action)
				if useUpstreamStream {
					fullURL += "?alt=sse"
				}

				// request 按原字节嵌入，保留 responseJsonSchema 等 schema 的属性顺序与大整数字面量。
				if !json.Valid(geminiReq) {
					return nil, "", errors.New("failed to parse gemini request: invalid JSON")
				}
				wrapperBytes, err := json.Marshal(map[string]any{
					"model":   mappedModel,
					"project": projectID,
				})
				if err != nil {
					return nil, "", err
				}
				wrappedBytes, err := sjson.SetRawBytes(wrapperBytes, "request", geminiReq)
				if err != nil {
					return nil, "", err
				}

				upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(wrappedBytes))
				if err != nil {
					return nil, "", err
				}
				upstreamReq.Header.Set("Content-Type", "application/json")
				upstreamReq.Header.Set("Authorization", "Bearer "+accessToken)
				upstreamReq.Header.Set("User-Agent", geminicli.GeminiCLIUserAgent)
				return upstreamReq, "x-request-id", nil
			}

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
		}, "x-request-id"

	case AccountTypeServiceAccount:
		return func(ctx context.Context) (*http.Request, string, error) {
			action := "generateContent"
			if clientStream {
				action = "streamGenerateContent"
			}
			fullURL, err := buildVertexGeminiAccountURL(account, mappedModel, action, clientStream, "")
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
		}, "x-request-id"

	default:
		return func(context.Context) (*http.Request, string, error) {
			return nil, "", fmt.Errorf("unsupported account type: %s", account.Type)
		}, "x-request-id"
	}
}

func (s *GeminiMessagesCompatService) handleChatCompletionsNonStreamingResponseFromGemini(
	c *gin.Context,
	resp *http.Response,
	originalModel string,
	isOAuth bool,
) (*ClaudeUsage, error) {
	respBody, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		return nil, err
	}
	if isOAuth {
		if unwrappedBody, uwErr := unwrapGeminiResponse(respBody); uwErr == nil {
			respBody = unwrappedBody
		}
	}

	var geminiResp map[string]any
	observeGeminiResponseModel(c, respBody)
	if err := json.Unmarshal(respBody, &geminiResp); err != nil {
		return nil, s.writeChatCompletionsError(c, http.StatusBadGateway, "upstream_error", "Failed to parse upstream response")
	}

	chatResp, usage, err := geminiResponseToChatCompletions(geminiResp, originalModel, respBody, nil)
	if err != nil {
		return nil, s.writeChatCompletionsError(c, http.StatusBadGateway, "upstream_error", "Failed to parse upstream response")
	}

	responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	body, err := json.Marshal(chatResp)
	if err != nil {
		return nil, err
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", body)
	return usage, nil
}

func geminiResponseToChatCompletions(
	geminiResp map[string]any,
	originalModel string,
	rawData []byte,
	usageOverride *ClaudeUsage,
) (*apicompat.ChatCompletionsResponse, *ClaudeUsage, error) {
	responsesResp, usage, err := geminiResponseToResponses(geminiResp, originalModel, rawData, usageOverride)
	if err != nil {
		return nil, nil, err
	}
	return apicompat.ResponsesToChatCompletions(responsesResp, originalModel), usage, nil
}

// geminiResponseToResponses 统一完成 Gemini -> Anthropic -> Responses 的响应转换。
func geminiResponseToResponses(
	geminiResp map[string]any,
	originalModel string,
	rawData []byte,
	usageOverride *ClaudeUsage,
) (*apicompat.ResponsesResponse, *ClaudeUsage, error) {
	claudeRespMap, usage := convertGeminiToClaudeMessage(geminiResp, originalModel, rawData, true)
	if usageOverride != nil && (usageOverride.InputTokens > 0 || usageOverride.OutputTokens > 0 || usageOverride.CacheReadInputTokens > 0) {
		usage = usageOverride
		if usageMap, ok := claudeRespMap["usage"].(map[string]any); ok {
			usageMap["input_tokens"] = usage.InputTokens
			usageMap["output_tokens"] = usage.OutputTokens
			usageMap["cache_read_input_tokens"] = usage.CacheReadInputTokens
		}
	}

	claudeBytes, err := json.Marshal(claudeRespMap)
	if err != nil {
		return nil, nil, err
	}
	var anthropicResp apicompat.AnthropicResponse
	if err := json.Unmarshal(claudeBytes, &anthropicResp); err != nil {
		return nil, nil, err
	}
	responsesResp := apicompat.AnthropicToResponsesResponse(&anthropicResp)
	responsesResp.Model = originalModel
	if groundingInfo := extractGeminiGroundingMetadata(geminiResp); groundingInfo != nil {
		var fullText strings.Builder
		for _, item := range responsesResp.Output {
			if item.Type != "message" {
				continue
			}
			for _, part := range item.Content {
				if part.Type == "output_text" && !strings.HasPrefix(part.Text, "![image](data:") {
					_, _ = fullText.WriteString(part.Text)
				}
			}
		}
		if annotations := geminiGroundingToResponsesAnnotations(groundingInfo, fullText.String()); len(annotations) > 0 {
			attached := false
			for i := range responsesResp.Output {
				if responsesResp.Output[i].Type != "message" {
					continue
				}
				for j := range responsesResp.Output[i].Content {
					part := &responsesResp.Output[i].Content[j]
					if part.Type == "output_text" && !strings.HasPrefix(part.Text, "![image](data:") {
						part.Annotations = annotations
						attached = true
						break
					}
				}
				if attached {
					break
				}
			}
		}
		if wsItems := geminiGroundingToResponsesWebSearchItems(groundingInfo); len(wsItems) > 0 {
			responsesResp.Output = append(wsItems, responsesResp.Output...)
		}
	}
	return responsesResp, usage, nil
}

func (s *GeminiMessagesCompatService) handleResponsesNonStreamingResponseFromGemini(
	c *gin.Context,
	resp *http.Response,
	originalModel string,
	isOAuth bool,
	clientToolMapping apicompat.ResponsesClientToolMapping,
	turn *geminiResponsesTurn,
) (*ClaudeUsage, error) {
	respBody, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		return nil, err
	}
	if isOAuth {
		if unwrappedBody, unwrapErr := unwrapGeminiResponse(respBody); unwrapErr == nil {
			respBody = unwrappedBody
		}
	}

	var geminiResp map[string]any
	observeGeminiResponseModel(c, respBody)
	if err := json.Unmarshal(respBody, &geminiResp); err != nil {
		return nil, s.writeGeminiOpenAICompatError(c, geminiOpenAICompatResponses, http.StatusBadGateway, "upstream_error", "Failed to parse upstream response")
	}
	responsesResp, usage, err := geminiResponseToResponses(geminiResp, originalModel, respBody, nil)
	if err != nil {
		return nil, s.writeGeminiOpenAICompatError(c, geminiOpenAICompatResponses, http.StatusBadGateway, "upstream_error", "Failed to parse upstream response")
	}
	if err := s.writeGeminiResponsesResponse(c, resp, responsesResp, clientToolMapping, turn); err != nil {
		return nil, err
	}
	return usage, nil
}

func (s *GeminiMessagesCompatService) writeGeminiResponsesResponse(
	c *gin.Context,
	resp *http.Response,
	responsesResp *apicompat.ResponsesResponse,
	clientToolMapping apicompat.ResponsesClientToolMapping,
	turn *geminiResponsesTurn,
) error {
	if resp != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	c.Writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	body, err := json.Marshal(responsesResp)
	if err != nil {
		return err
	}
	body = reverseToolNamesIfPresent(c, body)
	body, _, err = apicompat.RestoreResponsesClientToolPayload(body, clientToolMapping)
	if err != nil {
		return fmt.Errorf("restore responses client tools: %w", err)
	}
	s.storeGeminiResponsesPayload(c, turn, body)
	c.Data(http.StatusOK, "application/json; charset=utf-8", body)
	return nil
}

func (s *GeminiMessagesCompatService) handleOpenAICompatStreamingResponseFromGemini(
	c *gin.Context,
	resp *http.Response,
	startTime time.Time,
	originalModel string,
	isOAuth bool,
	includeUsage bool,
	protocol geminiOpenAICompatProtocol,
	clientToolMapping apicompat.ResponsesClientToolMapping,
	turn *geminiResponsesTurn,
) (*geminiStreamResult, error) {
	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.WriteHeader(http.StatusOK)

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		return nil, errors.New("streaming not supported")
	}

	anthState := apicompat.NewAnthropicEventToResponsesState()
	anthState.Model = originalModel
	ccState := apicompat.NewResponsesEventToChatState()
	ccState.Model = originalModel
	ccState.IncludeUsage = includeUsage
	clientToolRestorer := apicompat.NewResponsesClientToolStreamRestorer(clientToolMapping)

	var counters geminiUsageCounters
	var usage ClaudeUsage
	var firstTokenMs *int
	firstChunk := true
	finishReason := ""
	clientDisconnect := false

	writeChatChunk := func(chunk apicompat.ChatCompletionsChunk) bool {
		payload, err := json.Marshal(chunk)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(c.Writer, "data: %s\n\n", payload); err != nil {
			clientDisconnect = true
			return true
		}
		return false
	}
	writeResponsesEvent := func(event apicompat.ResponsesStreamEvent) bool {
		payload, err := json.Marshal(event)
		if err != nil {
			return false
		}
		payload = reverseToolNamesIfPresent(c, payload)
		payloads, _, err := clientToolRestorer.RestoreEvent(payload)
		if err != nil {
			return false
		}
		for _, restored := range payloads {
			eventType := gjson.GetBytes(restored, "type").String()
			// 终止事件写入前完成缓存，避免客户端立即续接时读取到空历史。
			if turn != nil && (eventType == "response.completed" || eventType == "response.incomplete") {
				s.storeGeminiResponsesPayload(c, turn, []byte(gjson.GetBytes(restored, "response").Raw))
			}
			if _, err := fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", eventType, restored); err != nil {
				clientDisconnect = true
				return true
			}
		}
		return false
	}

	resultSnapshot := func() *geminiStreamResult {
		return &geminiStreamResult{
			usage:            &usage,
			firstTokenMs:     firstTokenMs,
			clientDisconnect: clientDisconnect,
			finished:         finishReason != "",
		}
	}

	emitResponseEvents := func(responsesEvents []apicompat.ResponsesStreamEvent) bool {
		for _, resEvt := range responsesEvents {
			if protocol == geminiOpenAICompatResponses {
				if disconnected := writeResponsesEvent(resEvt); disconnected {
					return true
				}
				continue
			}
			chunks := apicompat.ResponsesEventToChatChunks(&resEvt, ccState)
			for _, chunk := range chunks {
				if disconnected := writeChatChunk(chunk); disconnected {
					return true
				}
			}
		}
		flusher.Flush()
		return false
	}

	emitAnthropicEvent := func(evt *apicompat.AnthropicStreamEvent) bool {
		return emitResponseEvents(apicompat.AnthropicEventToResponsesEvents(evt, anthState))
	}
	var grounding geminiGroundingAccumulator
	messageID := generateAnthropicMsgID()
	if emitAnthropicEvent(&apicompat.AnthropicStreamEvent{
		Type: "message_start",
		Message: &apicompat.AnthropicResponse{
			ID:         messageID,
			Type:       "message",
			Role:       "assistant",
			Model:      originalModel,
			Content:    []apicompat.AnthropicContentBlock{},
			StopReason: nil, // 序列化为 JSON null。
			Usage:      apicompat.AnthropicUsage{},
		},
	}) {
		return resultSnapshot(), nil
	}

	sawToolUse := false
	nextBlockIndex := 0
	openBlockIndex := -1
	openBlockType := ""
	var seenText geminiTextDelta
	var seenThinking geminiTextDelta
	openToolIndex := -1
	openToolName := ""
	var toolBoundary geminiToolCallBoundary
	var seenToolJSON geminiTextDelta

	closeOpenBlock := func() bool {
		if openBlockIndex < 0 {
			return false
		}
		disconnected := emitAnthropicEvent(&apicompat.AnthropicStreamEvent{Type: "content_block_stop"})
		openBlockIndex = -1
		openBlockType = ""
		return disconnected
	}
	closeOpenTool := func() bool {
		if openToolIndex < 0 {
			return false
		}
		disconnected := emitAnthropicEvent(&apicompat.AnthropicStreamEvent{Type: "content_block_stop"})
		openToolIndex = -1
		openToolName = ""
		seenToolJSON.reset()
		toolBoundary = geminiToolCallBoundary{}
		return disconnected
	}

	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		// 与原生路径一致，读取中断时不接受未结束的残行。
		if len(line) > 0 && (err == nil || errors.Is(err, io.EOF)) {
			trimmed := strings.TrimRight(line, "\r\n")
			if strings.HasPrefix(trimmed, "data:") {
				payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if payload != "" && payload != "[DONE]" {
					rawBytes := []byte(payload)
					if isOAuth {
						if innerBytes, uwErr := unwrapGeminiResponse(rawBytes); uwErr == nil {
							rawBytes = innerBytes
						}
					}

					var geminiResp map[string]any
					if err := json.Unmarshal(rawBytes, &geminiResp); err == nil {
						observeGeminiResponseModel(c, rawBytes)
						grounding.Observe(geminiResp)
						if firstChunk {
							firstChunk = false
							ms := int(time.Since(startTime).Milliseconds())
							firstTokenMs = &ms
						}
						if fr := extractGeminiFinishReason(geminiResp); fr != "" {
							finishReason = fr
						}
						if u := counters.observe(rawBytes); u != nil {
							usage = *u
						}

						for _, part := range extractGeminiParts(geminiResp) {
							if text, ok := part["text"].(string); ok && text != "" {
								if openToolIndex >= 0 {
									if closeOpenTool() {
										return resultSnapshot(), nil
									}
								}
								thought, _ := part["thought"].(bool)
								blockType := "text"
								deltaType := "text_delta"
								seen := &seenText
								if thought {
									blockType = "thinking"
									deltaType = "thinking_delta"
									seen = &seenThinking
								}
								delta := seen.next(text)
								if delta == "" {
									continue
								}
								if openBlockType != blockType {
									if closeOpenBlock() {
										return resultSnapshot(), nil
									}
									idx := nextBlockIndex
									nextBlockIndex++
									openBlockIndex = idx
									openBlockType = blockType
									contentBlock := &apicompat.AnthropicContentBlock{Type: "text", Text: ""}
									if thought {
										contentBlock = &apicompat.AnthropicContentBlock{Type: "thinking", Thinking: ""}
									}
									if emitAnthropicEvent(&apicompat.AnthropicStreamEvent{
										Type:         "content_block_start",
										Index:        &idx,
										ContentBlock: contentBlock,
									}) {
										return resultSnapshot(), nil
									}
								}
								deltaEvent := &apicompat.AnthropicDelta{Type: deltaType, Text: delta}
								if thought {
									deltaEvent.Text = ""
									deltaEvent.Thinking = delta
								}
								if emitAnthropicEvent(&apicompat.AnthropicStreamEvent{
									Type:  "content_block_delta",
									Delta: deltaEvent,
								}) {
									return resultSnapshot(), nil
								}
								continue
							}

							if fc, ok := part["functionCall"].(map[string]any); ok && fc != nil {
								name, _ := fc["name"].(string)
								if strings.TrimSpace(name) == "" {
									name = "tool"
								}
								if closeOpenBlock() {
									return resultSnapshot(), nil
								}
								argsJSONText := geminiToolCallArgsJSON(fc["args"])
								if openToolIndex >= 0 && toolBoundary.startsNewBlock(openToolName, seenToolJSON.seen.String(), argsJSONText, fc) {
									if closeOpenTool() {
										return resultSnapshot(), nil
									}
								}
								if openToolIndex < 0 {
									idx := nextBlockIndex
									nextBlockIndex++
									openToolIndex = idx
									openToolName = name
									sawToolUse = true
									if emitAnthropicEvent(&apicompat.AnthropicStreamEvent{
										Type:  "content_block_start",
										Index: &idx,
										ContentBlock: &apicompat.AnthropicContentBlock{
											Type:  "tool_use",
											ID:    "toolu_" + randomHex(8),
											Name:  name,
											Input: json.RawMessage(`{}`),
										},
									}) {
										return resultSnapshot(), nil
									}
								}

								delta := seenToolJSON.next(argsJSONText)
								toolBoundary.observe(fc)
								if delta != "" {
									if emitAnthropicEvent(&apicompat.AnthropicStreamEvent{
										Type: "content_block_delta",
										Delta: &apicompat.AnthropicDelta{
											Type:        "input_json_delta",
											PartialJSON: delta,
										},
									}) {
										return resultSnapshot(), nil
									}
								}
							}
						}
					}
				}
			}
		}

		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if geminiStreamAbortedWithBillableOutput(c, err, &usage) {
				logger.LegacyPrintf("service.gemini_messages_compat", "[GeminiAPI] Client disconnected during OpenAI compatible stream, billing collected usage: %v", err)
				clientDisconnect = true
				return resultSnapshot(), nil
			}
			return nil, fmt.Errorf("stream read error: %w", err)
		}
	}

	// 搜索结果可能出现在独立尾帧；先写当前文本引用，再关闭文本并发出搜索事件。
	groundingInfo := grounding.Build()
	if groundingInfo != nil {
		if emitResponseEvents(anthState.AppendTextAnnotations(geminiGroundingToResponsesAnnotations(groundingInfo, seenText.seen.String()))) {
			return resultSnapshot(), nil
		}
	}
	if closeOpenBlock() {
		return resultSnapshot(), nil
	}
	if closeOpenTool() {
		return resultSnapshot(), nil
	}

	if groundingInfo != nil {
		for _, item := range geminiGroundingToResponsesWebSearchItems(groundingInfo) {
			if emitResponseEvents(anthState.EmitWebSearchCall(item)) {
				return resultSnapshot(), nil
			}
		}
	}
	stopReason := mapGeminiFinishReasonToClaudeStopReason(finishReason)
	if sawToolUse {
		stopReason = "tool_use"
	}
	anthState.InputTokens = usage.InputTokens
	anthState.CacheReadInputTokens = usage.CacheReadInputTokens
	if emitAnthropicEvent(&apicompat.AnthropicStreamEvent{
		Type: "message_delta",
		Delta: &apicompat.AnthropicDelta{
			Type:       "message_delta",
			StopReason: stopReason,
		},
		Usage: &apicompat.AnthropicUsage{
			InputTokens:          usage.InputTokens,
			OutputTokens:         usage.OutputTokens,
			CacheReadInputTokens: usage.CacheReadInputTokens,
		},
	}) {
		return resultSnapshot(), nil
	}
	if emitAnthropicEvent(&apicompat.AnthropicStreamEvent{Type: "message_stop"}) {
		return resultSnapshot(), nil
	}

	if emitResponseEvents(apicompat.FinalizeAnthropicResponsesStream(anthState)) {
		return resultSnapshot(), nil
	}
	if protocol == geminiOpenAICompatChatCompletions {
		for _, chunk := range apicompat.FinalizeResponsesChatStream(ccState) {
			if disconnected := writeChatChunk(chunk); disconnected {
				return resultSnapshot(), nil
			}
		}
		_, _ = io.WriteString(c.Writer, "data: [DONE]\n\n")
	}
	flusher.Flush()

	return resultSnapshot(), nil
}

func (s *GeminiMessagesCompatService) writeGeminiOpenAICompatMappedError(
	c *gin.Context,
	account *Account,
	upstreamStatus int,
	upstreamRequestID string,
	body []byte,
	protocol geminiOpenAICompatProtocol,
) error {
	if isGeminiClientInvalidRequestError(upstreamStatus, body) {
		MarkOpsRequestScopedError(c, "invalid_request_error")
	}
	upstreamMsg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(body)))
	setOpsUpstreamError(c, upstreamStatus, upstreamMsg, "")
	if account != nil {
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			Platform:           account.Platform,
			AccountID:          account.ID,
			AccountName:        account.Name,
			UpstreamStatusCode: upstreamStatus,
			UpstreamRequestID:  upstreamRequestID,
			Kind:               "http_error",
			Message:            upstreamMsg,
		})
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
		return s.writeGeminiOpenAICompatError(c, protocol, status, errType, errMsg)
	}

	statusCode := http.StatusBadGateway
	errType := "upstream_error"
	errMsg := "Upstream request failed"
	if mapped := mapGeminiErrorBodyToClaudeError(body); mapped != nil {
		if mapped.Type != "" {
			errType = mapped.Type
		}
		if mapped.Message != "" {
			errMsg = mapped.Message
		}
		if mapped.StatusCode > 0 {
			statusCode = mapped.StatusCode
		}
	}

	switch upstreamStatus {
	case http.StatusBadRequest:
		if statusCode == http.StatusBadGateway {
			statusCode = http.StatusBadRequest
		}
		if errType == "upstream_error" {
			errType = "invalid_request_error"
		}
		if errMsg == "Upstream request failed" {
			errMsg = "Invalid request"
		}
	case http.StatusNotFound:
		statusCode = http.StatusNotFound
		if errType == "upstream_error" {
			errType = "not_found_error"
		}
		if errMsg == "Upstream request failed" {
			errMsg = "Resource not found"
		}
	case http.StatusTooManyRequests:
		statusCode = http.StatusTooManyRequests
		if errType == "upstream_error" {
			errType = "rate_limit_error"
		}
		if errMsg == "Upstream request failed" {
			errMsg = "Upstream rate limit exceeded, please retry later"
		}
	case 529:
		statusCode = http.StatusServiceUnavailable
		if errType == "upstream_error" {
			errType = "overloaded_error"
		}
		if errMsg == "Upstream request failed" {
			errMsg = "Upstream service overloaded, please retry later"
		}
	}

	if upstreamMsg != "" && errMsg == "Upstream request failed" {
		errMsg = upstreamMsg
	}
	// 池模式的 4xx 不会切换账号，客户端需要看到上游给出的具体校验原因；
	// 普通账号仍保留兼容层的通用错误文案。
	if account != nil && account.IsPoolMode() && upstreamStatus >= http.StatusBadRequest && upstreamMsg != "" {
		errMsg = upstreamMsg
	}
	return s.writeGeminiOpenAICompatError(c, protocol, statusCode, errType, errMsg)
}

// writeGeminiOpenAICompatError 按客户端入口输出对应的 OpenAI 错误格式。
func (s *GeminiMessagesCompatService) writeGeminiOpenAICompatError(
	c *gin.Context,
	protocol geminiOpenAICompatProtocol,
	status int,
	errType string,
	message string,
) error {
	if protocol == geminiOpenAICompatResponses {
		writeResponsesError(c, status, errType, message)
		return fmt.Errorf("%s", message)
	}
	return s.writeChatCompletionsError(c, status, errType, message)
}

func (s *GeminiMessagesCompatService) writeChatCompletionsError(c *gin.Context, status int, errType, message string) error {
	// 组合池从 OpenAI 委派链换号而来时，心跳可能已提交 SSE 响应头。
	if gatewaySSEStarted(c) {
		writeGatewayCCError(c, status, errType, message)
		return fmt.Errorf("%s", message)
	}
	c.JSON(status, gin.H{
		"error": gin.H{
			"type":    errType,
			"message": message,
		},
	})
	return fmt.Errorf("%s", message)
}

func (s *GeminiMessagesCompatService) writeGeminiResponsesError(c *gin.Context, status int, errType, code, param, message string) error {

	errBody := gin.H{
		"type":    errType,
		"message": message,
	}
	if code != "" {
		errBody["code"] = code
	} else if errType != "" {
		errBody["code"] = errType
	}
	if param != "" {
		errBody["param"] = param
	}
	c.JSON(status, gin.H{
		"error": errBody,
	})
	return fmt.Errorf("%s", message)
}
