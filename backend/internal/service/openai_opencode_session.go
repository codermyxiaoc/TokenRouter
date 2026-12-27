package service

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

const (
	commandCodeSessionHeader        = "CommandCode-Session-Id"
	openCodeSessionHeader           = "X-OpenCode-Session"
	openCodeInboundBodyContextKey   = "opencode_inbound_body"
	defaultOpenCodeUserAgentVersion = "1.19.6"
)

// 账号级显式覆写优先。环境变量只接受三段数字版本，不允许注入新请求头。
var (
	commandCodeSessionPattern       = regexp.MustCompile(`^[ -~]{1,256}$`)
	openCodeUserAgentVersionPattern = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	openCodeUpstreamUserAgent       = "opencode/" + resolveOpenCodeUserAgentVersion(os.Getenv("OPENCODE_USER_AGENT_VERSION"))
)

func resolveOpenCodeUserAgentVersion(value string) string {
	if version := NormalizeOpenCodeUserAgentVersion(value); version != "" {
		return version
	}
	return defaultOpenCodeUserAgentVersion
}

// NormalizeOpenCodeUserAgentVersion 只接受完整的客户端版本号。
func NormalizeOpenCodeUserAgentVersion(value string) string {
	value = strings.TrimSpace(value)
	if !openCodeUserAgentVersionPattern.MatchString(value) {
		return ""
	}
	return value
}

// rememberOpenCodeInboundBody 保存最初入站请求，避免协议转换丢失会话字段。
func rememberOpenCodeInboundBody(c *gin.Context, body []byte) {
	if c == nil || len(body) == 0 {
		return
	}
	if _, exists := c.Get(openCodeInboundBodyContextKey); !exists {
		// 只保存实际会话标识，避免把整个请求体留到异步阶段。
		c.Set(openCodeInboundBodyContextKey, openCodeSessionHintBody(sanitizeSessionID(openCodeSessionIDFromPayload(body))))
	}
}

// 直接复用 HTTP 转发视图。换号或协议转换不能覆盖首次入站身份，WS 封装仍按原规则解包。
func rememberOpenCodeInboundSessionFromView(c *gin.Context, view *openAIRequestView) {
	if c == nil || view == nil || len(view.body) == 0 {
		return
	}
	if _, exists := c.Get(openCodeInboundBodyContextKey); exists {
		return
	}
	if view.ResponseCreate {
		rememberOpenCodeInboundBody(c, view.body)
		return
	}
	sessionID := view.PromptCacheKey
	if sessionID == "" {
		sessionID = openCodeSessionIDFromMetadataUserID(view.MetadataUserID)
	}
	c.Set(openCodeInboundBodyContextKey, openCodeSessionHintBody(sanitizeSessionID(sessionID)))
}

func openCodeInboundBodies(c *gin.Context) [][]byte {
	if c == nil {
		return nil
	}
	raw, ok := c.Get(openCodeInboundBodyContextKey)
	if !ok {
		return nil
	}
	body, ok := raw.([]byte)
	if !ok || len(body) == 0 {
		return nil
	}
	return [][]byte{body}
}

// @project-doc docs/interfaces/opencode_upstream.md#opencode_session_and_billing
// applyOpenCodeSessionHeader 按调用方会话、原始请求字段、账号覆写顺序派生缓存会话。
// GO 探针缺少会话时仅为当前请求生成随机值，跨租户的同名会话保持隔离。
func applyOpenCodeSessionHeader(c *gin.Context, account *Account, targetURL string, headers http.Header, bodies ...[]byte) {
	if account == nil || account.Type != AccountTypeAPIKey || headers == nil {
		return
	}
	// Command Code 要求推理请求提供可打印的 ASCII 会话标识。
	// https://commandcode.ai/docs/provider#session-id
	if isOfficialCommandCodeHost(targetURL) {
		if override := existingSessionHeader(headers, commandCodeSessionHeader); commandCodeSessionPattern.MatchString(strings.TrimSpace(override)) {
			return
		}
		var id string
		if c != nil && c.Request != nil {
			id = strings.TrimSpace(c.GetHeader(commandCodeSessionHeader))
		}
		if !commandCodeSessionPattern.MatchString(id) {
			id = resolveOpenCodeSessionID(c, nil, false, append(openCodeInboundBodies(c), bodies...)...)
		}
		if !commandCodeSessionPattern.MatchString(id) {
			id = uuid.NewString()
		}
		deleteOpenAIHeaderEqualFold(headers, commandCodeSessionHeader)
		headers.Set(commandCodeSessionHeader, id)
		return
	}
	if !shouldSendOpenCodeSessionHeader(account, targetURL) {
		return
	}

	payloads := append(openCodeInboundBodies(c), bodies...)
	sessionID := resolveOpenCodeSessionID(c, headers, shouldGenerateOpenCodeSession(account, targetURL), payloads...)
	if sessionID == "" {
		return
	}
	for key := range headers {
		if strings.EqualFold(key, openCodeSessionHeader) {
			delete(headers, key)
		}
	}
	if account.IsOpenCodeGo() {
		if keyID := getAPIKeyIDFromContext(c); keyID > 0 {
			sessionID = isolateOpenAISessionID(keyID, sessionID)
		}
	}
	headers.Set(openCodeSessionHeader, sessionID)
}

func shouldSendOpenCodeSessionHeader(account *Account, targetURL string) bool {
	if account != nil && account.IsOpenCodeGoPlan() {
		return true
	}
	return isOfficialOpenCodeHost(targetURL)
}

func shouldGenerateOpenCodeSession(account *Account, targetURL string) bool {
	if account != nil && account.IsOpenCodeGoPlan() {
		return true
	}
	parsed, err := url.Parse(targetURL)
	if err != nil {
		return false
	}
	return strings.EqualFold(parsed.Scheme, "https") &&
		strings.EqualFold(parsed.Hostname(), "opencode.ai") &&
		strings.Contains(parsed.Path, "/zen/go")
}

func isOfficialOpenCodeHost(targetURL string) bool {
	parsed, err := url.Parse(targetURL)
	if err != nil {
		return false
	}
	return strings.EqualFold(parsed.Scheme, "https") && strings.EqualFold(parsed.Hostname(), "opencode.ai")
}

// 只识别官方 HTTPS 主机，避免主机后缀或用户信息伪装命中。
func isOfficialCommandCodeHost(targetURL string) bool {
	parsed, err := url.Parse(targetURL)
	return err == nil && strings.EqualFold(parsed.Scheme, "https") && strings.EqualFold(parsed.Hostname(), "api.commandcode.ai")
}

// 在账号请求头覆写之前调用，避免客户端 UA 触发 Cloudflare 1010。
func applyOpenCodeUpstreamUserAgent(account *Account, targetURL string, headers http.Header) {
	if headers == nil {
		return
	}
	userAgent := ""
	switch {
	case isOfficialCommandCodeHost(targetURL):
		userAgent = CodexCanonicalUserAgent()
	case account != nil && account.IsOpenCodeGo(), isOfficialOpenCodeHost(targetURL):
		userAgent = openCodeUpstreamUserAgent
	default:
		return
	}
	for key := range headers {
		if strings.EqualFold(key, "User-Agent") {
			delete(headers, key)
		}
	}
	headers.Set("User-Agent", userAgent)
}

func resolveOpenCodeSessionID(c *gin.Context, headers http.Header, generate bool, bodies ...[]byte) string {
	if c != nil && c.Request != nil {
		if sessionID := sanitizeSessionID(c.GetHeader(openCodeSessionHeader)); sessionID != "" {
			return sessionID
		}
		if sessionID := sanitizeSessionID(explicitOpenAIHeaderSessionID(c)); sessionID != "" {
			return sessionID
		}
		if sessionID := sanitizeSessionID(ClaudeCodeSessionIDFromHeader(c)); sessionID != "" {
			return sessionID
		}
	}
	for _, body := range bodies {
		if sessionID := sanitizeSessionID(openCodeSessionIDFromPayload(body)); sessionID != "" {
			return sessionID
		}
	}
	if sessionID := sanitizeSessionID(existingSessionHeader(headers, openCodeSessionHeader)); sessionID != "" {
		return sessionID
	}
	if generate {
		if c != nil {
			const key = "opencode_generated_session"
			if value, exists := c.Get(key); exists {
				if session, ok := value.(string); ok {
					return session
				}
			}
			session := uuid.NewString()
			c.Set(key, session)
			return session
		}
		return uuid.NewString()
	}
	return ""
}

// openCodeSessionIDFromPayload 从协议约定字段提取稳定会话，不改变模型输入语义。
func openCodeSessionIDFromPayload(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	view := openAIRequestPayloadView(body)
	if sessionID := strings.TrimSpace(view.Get("prompt_cache_key").String()); sessionID != "" {
		return sessionID
	}
	return openCodeSessionIDFromMetadataUserID(view.Get("metadata.user_id").String())
}

func openCodeSessionIDFromMetadataUserID(userID string) string {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return ""
	}
	if strings.HasPrefix(userID, "{") {
		if sessionID := strings.TrimSpace(gjson.Get(userID, "session_id").String()); sessionID != "" {
			return sessionID
		}
	}
	return userID
}

func openCodeSessionHintBody(promptCacheKey string) []byte {
	key := strings.TrimSpace(promptCacheKey)
	if key == "" {
		return nil
	}
	// 使用 JSON 转义保证高位 Unicode 字符不会导致会话标识被截断。
	encoded, err := json.Marshal(key)
	if err != nil {
		return nil
	}
	return []byte(`{"prompt_cache_key":` + string(encoded) + `}`)
}

func existingSessionHeader(headers http.Header, name string) string {
	if headers == nil {
		return ""
	}
	for key, values := range headers {
		if strings.EqualFold(key, name) && len(values) > 0 {
			return values[0]
		}
	}
	return ""
}
