package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/pkg/antigravity"
	"github.com/TokenFlux/TokenRouter/internal/pkg/claude"
	"github.com/TokenFlux/TokenRouter/internal/pkg/geminicli"
	"github.com/TokenFlux/TokenRouter/internal/util/httputil"
)

// ChatGPT Codex 模型清单地址仅供管理员手动同步 OAuth 账号模型使用；
// fork 已移除独立的 manifest 网关透传服务，不在此恢复任何代理路由。
var chatgptCodexModelsURL = "https://chatgpt.com/backend-api/codex/models"

// UpstreamModelSyncErrorKind 对模型同步失败类型做分类，便于安全映射到 HTTP 状态码。
type UpstreamModelSyncErrorKind string

const (
	// UpstreamModelSyncErrorConfiguration 表示账号或服务端配置不足，无法执行同步。
	UpstreamModelSyncErrorConfiguration UpstreamModelSyncErrorKind = "configuration"
	// UpstreamModelSyncErrorUnsupported 表示该账号形态暂不支持实时模型同步。
	UpstreamModelSyncErrorUnsupported UpstreamModelSyncErrorKind = "unsupported"
	// UpstreamModelSyncErrorUpstream 表示已配置的上游失败或返回不可用响应。
	UpstreamModelSyncErrorUpstream UpstreamModelSyncErrorKind = "upstream"
)

// UpstreamModelSyncError 包装内部失败细节，同时提供可安全返回给客户端的消息。
type UpstreamModelSyncError struct {
	StatusCode int
	Kind       UpstreamModelSyncErrorKind
	Message    string
	Err        error
	// 仅原生列表端点缺失或明确的边缘拦截允许尝试兼容列表，不用于生成请求重试。
	allowGeminiListFallback bool
}

func (e *UpstreamModelSyncError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err == nil {
		return e.Message
	}
	return e.Message + ": " + e.Err.Error()
}

func (e *UpstreamModelSyncError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// SafeMessage 返回可发送给 API 客户端的脱敏消息。
func (e *UpstreamModelSyncError) SafeMessage() string {
	if e == nil || strings.TrimSpace(e.Message) == "" {
		return "Failed to sync upstream models"
	}
	return e.Message
}

func newUpstreamModelSyncConfigError(message string, err error) error {
	return &UpstreamModelSyncError{Kind: UpstreamModelSyncErrorConfiguration, Message: message, Err: err}
}

func newUpstreamModelSyncUnsupportedError(message string, err error) error {
	return &UpstreamModelSyncError{Kind: UpstreamModelSyncErrorUnsupported, Message: message, Err: err}
}

func newUpstreamModelSyncUpstreamError(message string, err error) error {
	return &UpstreamModelSyncError{Kind: UpstreamModelSyncErrorUpstream, Message: message, Err: err}
}

// validateModelSyncProxy 确保模型与能力请求都遵守账号指定的代理。
func validateModelSyncProxy(account *Account) error {
	if account.ProxyID != nil && (account.Proxy == nil || account.Proxy.ID != *account.ProxyID ||
		!account.Proxy.IsActive() || account.Proxy.IsExpired(time.Now())) {
		return newUpstreamModelSyncConfigError("Configured proxy is unavailable", nil)
	}
	return nil
}

// FetchUpstreamSupportedModels 根据账号的上游 API 形态拉取实时支持模型列表。
func (s *AccountTestService) FetchUpstreamSupportedModels(ctx context.Context, account *Account) ([]string, error) {
	return s.fetchSupportedModels(ctx, account, nil)
}

// 管理员同步复用同一次列表请求，普通预览不保存能力。
func (s *AccountTestService) fetchSupportedModels(ctx context.Context, account *Account, catalog *UpstreamModelCatalog) ([]string, error) {
	if s == nil {
		return nil, newUpstreamModelSyncConfigError("Account test service is not configured", nil)
	}
	if account == nil {
		return nil, newUpstreamModelSyncConfigError("Account is required", nil)
	}
	// 必须在令牌刷新和模型请求之前检查代理，禁止已配置的代理失效后静默直连。
	if err := validateModelSyncProxy(account); err != nil {
		return nil, err
	}

	if account.Platform == PlatformAntigravity && account.Type != AccountTypeAPIKey {
		models, _, err := s.fetchAntigravityOAuthUpstreamModels(ctx, account)
		return models, err
	}

	if s.httpUpstream == nil {
		return nil, newUpstreamModelSyncConfigError("Upstream HTTP client is not configured", nil)
	}

	if account.IsGemini() && account.IsVertexServiceAccount() {
		models, err := s.fetchVertexGeminiUpstreamModels(ctx, account)
		return models, err
	}

	req, err := s.buildUpstreamModelsRequest(ctx, account)
	if err != nil {
		return nil, err
	}
	if account.IsAnthropic() {
		// 未保存账号的预览同样读取所有页，只返回 ID，不更新能力快照。
		catalog, err := s.readAnthropicModelCatalog(req, account)
		if err != nil {
			return nil, err
		}
		return catalog.Models, nil
	}

	models, err := s.fetchUpstreamModelsWithRequest(req, account, catalog)
	var nativeErr *UpstreamModelSyncError
	if err == nil || !account.HasGeminiThirdPartyBaseURL() ||
		!errors.As(err, &nativeErr) || !nativeErr.allowGeminiListFallback || ctx.Err() != nil {
		return models, err
	}

	// 兼容请求只替换已校验 URL 的末尾路径，保留同站点及部署前缀，不使用响应中的跳转地址。
	// @project-doc docs/interfaces/gemini_upstream.md#gemini_model_list_sync
	const nativeModelsPath = "/v1beta/models"
	if !strings.HasSuffix(req.URL.Path, nativeModelsPath) {
		return nil, err
	}
	compatReq := req.Clone(ctx)
	compatReq.URL.Path = strings.TrimSuffix(req.URL.Path, nativeModelsPath) + "/v1/models"
	if compatReq.URL.RawPath != "" {
		compatReq.URL.RawPath = strings.TrimSuffix(req.URL.RawPath, nativeModelsPath) + "/v1/models"
	}
	compatReq.Header.Del("x-goog-api-key")
	compatReq.Header.Set("Authorization", "Bearer "+strings.TrimSpace(account.GetCredential("api_key")))
	models, compatErr := s.fetchUpstreamModelsWithRequest(compatReq, account, nil)
	if compatErr == nil {
		return models, nil
	}

	// 只合并已经脱敏的诊断文案，不能将上游 HTML、网络错误或凭据送回管理页面。
	compatMessage := "Failed to request compatible model list"
	var syncErr *UpstreamModelSyncError
	if errors.As(compatErr, &syncErr) {
		compatMessage = syncErr.SafeMessage()
	}
	return nil, newUpstreamModelSyncUpstreamError(
		fmt.Sprintf("Gemini /v1beta/models: %s; compatible /v1/models: %s", nativeErr.SafeMessage(), compatMessage),
		compatErr,
	)
}

// fetchUpstreamModelsWithRequest 统一处理单次列表请求，复用代理、TLS、响应大小限制和模型解析。
func (s *AccountTestService) fetchUpstreamModelsWithRequest(req *http.Request, account *Account, catalog *UpstreamModelCatalog) ([]string, error) {
	body, err := s.readUpstreamModelsResponse(req, account)
	if err != nil {
		return nil, err
	}
	extractModels := extractUpstreamModelIDs
	if account.IsGrok() {
		extractModels = extractGrokUpstreamModelIDs
	} else if catalog != nil {
		extractModels = func(body []byte) ([]string, error) {
			collect := catalog.collectInputModalities
			if account.IsOpenAIOAuthLike() {
				collect = catalog.collectCodexMetadata
			}
			return extractUpstreamModelIDsWithSelector(body, collect)
		}
	}
	models, err := extractModels(body)
	if err != nil {
		return nil, newUpstreamModelSyncUpstreamError("Upstream model list response was not valid JSON", err)
	}
	if len(models) == 0 {
		return nil, newUpstreamModelSyncUpstreamError("Upstream returned no supported models", nil)
	}

	return s.appendClineRecommendedModels(req, account, models), nil
}

// readUpstreamModelsResponse 保留第三方网关兼容判断并限制响应大小。
func (s *AccountTestService) readUpstreamModelsResponse(req *http.Request, account *Account) ([]byte, error) {
	return s.readUpstreamModelsResponseWithLimit(req, account, resolveModelsListReadLimit(s.cfg))
}

// 分页同步传入整份目录的剩余预算，仍由同一传输路径处理代理、认证和响应错误。
func (s *AccountTestService) readUpstreamModelsResponseWithLimit(req *http.Request, account *Account, bodyLimit int64) ([]byte, error) {
	proxyURL := upstreamModelsProxyURL(account)
	resp, err := s.doUpstreamModelsRequest(req, proxyURL, account)
	if err != nil {
		return nil, newUpstreamModelSyncUpstreamError("Failed to request upstream model list", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, bodyLimit+1))
	if err != nil {
		return nil, newUpstreamModelSyncUpstreamError("Failed to read upstream model list", err)
	}
	if int64(len(body)) > bodyLimit {
		return nil, newUpstreamModelSyncUpstreamError("Upstream model list response is too large", fmt.Errorf("response exceeds %d bytes", bodyLimit))
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		message := fmt.Sprintf("Upstream model list request failed with HTTP %d", resp.StatusCode)
		// JSON 权限错误即使经过 Cloudflare 也不能触发兼容重试，避免掩盖真实鉴权问题。
		isHTML := strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") ||
			strings.HasPrefix(strings.TrimSpace(string(body)), "<")
		preview := strings.ToLower(httputil.TruncateBody(body, 4096))
		explicitBlock := strings.Contains(preview, "cloudflare") &&
			(strings.Contains(preview, "sorry, you have been blocked") || strings.Contains(preview, "access denied"))
		cloudflareBlocked := resp.StatusCode == http.StatusForbidden && isHTML && !json.Valid(body) &&
			httputil.IsCloudflareChallengeResponse(resp.StatusCode, resp.Header, body) &&
			(explicitBlock || strings.EqualFold(resp.Header.Get("cf-mitigated"), "challenge") ||
				strings.Contains(preview, "__cf_chl_") || strings.Contains(preview, "challenge-platform") ||
				strings.Contains(preview, "just a moment"))
		if cloudflareBlocked {
			message += " (Cloudflare blocked the API request; check upstream API access rules)"
		}
		return nil, &UpstreamModelSyncError{
			Kind: UpstreamModelSyncErrorUpstream, Message: message, StatusCode: resp.StatusCode,
			Err: fmt.Errorf("upstream model list returned HTTP %d", resp.StatusCode),
			allowGeminiListFallback: resp.StatusCode == http.StatusNotFound ||
				resp.StatusCode == http.StatusMethodNotAllowed || cloudflareBlocked,
		}
	}

	return body, nil
}

func (s *AccountTestService) buildUpstreamModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	switch {
	case account.Platform == PlatformAntigravity:
		return s.buildAntigravityAPIKeyModelsRequest(ctx, account)
	case account.IsGrok():
		return s.buildGrokUpstreamModelsRequest(ctx, account)
	case account.IsOpenAI() || account.IsMultiProtocolAPIKey():
		// 国产 OpenAI 兼容供应商（kimi/zhipu/deepseek）复用 OpenAI /v1/models 探测。
		return s.buildOpenAIUpstreamModelsRequest(ctx, account)
	case account.IsGemini():
		return s.buildGeminiUpstreamModelsRequest(ctx, account)
	case account.IsAnthropic():
		return s.buildAnthropicUpstreamModelsRequest(ctx, account)
	default:
		return nil, newUpstreamModelSyncUnsupportedError(
			fmt.Sprintf("Unsupported platform for upstream model sync: %s", account.Platform), nil,
		)
	}
}

// buildGrokUpstreamModelsRequest 为 Grok 账号构造与真实转发地址一致的模型列表请求。
func (s *AccountTestService) buildGrokUpstreamModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	if account == nil {
		return nil, newUpstreamModelSyncConfigError("Account is required", nil)
	}

	var (
		authToken         string
		normalizedBaseURL string
		isOAuth           = account.IsGrokOAuth()
	)
	switch account.Type {
	case AccountTypeAPIKey:
		authToken = strings.TrimSpace(account.GetCredential("api_key"))
		if authToken == "" {
			return nil, newUpstreamModelSyncConfigError("No Grok API key is available", nil)
		}

		baseURL := strings.TrimSpace(account.GetGrokBaseURL())
		validatedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
		if err != nil {
			return nil, newUpstreamModelSyncConfigError("Invalid Grok base URL", err)
		}
		normalizedBaseURL = validatedBaseURL
	case AccountTypeOAuth:
		if s.grokTokenProvider == nil {
			return nil, newUpstreamModelSyncConfigError("Grok token provider is not configured", nil)
		}
		accessToken, err := s.grokTokenProvider.GetAccessTokenForManualTest(ctx, account)
		if err != nil {
			return nil, newUpstreamModelSyncUpstreamError("Failed to get Grok access token", err)
		}
		authToken = strings.TrimSpace(accessToken)
		if authToken == "" {
			return nil, newUpstreamModelSyncConfigError("No Grok access token is available", nil)
		}

		validator, err := grokBaseURLValidator(account, s.cfg)
		if err != nil {
			return nil, newUpstreamModelSyncConfigError("Invalid Grok base URL", err)
		}
		baseURL := account.GetGrokBaseURL()
		if s.settingService != nil {
			baseURL = s.settingService.ResolveGrokBaseURL(ctx, account)
		}
		validatedBaseURL, err := validator(baseURL)
		if err != nil {
			return nil, newUpstreamModelSyncConfigError("Invalid Grok base URL", err)
		}
		normalizedBaseURL = validatedBaseURL
	default:
		return nil, newUpstreamModelSyncUnsupportedError(
			fmt.Sprintf("Unsupported Grok account type for upstream model sync: %s", account.Type), nil,
		)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildOpenAIModelsURL(normalizedBaseURL), nil)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Grok model list URL", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+authToken)
	if isOAuth {
		// 共享 HTTP 传输层会为官方 CLI 代理添加客户端标识和版本；
		// 账号身份请求头只能发送到这个可信主机。
		applyGrokCLIHeaders(req.Header)
		if isGrokCLIProxyTarget(req.URL.String()) {
			if userID := strings.TrimSpace(account.GetCredential("sub")); userID != "" {
				req.Header.Set("X-UserID", userID)
			}
			if email := strings.TrimSpace(account.GetCredential("email")); email != "" {
				req.Header.Set("X-Email", email)
			}
		}
	}
	applyOpenCodeUpstreamUserAgent(account, req.URL.String(), req.Header)
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)
	return req, nil
}

func (s *AccountTestService) buildAnthropicUpstreamModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	if account.IsBedrock() || account.Type == AccountTypeServiceAccount {
		return nil, newUpstreamModelSyncUnsupportedError(
			fmt.Sprintf("Unsupported Anthropic account type for upstream model sync: %s", account.Type), nil,
		)
	}

	baseURL := "https://api.anthropic.com"
	authHeaderName := ""
	authHeaderValue := ""
	apiKeyAuthToken := ""
	betaHeader := ""

	if account.IsOAuth() {
		accessToken := strings.TrimSpace(account.GetCredential("access_token"))
		if accessToken == "" && s.claudeTokenProvider != nil {
			token, tokenErr := s.claudeTokenProvider.GetAccessToken(ctx, account)
			if tokenErr != nil {
				return nil, newUpstreamModelSyncUpstreamError("Failed to get Anthropic access token", tokenErr)
			}
			accessToken = strings.TrimSpace(token)
		}
		if accessToken == "" {
			return nil, newUpstreamModelSyncConfigError("No Anthropic access token is available", nil)
		}
		authHeaderName = "Authorization"
		authHeaderValue = "Bearer " + accessToken
		betaHeader = claude.DefaultBetaHeader
	} else if account.Type == AccountTypeAPIKey {
		apiKey := strings.TrimSpace(account.GetCredential("api_key"))
		if apiKey == "" {
			return nil, newUpstreamModelSyncConfigError("No Anthropic API key is available", nil)
		}
		baseURL = getAnthropicGatewayBaseURL(account)
		if strings.TrimSpace(baseURL) == "" {
			baseURL = "https://api.anthropic.com"
		}
		apiKeyAuthToken = apiKey
		betaHeader = claude.APIKeyBetaHeader
	} else {
		return nil, newUpstreamModelSyncUnsupportedError(
			fmt.Sprintf("Unsupported Anthropic account type for upstream model sync: %s", account.Type), nil,
		)
	}

	normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Anthropic base URL", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildV1ModelsURL(normalizedBaseURL), nil)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Anthropic model list URL", err)
	}
	for key, value := range claude.DefaultHeaders() {
		req.Header.Set(key, value)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", betaHeader)
	if authHeaderName != "" {
		req.Header.Set(authHeaderName, authHeaderValue)
	} else {
		setAnthropicAPIKeyAuthHeader(req.Header, account, apiKeyAuthToken)
	}
	// 账号级请求头覆写：模型列表探测与真实转发保持一致的最终头
	applyOpenCodeUpstreamUserAgent(account, req.URL.String(), req.Header)
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)
	return req, nil
}

func (s *AccountTestService) buildAntigravityAPIKeyModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	if account.Type != AccountTypeAPIKey {
		return nil, newUpstreamModelSyncUnsupportedError(
			fmt.Sprintf("Unsupported Antigravity account type for upstream model sync: %s", account.Type), nil,
		)
	}
	apiKey := strings.TrimSpace(account.GetCredential("api_key"))
	if apiKey == "" {
		return nil, newUpstreamModelSyncConfigError("No Antigravity API key is available", nil)
	}

	baseURL := strings.TrimRight(strings.TrimSpace(account.GetCredential("base_url")), "/")
	if baseURL == "" {
		return nil, newUpstreamModelSyncConfigError("Antigravity API-key base URL is required for upstream model sync", nil)
	}
	if !strings.HasSuffix(strings.ToLower(baseURL), "/antigravity") {
		return nil, newUpstreamModelSyncUnsupportedError(
			"Antigravity API-key upstream model sync requires a compatible gateway base URL ending in /antigravity; use Antigravity OAuth for official Cloud Code upstreams",
			nil,
		)
	}
	normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Antigravity base URL", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildV1ModelsURL(normalizedBaseURL), nil)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Antigravity model list URL", err)
	}
	for key, value := range claude.DefaultHeaders() {
		req.Header.Set(key, value)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", claude.APIKeyBetaHeader)
	req.Header.Set("x-api-key", apiKey)
	return req, nil
}

func (s *AccountTestService) buildOpenAIUpstreamModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	if account.IsOpenAIOAuth() {
		return s.buildOpenAIOAuthUpstreamModelsRequest(ctx, account)
	}
	if account.Type != AccountTypeAPIKey {
		return nil, newUpstreamModelSyncUnsupportedError(
			fmt.Sprintf("Unsupported OpenAI account type for upstream model sync: %s", account.Type), nil,
		)
	}
	apiKey := strings.TrimSpace(account.GetOpenAIProtocolAPIKey())
	if apiKey == "" {
		return nil, newUpstreamModelSyncConfigError("No OpenAI API key is available", nil)
	}

	// 协议感知：Anthropic 协议账号的凭证 base_url 指向 /anthropic 端点，模型
	// 列表同步需使用 OpenAI 格式 base（供应商 × 模式默认）。
	baseURL := account.GetOpenAIFormatBaseURL()
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://api.openai.com"
	}
	normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid OpenAI base URL", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildOpenAIModelsURL(normalizedBaseURL), nil)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid OpenAI model list URL", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	// 账号级请求头覆写：模型列表探测与真实转发保持一致的最终头
	applyOpenCodeUpstreamUserAgent(account, req.URL.String(), req.Header)
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)
	return req, nil
}

// buildOpenAIOAuthUpstreamModelsRequest 使用 ChatGPT Codex 模型清单。
// OAuth 订阅不提供公开的 Platform API /v1/models 端点，按 API Key 账号处理会导致
// 管理员同步按钮在本地直接失败。
func (s *AccountTestService) buildOpenAIOAuthUpstreamModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	credentialAccount, err := resolveCredentialAccount(ctx, s.accountRepo, account)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Failed to resolve OpenAI account credentials", err)
	}
	if credentialAccount == nil {
		return nil, newUpstreamModelSyncConfigError("OpenAI account credentials are unavailable", nil)
	}
	if !credentialAccount.IsOpenAIOAuth() {
		return nil, newUpstreamModelSyncUnsupportedError(
			fmt.Sprintf("Unsupported OpenAI account type for upstream model sync: %s", credentialAccount.Type), nil,
		)
	}

	// 查询参数和请求头使用同一份自动维护的身份，避免版本刷新时出现错配。
	identity := resolveCodexOutboundIdentity(credentialAccount.GetOpenAIUserAgent())
	modelsURL, err := buildCodexModelsManifestURL(
		chatgptCodexModelsURL,
		false,
		identity.version,
	)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid OpenAI Codex model list URL", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL.String(), nil)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid OpenAI Codex model list request", err)
	}

	if credentialAccount.IsOpenAIAgentIdentity() {
		authHeaders, authErr := buildAgentIdentityAuthenticationHeaders(
			ctx,
			s.accountRepo,
			s.agentIdentityWS,
			&s.agentIdentityTaskMu,
			credentialAccount,
		)
		if authErr != nil {
			return nil, newUpstreamModelSyncUpstreamError("Failed to build OpenAI Agent Identity authentication", authErr)
		}
		for key, values := range authHeaders {
			for _, value := range values {
				req.Header.Add(key, value)
			}
		}
	} else {
		accessToken := strings.TrimSpace(credentialAccount.GetOpenAIAccessToken())
		if accessToken == "" {
			return nil, newUpstreamModelSyncConfigError("No OpenAI access token is available", nil)
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}

	req.Header.Set("Accept", "application/json")
	req.Header.Set("Originator", identity.originator)
	req.Header.Set("User-Agent", identity.userAgent)
	req.Header.Set("Version", identity.version)
	setOpenAIChatGPTAccountHeaders(req.Header, credentialAccount)
	applyOpenCodeUpstreamUserAgent(credentialAccount, req.URL.String(), req.Header)
	credentialAccount.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)
	enforceCodexIdentityHeadersWithUA(req.Header, identity.userAgent)
	return req, nil
}

func (s *AccountTestService) buildGeminiUpstreamModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	baseURL := account.GetGeminiBaseURL(geminicli.AIStudioBaseURL)
	if strings.TrimSpace(baseURL) == "" {
		baseURL = geminicli.AIStudioBaseURL
	}
	normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Gemini base URL", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildGeminiModelsURL(normalizedBaseURL), nil)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Gemini model list URL", err)
	}
	req.Header.Set("Accept", "application/json")

	switch account.Type {
	case AccountTypeAPIKey:
		apiKey := strings.TrimSpace(account.GetCredential("api_key"))
		if apiKey == "" {
			return nil, newUpstreamModelSyncConfigError("No Gemini API key is available", nil)
		}
		req.Header.Set("x-goog-api-key", apiKey)
	case AccountTypeOAuth:
		if strings.TrimSpace(account.GetCredential("project_id")) != "" {
			return nil, newUpstreamModelSyncUnsupportedError("Gemini Code Assist model listing is not supported by this sync button", nil)
		}
		if s.geminiTokenProvider == nil {
			return nil, newUpstreamModelSyncConfigError("Gemini token provider is not configured", nil)
		}
		accessToken, tokenErr := s.geminiTokenProvider.GetAccessToken(ctx, account)
		if tokenErr != nil {
			return nil, newUpstreamModelSyncUpstreamError("Failed to get Gemini access token", tokenErr)
		}
		accessToken = strings.TrimSpace(accessToken)
		if accessToken == "" {
			return nil, newUpstreamModelSyncConfigError("No Gemini access token is available", nil)
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
	default:
		return nil, newUpstreamModelSyncUnsupportedError(
			fmt.Sprintf("Unsupported Gemini account type for upstream model sync: %s", account.Type), nil,
		)
	}

	return req, nil
}

func (s *AccountTestService) fetchAntigravityOAuthUpstreamModels(ctx context.Context, account *Account) ([]string, []byte, error) {
	if s.antigravityGatewayService == nil || s.antigravityGatewayService.GetTokenProvider() == nil {
		return nil, nil, newUpstreamModelSyncConfigError("Antigravity token provider is not configured", nil)
	}

	accessToken, err := s.antigravityGatewayService.GetTokenProvider().GetAccessToken(ctx, account)
	if err != nil {
		return nil, nil, newUpstreamModelSyncUpstreamError("Failed to get Antigravity access token", err)
	}
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return nil, nil, newUpstreamModelSyncConfigError("No Antigravity access token is available", nil)
	}

	client, err := antigravity.NewClient(upstreamModelsProxyURL(account))
	if err != nil {
		return nil, nil, newUpstreamModelSyncConfigError("Failed to configure Antigravity client", err)
	}
	modelsResp, raw, err := client.FetchAvailableModelsFromURL(
		ctx,
		resolveAntigravityForwardBaseURL(account),
		accessToken,
		strings.TrimSpace(account.GetCredential("project_id")),
		resolveModelsListReadLimit(s.cfg),
	)
	if err != nil {
		return nil, nil, newUpstreamModelSyncUpstreamError("Failed to fetch Antigravity available models", err)
	}
	if modelsResp == nil || len(modelsResp.Models) == 0 {
		return nil, nil, newUpstreamModelSyncUpstreamError("Upstream returned no supported models", nil)
	}

	models := make([]string, 0, len(modelsResp.Models))
	for modelID := range modelsResp.Models {
		models = append(models, strings.TrimSpace(modelID))
	}
	body, err := json.Marshal(raw)
	if err != nil {
		return nil, nil, newUpstreamModelSyncUpstreamError("Failed to read Antigravity model metadata", err)
	}
	return dedupeAndSortModelIDs(models), body, nil
}

func (s *AccountTestService) doUpstreamModelsRequest(req *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	// 模型列表携带账号凭据；重定向不能将 Authorization 或 x-goog-api-key 转交其它地址。
	req = req.WithContext(WithHTTPUpstreamRedirectsDisabled(req.Context()))
	if s.tlsFPProfileService == nil {
		return s.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, nil)
	}
	return s.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, s.tlsFPProfileService.ResolveTLSProfile(account))
}

func upstreamModelsProxyURL(account *Account) string {
	if account != nil && account.ProxyID != nil && account.Proxy != nil {
		return account.Proxy.URL()
	}
	return ""
}

func buildV1ModelsURL(base string) string {
	normalized := strings.TrimRight(strings.TrimSpace(base), "/")
	if strings.HasSuffix(normalized, "/v1/models") {
		return normalized
	}
	if strings.HasSuffix(normalized, "/v1") {
		return normalized + "/models"
	}
	return normalized + "/v1/models"
}

func buildOpenAIModelsURL(base string) string {
	return buildOpenAIEndpointURL(base, "/v1/models")
}

// buildVertexPublisherModelsURL 构造 Google 发布方模型列表地址。该接口只有 v1beta1 版本，pageSize 上限 300。
func buildVertexPublisherModelsURL(location, pageToken string) (string, error) {
	location = strings.TrimSpace(location)
	if location == "" {
		location = vertexDefaultLocation
	}
	if !vertexLocationPattern.MatchString(location) {
		return "", fmt.Errorf("invalid vertex location: %s", location)
	}
	host := vertexAPIHost(location)
	query := url.Values{"pageSize": []string{strconv.Itoa(vertexPublisherModelsPageSize)}}
	if pageToken != "" {
		query.Set("pageToken", pageToken)
	}
	return fmt.Sprintf("https://%s/v1beta1/publishers/google/models?%s", host, query.Encode()), nil
}

func buildGeminiModelsURL(base string) string {
	normalized := strings.TrimRight(strings.TrimSpace(base), "/")
	if strings.HasSuffix(normalized, "/v1beta/models") {
		return normalized
	}
	if strings.HasSuffix(normalized, "/v1beta") {
		return normalized + "/models"
	}
	return normalized + "/v1beta/models"
}

type upstreamModelEntry struct {
	ServiceTiers     json.RawMessage `json:"service_tiers"`
	ID               string          `json:"id"`
	Slug             string          `json:"slug"`
	Model            string          `json:"model"`
	ModelID          string          `json:"modelId"`
	ModelIDSnake     string          `json:"model_id"`
	Name             string          `json:"name"`
	Meta             json.RawMessage `json:"_meta"`
	InputModalities  json.RawMessage `json:"input_modalities"`
	Modalities       json.RawMessage `json:"modalities"`
	DisplayName      json.RawMessage `json:"display_name"`
	ContextWindow    json.RawMessage `json:"context_window"`
	MaxContextWindow json.RawMessage `json:"max_context_window"`
}

// 可选模态字段不影响旧版型号解析。只保留标准模态名，不落库其它上游字段。
func (catalog *UpstreamModelCatalog) collectInputModalities(entry upstreamModelEntry) string {
	id := upstreamModelEntryID(entry)
	if id == "" {
		return id
	}
	var input []string
	if len(entry.InputModalities) == 0 || json.Unmarshal(entry.InputModalities, &input) != nil || len(input) == 0 {
		var nested struct {
			Input []string `json:"input"`
		}
		if len(entry.Modalities) == 0 || json.Unmarshal(entry.Modalities, &nested) != nil {
			return id
		}
		input = nested.Input
	}
	// 上游也会按 MIME 类型列举输入能力，只提取支持的主类型。
	for i, value := range input {
		if kind, _, ok := strings.Cut(strings.ToLower(strings.TrimSpace(value)), "/"); ok {
			switch kind {
			case "image", "text", "audio":
				input[i] = kind
			}
		}
	}
	if values := sanitizeModalities(input); len(values) > 0 {
		if catalog.Metadata == nil {
			catalog.Metadata = make(map[string]UpstreamModelMetadata)
		}
		catalog.Metadata[id] = UpstreamModelMetadata{InputModalities: values}
	}
	return id
}

type upstreamModelEntryMetadata struct {
	ID           string `json:"id"`
	Model        string `json:"model"`
	ModelID      string `json:"modelId"`
	ModelIDSnake string `json:"model_id"`
	Name         string `json:"name"`
}

func extractUpstreamModelIDs(body []byte) ([]string, error) {
	return extractUpstreamModelIDsWithSelector(body, upstreamModelEntryID)
}

func extractGrokUpstreamModelIDs(body []byte) ([]string, error) {
	return extractUpstreamModelIDsWithSelector(body, grokUpstreamModelEntryID)
}

func extractUpstreamModelIDsWithSelector(body []byte, selectID func(upstreamModelEntry) string) ([]string, error) {
	var response struct {
		Data   []upstreamModelEntry `json:"data"`
		Models []upstreamModelEntry `json:"models"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		var arrayResponse []upstreamModelEntry
		if arrayErr := json.Unmarshal(body, &arrayResponse); arrayErr != nil {
			return nil, fmt.Errorf("parse upstream model list: %w", err)
		}

		models := make([]string, 0, len(arrayResponse))
		for _, entry := range arrayResponse {
			models = append(models, selectID(entry))
		}
		return dedupeAndSortModelIDs(models), nil
	}

	models := make([]string, 0, len(response.Data)+len(response.Models))
	for _, entry := range response.Data {
		models = append(models, selectID(entry))
	}
	for _, entry := range response.Models {
		models = append(models, selectID(entry))
	}

	if len(models) == 0 {
		var arrayResponse []upstreamModelEntry
		if err := json.Unmarshal(body, &arrayResponse); err == nil {
			for _, entry := range arrayResponse {
				models = append(models, selectID(entry))
			}
		}
	}

	return dedupeAndSortModelIDs(models), nil
}

func upstreamModelEntryID(entry upstreamModelEntry) string {
	modelID := strings.TrimSpace(entry.ID)
	if modelID == "" {
		modelID = strings.TrimSpace(entry.Slug)
	}
	if modelID == "" {
		modelID = strings.TrimSpace(entry.Name)
	}
	return strings.TrimPrefix(modelID, "models/")
}

func grokUpstreamModelEntryID(entry upstreamModelEntry) string {
	candidates := []string{
		entry.Model,
		entry.ModelID,
		entry.ModelIDSnake,
		entry.ID,
	}
	if len(entry.Meta) > 0 {
		var meta upstreamModelEntryMetadata
		if err := json.Unmarshal(entry.Meta, &meta); err == nil {
			candidates = append(candidates,
				meta.Model,
				meta.ModelID,
				meta.ModelIDSnake,
				meta.ID,
				meta.Name,
			)
		}
	}
	// `name` 在 Grok 模型目录中是展示名称，只作为协议模型 ID 之后的兼容兜底。
	candidates = append(candidates, entry.Name)
	for _, candidate := range candidates {
		modelID := strings.TrimSpace(candidate)
		if modelID != "" {
			return strings.TrimPrefix(modelID, "models/")
		}
	}
	return ""
}

func dedupeAndSortModelIDs(models []string) []string {
	seen := make(map[string]struct{}, len(models))
	result := make([]string, 0, len(models))
	for _, model := range models {
		model = strings.TrimSpace(model)
		if model == "" {
			continue
		}
		if _, exists := seen[model]; exists {
			continue
		}
		seen[model] = struct{}{}
		result = append(result, model)
	}
	sort.Strings(result)
	return result
}

// buildCodexModelsManifestURL 为手动模型同步构造带 client_version 的清单 URL。
// appendModelsPath 仅保留兼容调用方的参数，当前 OAuth 同步固定使用 false。
func buildCodexModelsManifestURL(endpoint string, appendModelsPath bool, clientVersion string) (*url.URL, error) {
	requestURL, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	if requestURL.Fragment != "" {
		return nil, fmt.Errorf("URL fragments are not supported")
	}
	query := requestURL.Query()
	requestURL.RawQuery = ""
	requestURL.ForceQuery = false
	if appendModelsPath {
		requestURL, err = url.Parse(buildOpenAIModelsURL(requestURL.String()))
		if err != nil {
			return nil, err
		}
	}
	query.Set("client_version", clientVersion)
	requestURL.RawQuery = query.Encode()
	return requestURL, nil
}

const vertexGooglePublisherModelPrefix = "publishers/google/models/"

const vertexPublisherModelsPageSize = 300

const vertexPublisherModelsMaxPages = 20

func (s *AccountTestService) fetchVertexGeminiUpstreamModels(ctx context.Context, account *Account) ([]string, error) {
	if account.IsVertexAPIKey() {
		return nil, newUpstreamModelSyncUnsupportedError("Vertex API key accounts do not support upstream model listing", nil)
	}
	if _, err := parseVertexServiceAccountKey(account); err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Vertex service account credentials", err)
	}
	location := account.VertexLocation("")
	if _, err := buildVertexPublisherModelsURL(location, ""); err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Vertex location", err)
	}
	if s.geminiTokenProvider == nil {
		return nil, newUpstreamModelSyncConfigError("Gemini token provider is not configured", nil)
	}
	accessToken, err := s.geminiTokenProvider.GetAccessToken(ctx, account)
	if err != nil {
		return nil, newUpstreamModelSyncUpstreamError("Failed to get Vertex access token", err)
	}
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return nil, newUpstreamModelSyncConfigError("No Vertex access token is available", nil)
	}

	return listVertexGeminiPublisherModels(location, func(page int, listURL string) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
		if err != nil {
			return nil, newUpstreamModelSyncConfigError("Invalid Vertex model list URL", err)
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Authorization", "Bearer "+accessToken)

		body, err := s.readUpstreamModelsResponse(req, account)
		if err != nil {
			// 只有首页的 404/405 表示列表端点不可用；翻页途中的失败不触发配置模型回退。
			var syncErr *UpstreamModelSyncError
			if page > 0 && errors.As(err, &syncErr) {
				syncErr.StatusCode = 0
			}
			return nil, err
		}
		return body, nil
	})
}

func listVertexGeminiPublisherModels(location string, fetchPage func(page int, listURL string) ([]byte, error)) ([]string, error) {
	models := make([]string, 0)
	pageToken := ""
	for page := 0; page < vertexPublisherModelsMaxPages; page++ {
		listURL, err := buildVertexPublisherModelsURL(location, pageToken)
		if err != nil {
			return nil, newUpstreamModelSyncConfigError("Invalid Vertex location", err)
		}
		body, err := fetchPage(page, listURL)
		if err != nil {
			return nil, err
		}
		var response struct {
			PublisherModels []struct {
				Name string `json:"name"`
			} `json:"publisherModels"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := json.Unmarshal(body, &response); err != nil {
			return nil, newUpstreamModelSyncUpstreamError("Upstream model list response was not valid JSON", err)
		}
		for _, entry := range response.PublisherModels {
			name := strings.TrimSpace(entry.Name)
			if !strings.HasPrefix(name, vertexGooglePublisherModelPrefix) {
				continue
			}
			modelID := strings.TrimPrefix(name, vertexGooglePublisherModelPrefix)
			if strings.HasPrefix(modelID, "gemini-") && len(modelID) > len("gemini-") {
				models = append(models, modelID)
			}
		}

		pageToken = strings.TrimSpace(response.NextPageToken)
		if pageToken == "" {
			if len(models) == 0 {
				return nil, newUpstreamModelSyncUpstreamError("Upstream returned no supported models", nil)
			}
			return dedupeAndSortModelIDs(models), nil
		}
	}
	return nil, newUpstreamModelSyncUpstreamError(
		"Upstream model list pagination did not finish",
		fmt.Errorf("more than %d pages", vertexPublisherModelsMaxPages),
	)
}
