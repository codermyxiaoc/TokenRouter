package service

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/pkg/geminicli"
	"github.com/TokenFlux/TokenRouter/internal/pkg/logger"
	"github.com/TokenFlux/TokenRouter/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ParseGeminiInteractionRequest 只接收可在本次请求内结算的模型调用。
// 异步和代理任务没有最终用量，不能当作普通同步请求放行。
func ParseGeminiInteractionRequest(body []byte) (model, previousID string, stream bool, err error) {
	root := gjson.ParseBytes(body)
	if !gjson.ValidBytes(body) || !root.IsObject() || hasDuplicateJSONObjectKeys(root) {
		return "", "", false, errors.New("Invalid Interactions request body")
	}
	if root.Get("agent").Exists() || root.Get("background").Bool() || root.Get("cached_content").Exists() || root.Get("cachedContent").Exists() {
		return "", "", false, errors.New("Only synchronous model Interactions without explicit cached content are supported")
	}
	model = strings.TrimPrefix(strings.TrimSpace(root.Get("model").String()), "models/")
	if root.Get("model").Type != gjson.String || !IsSafeGeminiModelPathSegment(model) {
		return "", "", false, errors.New("Invalid model in request body")
	}
	prev := root.Get("previous_interaction_id")
	if prev.Exists() && (prev.Type != gjson.String || strings.TrimSpace(prev.String()) == "") || root.Get("previousInteractionId").Exists() {
		return "", "", false, errors.New("Invalid previous_interaction_id")
	}
	return model, strings.TrimSpace(prev.String()), root.Get("stream").Bool(), nil
}

func buildGeminiAIStudioInteractionsURL(baseURL string) (string, error) {
	trimmedBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmedBase == "" {
		return "", errors.New("gemini base url is required")
	}
	return trimmedBase + "/v1beta/interactions", nil
}

func buildVertexGeminiInteractionsURL(account *Account, model string) (string, error) {
	if account.IsVertexAPIKey() && account.VertexProjectID() == "" {
		return fmt.Sprintf("https://%s/v1/interactions", vertexGlobalHost), nil
	}
	projectID := strings.TrimSpace(account.VertexProjectID())
	if projectID == "" {
		return "", errors.New("vertex project_id is required")
	}
	location := strings.TrimSpace(vertexGeminiRequestLocation(account, model, ""))
	if location == "" {
		location = vertexDefaultLocation
	}
	if !vertexLocationPattern.MatchString(location) {
		return "", fmt.Errorf("invalid vertex location: %s", location)
	}
	host := vertexAPIHost(location)
	return fmt.Sprintf(
		"https://%s/v1/projects/%s/locations/%s/interactions",
		host,
		url.PathEscape(projectID),
		url.PathEscape(location),
	), nil
}

// IsGeminiInteractionsSupportedAccount 排除带项目编号的 Code Assist OAuth 账号。
func IsGeminiInteractionsSupportedAccount(account *Account) bool {
	if account == nil || account.Platform != PlatformGemini {
		return false
	}
	switch account.Type {
	case AccountTypeAPIKey, AccountTypeServiceAccount:
		return true
	case AccountTypeOAuth:
		return strings.TrimSpace(account.GetCredential("project_id")) == ""
	default:
		return false
	}
}

// ForwardInteractions 向 AI Studio 或 Vertex 转发请求，仅重写已映射的模型名。
func (s *GeminiMessagesCompatService) ForwardInteractions(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	originalModel string,
	stream bool,
	body []byte,
) (*ForwardResult, string, error) {
	beginUpstreamResponseModelObservation(c)
	beginGeminiImageOutputObservation(c)
	startTime := time.Now()

	if strings.TrimSpace(originalModel) == "" {
		return nil, "", s.writeGoogleError(c, http.StatusBadRequest, "Missing model in request body")
	}
	if len(body) == 0 {
		return nil, "", s.writeGoogleError(c, http.StatusBadRequest, "Request body is empty")
	}

	mappedModel := account.GetMappedModel(originalModel)
	if geminiImageGenerationDenied(c, body, originalModel, mappedModel) {
		return nil, "", s.writeGoogleError(c, http.StatusBadRequest, ImageGenerationPermissionMessage())
	}

	// 与 generateContent 共用同一份图片超时、故障转移与冷却预算。
	ctx, imagePolicyErr := prepareGeminiImageAttempt(ctx, c, s.imageCooldownStore(), account, body, mappedModel, originalModel)
	if imagePolicyErr != nil {
		return nil, "", imagePolicyErr
	}
	forwardBody := body
	if currentModel := strings.TrimSpace(gjson.GetBytes(body, "model").String()); currentModel != mappedModel {
		updated, err := sjson.SetBytes(body, "model", mappedModel)
		if err != nil {
			return nil, "", s.writeGoogleError(c, http.StatusBadRequest, "Invalid JSON request body")
		}
		forwardBody = updated
	}

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	var requestIDHeader string
	var buildReq func(ctx context.Context) (*http.Request, string, error)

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
			fullURL, err := buildGeminiAIStudioInteractionsURL(normalizedBaseURL)
			if err != nil {
				return nil, "", err
			}
			upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(forwardBody))
			if err != nil {
				return nil, "", err
			}
			upstreamReq.Header.Set("Content-Type", "application/json")
			upstreamReq.Header.Set("x-goog-api-key", apiKey)
			return upstreamReq, "x-request-id", nil
		}
		requestIDHeader = "x-request-id"

	case AccountTypeOAuth:
		if strings.TrimSpace(account.GetCredential("project_id")) != "" {
			return nil, "", s.writeGoogleError(c, http.StatusBadRequest, "Code Assist OAuth accounts do not support Interactions API")
		}
		buildReq = func(ctx context.Context) (*http.Request, string, error) {
			if s.tokenProvider == nil {
				return nil, "", errors.New("gemini token provider not configured")
			}
			accessToken, err := s.tokenProvider.GetAccessToken(ctx, account)
			if err != nil {
				return nil, "", err
			}
			baseURL := account.GetGeminiBaseURL(geminicli.AIStudioBaseURL)
			normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
			if err != nil {
				return nil, "", err
			}
			fullURL, err := buildGeminiAIStudioInteractionsURL(normalizedBaseURL)
			if err != nil {
				return nil, "", err
			}
			upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(forwardBody))
			if err != nil {
				return nil, "", err
			}
			upstreamReq.Header.Set("Content-Type", "application/json")
			upstreamReq.Header.Set("Authorization", "Bearer "+accessToken)
			return upstreamReq, "x-request-id", nil
		}
		requestIDHeader = "x-request-id"

	case AccountTypeServiceAccount:
		buildReq = func(ctx context.Context) (*http.Request, string, error) {
			fullURL, err := buildVertexGeminiInteractionsURL(account, mappedModel)
			if err != nil {
				return nil, "", err
			}
			upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(forwardBody))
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
		return nil, "", s.writeGoogleError(c, http.StatusBadGateway, "Unsupported account type: "+account.Type)
	}

	var resp *http.Response
	var checkedPolicy *ErrorPolicyResult
	maxAttempts := s.geminiMaxAttemptsPerAccount()
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		checkedPolicy = nil
		// 本次授权只适用于已核验的上游，禁止重定向时携带请求内容和凭据。
		upstreamReq, idHeader, err := buildReq(WithHTTPUpstreamRedirectsDisabled(ctx))
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, "", err
			}
			if failoverErr := s.handleVertexServiceAccountNotFound(ctx, c, account, err); failoverErr != nil {
				return nil, "", failoverErr
			}
			return nil, "", s.writeGoogleError(c, http.StatusBadGateway, err.Error())
		}
		requestIDHeader = idHeader

		resp, err = doGeminiImageAwareRequest(ctx, s.httpUpstream, upstreamReq, proxyURL, account, s.cache, mappedModel, GeminiImageAttemptOperation(body))
		if err != nil {
			return nil, "", s.handleUpstreamTransportError(ctx, c, account, err)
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
			if attempt < maxAttempts {
				if resp.StatusCode == http.StatusTooManyRequests {
					s.handleGeminiUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody)
				}
				upstreamReqID := resp.Header.Get(requestIDHeader)
				if upstreamReqID == "" {
					upstreamReqID = resp.Header.Get("x-goog-request-id")
				}
				upstreamMsg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(respBody)))
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  upstreamReqID,
					Kind:               "retry",
					Message:            upstreamMsg,
				})
				if err := sleepGeminiBackoff(ctx, attempt); err != nil {
					return nil, "", err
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
	isStream := stream && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
	if resp.StatusCode >= 400 {
		respBody := s.readUpstreamErrorBody(resp)
		return nil, "", s.nativeUpstreamError(ctx, c, account, resp, respBody, mappedModel, requestID, checkedPolicy, false)
	}

	// 继续原交互、媒体生成和服务端工具都可能产生不可重放的外部状态。
	if geminiInteractionCanRetry(body, originalModel, mappedModel) {
		err := s.inspectGeminiResponsePrefix(ctx, c, account, resp, isStream, geminiInteractionPreamble, func(payload []byte) error {
			if !geminiInteractionHasNoOutputOrUsage(payload) {
				return nil
			}
			sig, ok := detectGeminiInteractionFailureSignal(payload)
			if !ok {
				return nil
			}
			return s.geminiFailoverForSignal(ctx, c, account, mappedModel, requestID, payload, sig)
		})
		if err != nil {
			return nil, "", err
		}
	}
	if requestID != "" {
		c.Header("x-request-id", requestID)
	}

	var usage *ClaudeUsage
	var firstTokenMs *int
	clientDisconnect := false
	interactionFailed := false
	var interactionID string

	if isStream {
		streamRes, err := s.handleInteractionsStreamingResponse(c, resp, startTime, account, requestID)
		if err != nil {
			return nil, "", err
		}
		usage = streamRes.usage
		firstTokenMs = streamRes.firstTokenMs
		clientDisconnect = streamRes.clientDisconnect
		interactionFailed = streamRes.failed
		interactionID = streamRes.interactionID
	} else {
		usageResp, respBody, failed, err := s.handleInteractionsNonStreamingResponse(c, resp, account, requestID)
		if err != nil {
			return nil, "", err
		}
		usage = usageResp
		interactionFailed = failed
		interactionID = extractGeminiInteractionIDFromPayload(respBody)
	}

	if usage == nil {
		usage = &ClaudeUsage{}
	}
	if interactionFailed {
		interactionID = ""
	}

	imageInputSize := extractGeminiImageInputSize(body)
	imageSize := normalizeOpenAIImageSizeTier(imageInputSize)
	// 仅结算实际交付的图片；失败、纯文本、空终态或中断不能按模型名补一张。
	imageCount := observedGeminiImageOutputs(c)

	return &ForwardResult{
		RequestID:                 requestID,
		UpstreamHeaders:           resp.Header,
		Usage:                     *usage,
		Model:                     originalModel,
		UpstreamModel:             mappedModel,
		UpstreamResponseModel:     observedUpstreamResponseModel(c),
		Stream:                    stream,
		ReasoningEffort:           extractGeminiReasoningEffortFromBody(body),
		Duration:                  time.Since(startTime),
		FirstTokenMs:              firstTokenMs,
		ClientDisconnect:          clientDisconnect,
		ImageCount:                imageCount,
		geminiImageOutputObserved: imageCount > 0,
		ImageSize:                 imageSize,
		ImageInputSize:            imageInputSize,
		// Vertex 多区域按实际目标计入上游成本，与原生生成保持一致。
		UpstreamPriceMultiplier: VertexUpstreamPriceMultiplier(account, mappedModel, ""),
	}, interactionID, nil
}

func (s *GeminiMessagesCompatService) handleInteractionsNonStreamingResponse(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	upstreamRequestID string,
) (*ClaudeUsage, []byte, bool, error) {
	respBody, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		return nil, nil, false, err
	}

	observeInteractionMetadata(c, respBody)
	observeGeminiInteractionImageOutputs(c, respBody)

	failed := false
	if sig, ok := detectGeminiInteractionFailureSignal(respBody); ok {
		failed = true
		s.markGeminiResponseSignal(c, account, sig, false, upstreamRequestID)
	} else if isGeminiInteractionEmptyResponseBody(respBody) {
		failed = true
		s.markGeminiEmptyResponse(c, account, false, upstreamRequestID)
	}

	responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}
	c.Data(resp.StatusCode, contentType, respBody)

	if u := extractGeminiInteractionUsage(respBody); u != nil {
		return u, respBody, failed, nil
	}
	return &ClaudeUsage{}, respBody, failed, nil
}

type geminiInteractionsStreamResult struct {
	usage            *ClaudeUsage
	firstTokenMs     *int
	clientDisconnect bool
	failed           bool
	interactionID    string
}

func (s *GeminiMessagesCompatService) handleInteractionsStreamingResponse(
	c *gin.Context,
	resp *http.Response,
	startTime time.Time,
	account *Account,
	upstreamRequestID string,
) (*geminiInteractionsStreamResult, error) {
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

	// 使用网关统一的单行限制并原样透传行结束符，避免无界读取图片事件。
	scanner := bufio.NewScanner(resp.Body)
	maxLine := defaultMaxLineSize
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
		maxLine = s.cfg.Gateway.MaxLineSize
	}
	buf := getSSEScannerBuf64K()
	defer putSSEScannerBuf64K(buf)
	scanner.Buffer(buf[:0:min(len(buf), maxLine)], maxLine)
	scanner.Split(scanSSELinesPreservingEndings)
	usage := &ClaudeUsage{}
	var firstTokenMs *int
	clientDisconnect := false
	finished := false
	failed := false
	sawDataEvent := false
	var bestSignal geminiResponseSignal
	var interactionID string
	tracker := newInteractionStreamImageTracker()
	var counters geminiUsageCounters

	for scanner.Scan() {
		line := scanner.Bytes()
		if bytes.HasPrefix(line, []byte("data:")) {
			rawBytes := bytes.TrimSpace(line[len("data:"):])
			if len(rawBytes) > 0 && !bytes.Equal(rawBytes, []byte("[DONE]")) {
				sawDataEvent = true
				if u := counters.observeInteraction(rawBytes); u != nil {
					usage = u
				}
				observeInteractionMetadata(c, rawBytes)
				if count := tracker.Observe(rawBytes); count > 0 {
					recordObservedGeminiImageCount(c, count)
				}
				if sig, ok := detectGeminiInteractionFailureSignal(rawBytes); ok {
					failed = true
					finished = true
					if sig.Kind > bestSignal.Kind {
						bestSignal = sig
					}
				}
				if interaction := gjson.GetBytes(rawBytes, "interaction"); interaction.IsObject() {
					if id := strings.TrimSpace(interaction.Get("id").String()); id != "" {
						interactionID = id
					}
					switch strings.ToLower(strings.TrimSpace(interaction.Get("status").String())) {
					case "completed":
						finished = true
					case "failed", "cancelled", "canceled":
						finished = true
						failed = true
					}
				} else if isTopLevelInteractionObject(rawBytes) {
					if id := extractGeminiInteractionIDFromPayload(rawBytes); id != "" {
						interactionID = id
					}
					switch strings.ToLower(strings.TrimSpace(gjson.GetBytes(rawBytes, "status").String())) {
					case "completed":
						finished = true
					case "failed", "cancelled", "canceled":
						finished = true
						failed = true
					}
				}
				switch strings.ToLower(strings.TrimSpace(gjson.GetBytes(rawBytes, "event_type").String())) {
				case "interaction.completed", "interaction.complete":
					finished = true
				case "interaction.failed", "error":
					finished = true
					failed = true
				}
				if firstTokenMs == nil {
					ms := int(time.Since(startTime).Milliseconds())
					firstTokenMs = &ms
				}
			}
		}
		_, _ = c.Writer.Write(line)
		flusher.Flush()
	}
	if err := scanner.Err(); err != nil {
		// 终态已交付时，随后出现的传输错误不影响结果。部分交付也要保留已产生用量，不能重发。
		if !usage.hasObservedTokens() && observedGeminiImageOutputs(c) == 0 {
			return nil, err
		}
		clientDisconnect = geminiStreamAbortedWithBillableOutput(c, err, usage)
		if !finished {
			failed = true
			bestSignal = geminiResponseSignal{Kind: geminiSignalAbnormalStop, Status: http.StatusBadGateway, Reason: "STREAM_INTERRUPTED", Message: "Gemini interaction stream interrupted"}
		}
		logger.LegacyPrintf("service.gemini_interactions", "[GeminiAPI] Interactions stream interrupted (account=%d), billing collected usage: %v", account.ID, err)
	}
	if !finished {
		// 只允许成功完成的交互创建续接绑定。
		interactionID = ""
	}

	if !clientDisconnect {
		if bestSignal.Kind != geminiSignalNone {
			s.markGeminiResponseSignal(c, account, bestSignal, true, upstreamRequestID)
		} else if !sawDataEvent {
			failed = true
			s.markGeminiEmptyResponse(c, account, true, upstreamRequestID)
		}
	}

	return &geminiInteractionsStreamResult{
		usage:            usage,
		firstTokenMs:     firstTokenMs,
		clientDisconnect: clientDisconnect,
		failed:           failed,
		interactionID:    interactionID,
	}, nil
}

func extractGeminiInteractionIDFromPayload(payload []byte) string {
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return ""
	}
	if id := strings.TrimSpace(gjson.GetBytes(payload, "id").String()); id != "" {
		return id
	}
	return strings.TrimSpace(gjson.GetBytes(payload, "interaction.id").String())
}

func isTopLevelInteractionObject(rawBytes []byte) bool {
	if !gjson.ValidBytes(rawBytes) {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(gjson.GetBytes(rawBytes, "object").String()), "interaction") {
		return true
	}
	return !gjson.GetBytes(rawBytes, "event_type").Exists() && gjson.GetBytes(rawBytes, "id").Type == gjson.String
}

func recordObservedGeminiImageCount(c *gin.Context, count int) {
	counter := geminiImageOutputCounterFromContext(c)
	if counter == nil {
		return
	}
	if count > counter.count {
		counter.count = count
	}
}

func observeInteractionMetadata(c *gin.Context, payload []byte) {
	if !gjson.ValidBytes(payload) {
		return
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	model := strings.TrimSpace(gjson.GetBytes(payload, "interaction.model").String())
	if model == "" {
		model = strings.TrimSpace(gjson.GetBytes(payload, "model").String())
	}
	if model != "" {
		observer.Observe(model, false)
	}
}

// extractGeminiInteractionUsage 支持两种命名格式，兼容原生 Gemini 用量字段。
func extractGeminiInteractionUsage(data []byte) *ClaudeUsage {
	var counters geminiUsageCounters
	return counters.observeInteraction(data)
}

func (c *geminiUsageCounters) observeInteraction(data []byte) *ClaudeUsage {
	if len(data) == 0 || !gjson.ValidBytes(data) {
		return nil
	}
	var usage gjson.Result
	for _, path := range []string{
		"interaction.usage",
		"interaction.usage_metadata",
		"interaction.usageMetadata",
		"usage",
		"usage_metadata",
	} {
		candidate := gjson.GetBytes(data, path)
		if candidate.IsObject() {
			usage = candidate
			break
		}
	}
	if !usage.IsObject() {
		return c.observe(data)
	}

	input := geminiUsageField(usage, "total_input_tokens", "totalInputTokens")
	cached := geminiUsageField(usage, "total_cached_tokens", "totalCachedTokens")
	output := geminiUsageField(usage, "total_output_tokens", "totalOutputTokens")
	thought := geminiUsageField(usage, "total_thought_tokens", "totalThoughtTokens")

	var imageTokens gjson.Result
	for _, key := range []string{"output_tokens_by_modality", "outputTokensByModality"} {
		details := usage.Get(key)
		if !details.Exists() {
			continue
		}
		details.ForEach(func(_, detail gjson.Result) bool {
			if strings.EqualFold(strings.TrimSpace(detail.Get("modality").String()), "IMAGE") {
				imageTokens = geminiUsageField(detail, "tokens", "token_count", "tokenCount")
				return false
			}
			return true
		})
		if imageTokens.Exists() {
			break
		}
	}

	if !input.Exists() && !cached.Exists() && !output.Exists() &&
		!thought.Exists() && !imageTokens.Exists() {
		return c.observe(data)
	}

	return c.merge(input, output, cached, thought, imageTokens)
}

func isGeminiInteractionEmptyResponseBody(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return true
	}
	if !gjson.ValidBytes(trimmed) {
		return false
	}
	parsed := gjson.ParseBytes(trimmed)
	if !parsed.IsObject() {
		return false
	}
	hasKeys := false
	parsed.ForEach(func(_, _ gjson.Result) bool {
		hasKeys = true
		return false
	})
	return !hasKeys
}

// geminiInteractionCanRetry 将首帧恢复限制在无外部副作用的首次文本请求。
func geminiInteractionCanRetry(body []byte, models ...string) bool {
	if gjson.GetBytes(body, "previous_interaction_id").Exists() || isGeminiImageGenerationIntent(body, models...) || geminiRequestHasGenerationSideEffects(body) {
		return false
	}
	for _, tool := range gjson.GetBytes(body, "tools").Array() {
		if tool.Get("type").String() != "function" {
			return false
		}
	}
	for _, field := range []string{"response_format", "responseFormat"} {
		for _, format := range gjson.GetBytes(body, field).Array() {
			if strings.EqualFold(format.Get("type").String(), "audio") {
				return false
			}
		}
	}
	return true
}

// 只在明确的元数据帧后继续预读，防止将可见内容、工具输出或用量当作前导帧。
func geminiInteractionPreamble(payload []byte) bool {
	event := gjson.GetBytes(payload, "event_type").String()
	return (event == "interaction.created" || event == "interaction.start") &&
		!gjson.GetBytes(payload, "error").Exists() && !gjson.GetBytes(payload, "interaction.error").Exists() &&
		geminiInteractionHasNoOutputOrUsage(payload)
}

// 顶层或嵌套的任何输出、非零计量以及未知扩展都关闭重试窗口。
func geminiInteractionHasNoOutputOrUsage(payload []byte) bool {
	if !gjson.ValidBytes(payload) {
		return false
	}
	root := gjson.ParseBytes(payload)
	if !root.IsObject() {
		return false
	}
	empty := true
	for _, obj := range []gjson.Result{root, root.Get("interaction")} {
		obj.ForEach(func(k, v gjson.Result) bool {
			switch k.String() {
			case "error", "id", "object", "model", "event_type", "status", "message", "created", "updated":
			case "interaction":
				empty = v.IsObject()
			case "steps", "outputs":
				empty = v.IsArray() && v.Get("#").Int() == 0
			case "usage", "usage_metadata", "usageMetadata":
				empty = v.IsObject()
				v.ForEach(func(_, count gjson.Result) bool {
					empty = count.Type == gjson.Number && count.Float() == 0
					return empty
				})
			default:
				empty = false
			}
			return empty
		})
		if !empty {
			return false
		}
	}
	return true
}

func detectGeminiInteractionFailureSignal(payload []byte) (geminiResponseSignal, bool) {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return geminiResponseSignal{}, false
	}
	root := gjson.ParseBytes(payload)
	eventType := strings.ToLower(strings.TrimSpace(root.Get("event_type").String()))
	interaction := root
	if nested := root.Get("interaction"); nested.IsObject() {
		interaction = nested
	}
	status := strings.ToLower(strings.TrimSpace(interaction.Get("status").String()))

	errObj := root.Get("error")
	if !errObj.IsObject() {
		errObj = interaction.Get("error")
	}

	isFailureEvent := errObj.IsObject() ||
		eventType == "error" ||
		eventType == "interaction.failed" ||
		status == "failed" ||
		status == "cancelled" ||
		status == "canceled"
	if !isFailureEvent {
		return detectGeminiResponseSignal(payload)
	}

	rawCode := ""
	httpStatus := 0
	message := ""
	if errObj.IsObject() {
		if codeField := errObj.Get("code"); codeField.Type == gjson.Number {
			if n := int(codeField.Int()); n >= 400 && n <= 599 {
				httpStatus = n
			}
		} else if codeField.Type == gjson.String {
			rawCode = strings.TrimSpace(codeField.String())
		}
		if rawStatus := strings.TrimSpace(errObj.Get("status").String()); rawStatus != "" {
			if rawCode == "" {
				rawCode = rawStatus
			}
			if httpStatus == 0 {
				httpStatus = geminiGoogleStatusToHTTPStatus(strings.ToUpper(rawStatus))
			}
		}
		message = strings.TrimSpace(errObj.Get("message").String())
	}
	if message == "" {
		for _, path := range []string{"status_details.message", "failure_reason", "message"} {
			if m := strings.TrimSpace(interaction.Get(path).String()); m != "" {
				message = m
				break
			}
		}
	}
	if message == "" {
		if status == "cancelled" || status == "canceled" {
			message = "Gemini interaction was cancelled"
		} else {
			message = "Gemini interaction failed"
		}
	}
	upperCode := strings.ToUpper(strings.TrimSpace(rawCode))
	switch upperCode {
	case "INVALID_REQUEST", "INVALID_REQUEST_ERROR", "INVALID_ARGUMENT", "FAILED_PRECONDITION", "OUT_OF_RANGE",
		"SAFETY", "IMAGE_SAFETY", "PROHIBITED_CONTENT", "IMAGE_PROHIBITED_CONTENT", "CONTENT_FILTER", "BLOCKLIST", "RECITATION":
		reason := upperCode
		return geminiResponseSignal{
			Kind:    geminiSignalContentFilter,
			Reason:  reason,
			Message: message,
			Status:  http.StatusBadRequest,
		}, true
	}
	if status == "cancelled" || status == "canceled" {
		return geminiResponseSignal{
			Kind:    geminiSignalContentFilter,
			Reason:  "CANCELLED",
			Message: message,
			Status:  http.StatusBadRequest,
		}, true
	}
	if httpStatus == 0 {
		switch upperCode {
		case "RESOURCE_EXHAUSTED", "RATE_LIMIT_EXCEEDED", "RATE_LIMIT":
			httpStatus = http.StatusTooManyRequests
		case "UNAUTHENTICATED":
			httpStatus = http.StatusUnauthorized
		case "PERMISSION_DENIED":
			httpStatus = http.StatusForbidden
		case "NOT_FOUND":
			httpStatus = http.StatusNotFound
		case "UNAVAILABLE", "OVERLOADED":
			httpStatus = http.StatusServiceUnavailable
		case "DEADLINE_EXCEEDED":
			httpStatus = http.StatusGatewayTimeout
		default:
			httpStatus = http.StatusBadGateway
		}
	}
	reason := upperCode
	if reason == "" {
		reason = "INTERACTION_FAILED"
	}
	return geminiResponseSignal{
		Kind:    geminiSignalError,
		Reason:  reason,
		Message: message,
		Status:  httpStatus,
		Detail:  truncateString(string(payload), 2048),
	}, true
}

func observeGeminiInteractionImageOutputs(c *gin.Context, payload []byte) {
	if count := countGeminiInteractionImageOutputs(payload); count > 0 {
		recordObservedGeminiImageCount(c, count)
	}
}

// interactionStreamImageTracker 按步骤汇总增量输出，跳过思考草稿并合并 SVG 预览。
type interactionStreamImageTracker struct {
	stepTypes     map[int]string
	deltaRaster   int
	deltaSVG      int
	snapshotMax   int
	seenDeltaKeys map[string]struct{}
}

func newInteractionStreamImageTracker() *interactionStreamImageTracker {
	return &interactionStreamImageTracker{
		stepTypes:     make(map[int]string),
		seenDeltaKeys: make(map[string]struct{}),
	}
}

func (t *interactionStreamImageTracker) Observe(payload []byte) int {
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return 0
	}
	root := gjson.ParseBytes(payload)

	// 记录步骤类型，避免将思考草稿计入产出。
	if step := root.Get("step"); step.IsObject() {
		stepType := strings.ToLower(strings.TrimSpace(step.Get("type").String()))
		if stepType != "" {
			idx := int(root.Get("index").Int())
			if step.Get("index").Exists() {
				idx = int(step.Get("index").Int())
			}
			t.stepTypes[idx] = stepType
		}
	}
	if content := root.Get("content"); content.IsObject() {
		contentType := strings.ToLower(strings.TrimSpace(content.Get("type").String()))
		if contentType != "" && root.Get("index").Exists() {
			t.stepTypes[int(root.Get("index").Int())] = contentType
		}
	}

	// 完成事件可能包含此前全部图片的快照。
	if snap := countGeminiInteractionImageOutputs(payload); snap > t.snapshotMax {
		t.snapshotMax = snap
	}

	// 结束帧没有完整输出时按增量帧计数。
	if delta := root.Get("delta"); delta.IsObject() {
		idx := -1
		if root.Get("index").Exists() {
			idx = int(root.Get("index").Int())
		}
		if idx >= 0 && t.stepTypes[idx] == "thought" {
			return max(t.snapshotMax, max(t.deltaRaster, t.deltaSVG))
		}
		kind := interactionOutputImageKind(delta)
		if kind != geminiImagePartNone {
			dedupKey := ""
			if idx >= 0 {
				contentIdx := -1
				if root.Get("content_index").Exists() {
					contentIdx = int(root.Get("content_index").Int())
				} else if root.Get("output_index").Exists() {
					contentIdx = int(root.Get("output_index").Int())
				}
				if contentIdx >= 0 {
					dedupKey = fmt.Sprintf("%d:%d:%d", idx, contentIdx, kind)
				}
			}
			alreadySeen := false
			if dedupKey != "" {
				if _, exists := t.seenDeltaKeys[dedupKey]; exists {
					alreadySeen = true
				} else {
					t.seenDeltaKeys[dedupKey] = struct{}{}
				}
			}
			if !alreadySeen {
				switch kind {
				case geminiImagePartRaster:
					t.deltaRaster++
				case geminiImagePartSVG:
					t.deltaSVG++
				}
			}
		}
	}

	return max(t.snapshotMax, max(t.deltaRaster, t.deltaSVG))
}

// countGeminiInteractionImageOutputs 优先使用顶层输出，否则统计步骤，避免双重计费。
func countGeminiInteractionImageOutputs(payload []byte) int {
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return 0
	}
	root := gjson.ParseBytes(payload)
	if interaction := root.Get("interaction"); interaction.IsObject() {
		root = interaction
	}

	countList := func(outputs gjson.Result) int {
		rasterCount := 0
		svgCount := 0
		outputs.ForEach(func(_, item gjson.Result) bool {
			switch interactionOutputImageKind(item) {
			case geminiImagePartRaster:
				rasterCount++
			case geminiImagePartSVG:
				svgCount++
			}
			return true
		})
		return max(rasterCount, svgCount)
	}

	if outputs := root.Get("outputs"); outputs.IsArray() && len(outputs.Array()) > 0 {
		return countList(outputs)
	}
	if steps := root.Get("steps"); steps.IsArray() {
		total := 0
		steps.ForEach(func(_, step gjson.Result) bool {
			if strings.EqualFold(strings.TrimSpace(step.Get("type").String()), "thought") {
				return true
			}
			if outputs := step.Get("outputs"); outputs.IsArray() && len(outputs.Array()) > 0 {
				total += countList(outputs)
				return true
			}
			if content := step.Get("content"); content.IsArray() && len(content.Array()) > 0 {
				total += countList(content)
			}
			return true
		})
		if total > 0 {
			return total
		}
	}
	return countGeminiInlineImageOutputs(payload)
}

func interactionOutputImageKind(item gjson.Result) geminiImagePartKind {
	if !item.IsObject() {
		return geminiImagePartNone
	}
	itemType := strings.ToLower(strings.TrimSpace(item.Get("type").String()))
	if itemType == "thought" || item.Get("thought").Bool() {
		return geminiImagePartNone
	}
	mimeType := item.Get("mime_type")
	if !mimeType.Exists() {
		mimeType = item.Get("mimeType")
	}
	normalizedMIME := strings.ToLower(strings.TrimSpace(mimeType.String()))
	kind := geminiImageKindForMIME(normalizedMIME)
	if kind == geminiImagePartNone && itemType == "image" {
		kind = geminiImagePartRaster
	}
	if kind == geminiImagePartNone {
		return geminiImagePartNone
	}
	for _, field := range []string{"data", "uri", "url", "file_uri", "fileUri"} {
		val := item.Get(field)
		if val.Type == gjson.String && strings.TrimSpace(val.String()) != "" {
			return kind
		}
	}
	return geminiImagePartNone
}
