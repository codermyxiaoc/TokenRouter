package service

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/TokenFlux/TokenRouter/internal/pkg/jsonutil"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 请求视图应同时保留字段是否出现、原始数值和已经去除两端空白的标量。
func TestOpenAIRequestViewExpandedFields(t *testing.T) {
	body := []byte(`{
		"input":[{"type":"message","content":"` + strings.Repeat("x", 64<<10) + `"}],
		"\u006dodel":" gpt-5 ","stream":true,"prompt_cache_key":" key ",
		"previous_response_id":null,"service_tier":" priority ",
		"reasoning":{"effort":" medium "},"reasoning_effort":" low ",
		"metadata":{"user_id":" user-1 "},"instructions":" hello ",
		"text":{"verbosity":"low","format":{"type":" json_schema "}},
		"response_format":{"type":"json_object"},
		"max_output_tokens":4096,"max_tokens":9007199254740993,"max_completion_tokens":null,
		"prompt_cache_retention":"24h","safety_identifier":"safe","prompt_cache_options":{}
	}`)
	view := newOpenAIRequestView(body)
	require.Equal(t, "gpt-5", view.Model)
	require.True(t, view.Stream)
	require.Equal(t, "key", view.PromptCacheKey)
	require.True(t, view.HasPreviousResponseID)
	require.Empty(t, view.PreviousResponseID)
	require.True(t, view.HasServiceTier)
	require.Equal(t, "priority", view.ServiceTier)
	require.Equal(t, "medium", view.ReasoningEffort)
	require.Equal(t, "low", view.ReasoningEffortTop)
	require.Equal(t, "user-1", view.MetadataUserID)
	require.False(t, view.InstructionsEmpty)
	require.True(t, view.HasTextVerbosity)
	require.Equal(t, "json_schema", view.TextFormatType)
	require.Equal(t, "json_object", view.ResponseFormatType)
	require.Equal(t, "4096", view.MaxOutputTokens.Raw)
	require.Equal(t, "9007199254740993", view.MaxTokens.Raw)
	require.True(t, view.HasMaxCompletionTokens)
	require.True(t, view.HasPromptCacheRetention)
	require.True(t, view.HasSafetyIdentifier)
	require.True(t, view.HasPromptCacheOptions)
	require.Len(t, view.Input.Get("0.content").Str, 64<<10)

	// 非路由字段的嵌套查询沿用各自路径上的第一个匹配项。
	dup := newOpenAIRequestView([]byte(`{
		"reasoning":{},"reasoning":{"effort":"high"},"reasoning":{"effort":"low"},
		"metadata":null,"metadata":{"user_id":"session"},
		"text":{},"text":{"verbosity":"low"},"text":{"format":{"type":"json_schema"}},
		"response_format":{},"response_format":{"type":"json_object"},"instructions":"   "
	}`))
	require.Equal(t, "high", dup.ReasoningEffort)
	require.Equal(t, "session", dup.MetadataUserID)
	require.True(t, dup.HasTextVerbosity)
	require.Equal(t, "json_schema", dup.TextFormatType)
	require.Equal(t, "json_object", dup.ResponseFormatType)
	require.True(t, dup.InstructionsEmpty)
	for _, raw := range []string{"", `[{"model":"nested"}]`, `{"instructions":null}`} {
		empty := newOpenAIRequestView([]byte(raw))
		require.Empty(t, empty.Model)
		require.True(t, empty.InstructionsEmpty)
		require.False(t, empty.HasPreviousResponseID)
	}
}

// 改写推理回放后必须使用新正文中的输入位置，不能把旧视图的偏移量带入二次清理。
func TestOpenAIRequestViewRebuiltAfterReplay(t *testing.T) {
	const raw = `{"model":"gpt-5","input":[{"type":"reas\u006fning","content":[{"text":"old"}],"id":"rs_valid"},{"type":"message","id":"invalid","sequence":9007199254740993}]}`
	body := []byte(raw)
	view := newOpenAIRequestView(body)
	replay, changed, err := normalizeOpenAIResponsesReasoningContentReplayWithInput(body, view.Input)
	require.NoError(t, err)
	require.True(t, changed)
	view = newOpenAIRequestView(replay)
	clean, changed, err := sanitizeOpenAIResponsesInputItemIDsWithInput(replay, view.Input)
	require.NoError(t, err)
	require.True(t, changed)
	require.False(t, gjson.GetBytes(clean, "input.0.content").Exists())
	require.Equal(t, "rs_valid", gjson.GetBytes(clean, "input.0.id").Str)
	require.False(t, gjson.GetBytes(clean, "input.1.id").Exists())
	require.Equal(t, "9007199254740993", gjson.GetBytes(clean, "input.1.sequence").Raw)
	require.Equal(t, raw, string(body))
}

// 入口记录的请求档位和转发使用的实际档位分别对照原有逐字段读取逻辑。
func TestCanonicalRequestedReasoningEffortWithFields(t *testing.T) {
	for _, raw := range []string{
		`{"model":"gpt-5-high","reasoning":{"effort":"medium"},"reasoning_effort":"low"}`,
		`{"reasoning_effort":"low","output_config":{"effort":"high"}}`,
		`{"output_config":{"effort":"xhigh"}}`,
		`{"model":"gpt-5-high"}`,
		`{"reasoning":{"effort":"low"},"input":[{"type":"configuration\u005fupdate","reasoning":{"effort":"high"}},{"type":"configuration_update","reasoning":{"effort":"unknown"}}]}`,
	} {
		body := []byte(raw)
		view := newOpenAIRequestView(body)
		outputEffort := gjson.GetBytes(body, "output_config.effort").Str
		got := CanonicalRequestedReasoningEffortWithFields(body, view.ReasoningEffort, view.ReasoningEffortTop, outputEffort, view.Model)
		require.Equal(t, CanonicalRequestedReasoningEffort(body, view.Model), got, raw)
		require.Equal(t, extractOpenAIReasoningEffortFromBody(body, view.Model), extractOpenAIReasoningEffortFromView(&view, view.Model), raw)
	}
}

// 兼容端点可移除占位档位，但必须保留新模型需要明确校验的 none。
func TestFilterOpenAIResponsesNoneReasoningEffortForAccountFastPath(t *testing.T) {
	account := &Account{
		Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"base_url": "https://compat.example/v1"},
	}
	for _, raw := range []string{
		`{"model":"gpt-5","input":"hello"}`,
		`{"model":"gpt-5","reasoning":{"effort":"medium"}}`,
		`{"model":"gpt-6.2-astra","reasoning":{"effort":"none"}}`,
	} {
		body := []byte(raw)
		got, err := filterOpenAIResponsesNoneReasoningEffortForAccount(account, body)
		require.NoError(t, err)
		require.Same(t, &body[0], &got[0])
		require.Equal(t, raw, string(got))
	}
	body := []byte(`{"model":"gpt-5","\u0072easoning":{"effort":"none","summary":"auto"},"reasoning_effort":"NONE"}`)
	got, err := filterOpenAIResponsesNoneReasoningEffortForAccount(account, body)
	require.NoError(t, err)
	require.JSONEq(t, `{"model":"gpt-5","reasoning":{"summary":"auto"}}`, string(got))
}

// HTTP 优先使用顶层缓存键，WS 封装按原逻辑解包。换号时不能替换首次入站标识。
func TestRememberOpenCodeInboundSessionFromView(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{`{"prompt_cache_key":"first","metadata":{"user_id":"second"}}`, "first"},
		{`{"metadata":{"user_id":"plain"}}`, "plain"},
		{`{"metadata":{"user_id":"{\"session_id\":\"from-json\"}"}}`, "from-json"},
		{`{"type":"response.create","prompt_cache_key":"outer","response":{"prompt_cache_key":"inner"}}`, "inner"},
		{`{"response":{"prompt_cache_key":"nested"}}`, ""},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		view := newOpenAIRequestView([]byte(tc.raw))
		rememberOpenCodeInboundSessionFromView(c, &view)
		next := newOpenAIRequestView([]byte(`{"prompt_cache_key":"new"}`))
		rememberOpenCodeInboundSessionFromView(c, &next)
		got := openCodeInboundBodies(c)
		if tc.want == "" {
			require.Empty(t, got)
			continue
		}
		require.Len(t, got, 1)
		require.Equal(t, openCodeSessionHintBody(tc.want), got[0])
	}
}

// 转发层只能对通过路由判重的原始对象跳过重复校验。触发项仍须移动到历史末尾。
func TestNormalizeCompactionTriggerInputOrderValidated(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		changed   bool
	}{
		{"plain", " \n" + `{"input":[{"type":"message","content":"hello"}]}`, false},
		{"already_last", `{"input":[{"type":"message"},{"type":"compaction_trigger"}]}`, false},
		{"text_only", `{"input":[{"type":"message","content":"compaction_trigger"}]}`, false},
		{"escaped", `{"input":[{"type":"compaction\u005ftrigger"},{"type":"message","sequence":9007199254740993}]}`, true},
		{"multiple", `{"input":[{"type":"compaction_trigger"},{"type":"message","sequence":9007199254740993},{"type":"compaction_trigger"}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.raw)
			validated, err := jsonutil.ValidateRoutingModelAndCheckJSON(body)
			require.NoError(t, err)
			require.True(t, validated)
			got, changed, err := normalizeCompactionTriggerInputOrderValidated(body, validated)
			require.NoError(t, err)
			require.Equal(t, tc.changed, changed)
			require.Equal(t, tc.raw, string(body))
			if !changed {
				require.Same(t, &body[0], &got[0])
				return
			}
			require.Equal(t, int64(2), gjson.GetBytes(got, "input.#").Int())
			require.Equal(t, "9007199254740993", gjson.GetBytes(got, "input.0.sequence").Raw)
			require.Equal(t, "compaction_trigger", gjson.GetBytes(got, "input.1.type").Str)
		})
	}
	for _, raw := range []string{`{"input":[`, `{"input":[]} {}`, `[{"model":"x"}]`} {
		body := []byte(raw)
		validated, err := jsonutil.ValidateRoutingModelAndCheckJSON(body)
		require.NoError(t, err)
		require.False(t, validated)
		_, _, err = normalizeCompactionTriggerInputOrderValidated(body, validated)
		require.Error(t, err, raw)
	}
}

// 大图可在前缀后立即跳过，空白和转义前缀必须交给结构化检查，不能漏掉后面的空图。
func TestOpenAIRequestBodyMayContainEmptyBase64DataURI(t *testing.T) {
	for _, tc := range []struct {
		url  string
		want bool
	}{
		{`data:image/png;base64,` + strings.Repeat("A", 64<<10), false},
		{`data:image/png;base64,\/w==`, false},
		{`data:image/png;base64,`, true},
		{`data:image/png;base64, \t\n\f`, true},
		{`data:image/png;base64,\u3000`, true},
		{`data:image/png;b\u0061se64,`, true},
	} {
		body := []byte(`{"input":[{"type":"input_image","image_url":"data:image/png;base64,AAAA"},{"content":[{"type":"input_image","image_url":"` + tc.url + `"}]}]}`)
		require.Equal(t, tc.want, openAIRequestBodyMayContainEmptyBase64DataURI(body))
		require.Equal(t, tc.want, openAIRequestBodyMayContainEmptyBase64InputImage(body))
	}
}

// 非 OAuth 不解析请求生成路由提示，也必须删除所有大小写变体。
func TestSetOpenAICodexRoutingHintFromBodyNonOAuthStripsHeader(t *testing.T) {
	headers := http.Header{"X-Codex-Routing-Hint": {"stale"}, "x-codex-routing-hint": {"override"}}
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	setOpenAICodexRoutingHintFromBody(headers, account, []byte(`{"model":"gpt-5","service_tier":"priority"}`))
	require.Empty(t, headers)
}

// 首次重试或登记兼容请求时才计算原始摘要，并释放对原始正文的引用。
func TestOpenAIResponsesRejectedFieldRetryStateLazyHash(t *testing.T) {
	initial := []byte(`{"model":"gpt-5","truncation":"auto"}`)
	retry := []byte(`{"model":"gpt-5"}`)
	state := newOpenAIResponsesRejectedFieldRetryState(initial)
	require.Nil(t, state.seenBodyHashes)
	require.NotNil(t, state.initialBody)
	require.False(t, state.Allow(initial))
	require.Nil(t, state.initialBody)
	require.Len(t, state.seenBodyHashes, 1)
	require.True(t, state.Allow(retry))
	require.False(t, state.Allow(retry))

	state = newOpenAIResponsesRejectedFieldRetryState(initial)
	state.remember(retry)
	require.Nil(t, state.initialBody)
	require.False(t, state.Allow(initial))
	require.False(t, state.Allow(retry))
}
