package repository

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/stretchr/testify/require"
)

// GO 调度投影经过缓存序列化后仍保留查询身份和 Zen/GO 协议差异，不能误用旧窗口。
func TestSchedulerMetadataOpenCodePreservesUsageIdentity(t *testing.T) {
	proxyID := int64(9)
	account := service.Account{
		ID: 60, Platform: service.PlatformOpenCodeGo, Type: service.AccountTypeAPIKey, Concurrency: 3,
		ProxyID: &proxyID, Proxy: &service.Proxy{ID: proxyID, Protocol: "http", Host: "relay.example", Port: 8080, Username: "proxy-user", Password: "proxy-secret"},
		Credentials: map[string]any{"api_key": "test-key", "account_mode": "zen", "api_protocol": "adaptive", "base_url": "https://opencode.ai/zen/v1", "account_scheduling_threshold": 80},
		Extra: map[string]any{
			"upstream_usage_query": map[string]any{"enabled": true}, "enable_tls_fingerprint": true,
			"tls_fingerprint_profile_id": 2, "tls_fingerprint_router_id": 5,
			"cn_usage_monitor_snapshot": map[string]any{"identity_hash": "verified-identity", "provider": "opencode_go"},
			"unrelated_secret":          "not-in-metadata",
		},
	}
	payload, err := json.Marshal(buildSchedulerMetadataAccount(account))
	require.NoError(t, err)
	var decoded service.Account
	require.NoError(t, json.Unmarshal(payload, &decoded))
	require.Equal(t, service.AccountModeZen, decoded.GetOpenCodeAccountMode())
	require.Equal(t, service.APIProtocolAnthropic, decoded.ResolveOpenCodeGoUpstreamProtocol("claude-sonnet-4-5"))
	require.Equal(t, account.Proxy, decoded.Proxy)
	require.Equal(t, account.ProxyID, decoded.ProxyID)
	for key, value := range account.Credentials {
		expected, _ := json.Marshal(value)
		actual, _ := json.Marshal(decoded.Credentials[key])
		require.JSONEq(t, string(expected), string(actual), key)
	}
	for _, key := range []string{"upstream_usage_query", "enable_tls_fingerprint", "tls_fingerprint_profile_id", "tls_fingerprint_router_id", "cn_usage_monitor_snapshot"} {
		expected, _ := json.Marshal(account.Extra[key])
		actual, _ := json.Marshal(decoded.Extra[key])
		require.JSONEq(t, string(expected), string(actual), key)
	}
	require.NotContains(t, decoded.Extra, "unrelated_secret")
}

// 缓存序列化后仍执行与完整账号相同的阈值，不携带 OAuth 凭据。
func TestSchedulerMetadataAccountPreservesAnthropicThreshold(t *testing.T) {
	now := time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)
	account := service.Account{
		ID: 25, Platform: service.PlatformAnthropic, Type: service.AccountTypeOAuth,
		Credentials: map[string]any{"account_scheduling_threshold": 75, "access_token": "secret", "refresh_token": "secret-refresh"},
		Extra: map[string]any{
			"session_window_utilization":      0.1,
			"passive_usage_7d_utilization":    0.8,
			"passive_usage_7d_reset":          now.Add(48 * time.Hour).Unix(),
			"passive_usage_7d_oi_utilization": 0.85,
			"passive_usage_7d_oi_reset":       now.Add(72 * time.Hour).Unix(),
		},
	}
	_, payload, err := marshalSchedulerCacheAccount(account)
	require.NoError(t, err)
	metadata, err := decodeCachedAccount(payload)
	require.NoError(t, err)
	thresholds := map[string]int{service.PlatformAnthropic: 95}
	want := service.EvaluateAccountSchedulingThreshold(&account, thresholds, now)
	require.True(t, want.ShouldPause)
	require.Equal(t, want, service.EvaluateAccountSchedulingThreshold(metadata, thresholds, now))
	require.Equal(t, float64(0.85), metadata.Extra["passive_usage_7d_oi_utilization"])
	require.Equal(t, float64(now.Add(72*time.Hour).Unix()), metadata.Extra["passive_usage_7d_oi_reset"])
	require.Empty(t, metadata.GetCredential("access_token"))
	require.Empty(t, metadata.GetCredential("refresh_token"))
}

func TestFilterSchedulerCredentialsKeepsSubscriptionPlanType(t *testing.T) {
	filtered := filterSchedulerCredentials(map[string]any{
		"plan_type":     "plus",
		"access_token":  "secret-access-token",
		"refresh_token": "secret-refresh-token",
	})

	require.Equal(t, "plus", filtered["plan_type"])
	require.NotContains(t, filtered, "access_token")
	require.NotContains(t, filtered, "refresh_token")
}

func TestFilterSchedulerCredentialsKeepsGeminiExplicitCacheKeys(t *testing.T) {
	filtered := filterSchedulerCredentials(map[string]any{
		"api_key":              "k",
		"base_url":             "https://gw.example.com",
		"auth_mode":            "apikey",
		"service_account_json": "secret",
		service.GeminiExplicitCacheUpstreamCredentialKey:       true,
		service.GeminiExplicitCacheUpstreamMaxTTLCredentialKey: 3600,
	})

	require.Equal(t, "https://gw.example.com", filtered["base_url"])
	require.Equal(t, "apikey", filtered["auth_mode"])
	require.Equal(t, true, filtered[service.GeminiExplicitCacheUpstreamCredentialKey])
	require.Equal(t, 3600, filtered[service.GeminiExplicitCacheUpstreamMaxTTLCredentialKey])
	require.NotContains(t, filtered, "service_account_json")
}

func TestSchedulerMetadataAccountKeepsOpenAISubscriptionIdentity(t *testing.T) {
	account := service.Account{
		ID:       24,
		Platform: service.PlatformOpenAI,
		Type:     service.AccountTypeOAuth,
		Credentials: map[string]any{
			"plan_type":    "plus",
			"access_token": "secret-access-token",
		},
	}

	metadata := buildSchedulerMetadataAccount(account)

	require.True(t, metadata.IsOpenAIChatGPTSubscription())
	require.Empty(t, metadata.GetCredential("access_token"))
}

// 调度投影与完整账号使用相同的 Codex 基础指令版本。
func TestCodexLatestInstructionsSchedulerProjection(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		extra := map[string]any{"codex_latest_instructions_enabled": enabled}
		metadata := buildSchedulerMetadataAccount(service.Account{
			Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Extra: extra,
		})
		require.Equal(t, enabled, metadata.IsCodexLatestInstructionsEnabled())
		require.True(t, shouldEnqueueSchedulerOutboxForExtraUpdates(extra))
	}
}

// 精简投影需要保留端点资格所依赖的地址，且不能把未开通视频的旧账号自动升级。
func TestSchedulerMetadataPreservesSeedanceEligibility(t *testing.T) {
	for _, tc := range []struct {
		name     string
		platform string
		kind     string
		baseURL  string
		declared bool
		want     bool
	}{
		{"explicit_ark", service.PlatformOpenAI, service.AccountTypeAPIKey, "https://ark.example/api/v3", true, true},
		{"old_text_account", service.PlatformOpenAI, service.AccountTypeAPIKey, "https://relay.example/v1", false, false},
		{"missing_base_url", service.PlatformOpenAI, service.AccountTypeAPIKey, "", true, false},
		{"blank_base_url", service.PlatformOpenAI, service.AccountTypeAPIKey, "  ", true, false},
		{"oauth_cannot_opt_in", service.PlatformOpenAI, service.AccountTypeOAuth, "https://ark.example/api/v3", true, false},
		{"other_platform", service.PlatformGemini, service.AccountTypeAPIKey, "https://ark.example/api/v3", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := service.Account{Platform: tc.platform, Type: tc.kind, Credentials: map[string]any{
				"base_url": tc.baseURL, "access_token": "not-in-projection", "refresh_token": "not-in-projection",
			}}
			if tc.declared {
				account.Credentials["openai_workload_capabilities"] = []string{"seedance"}
			}
			_, payload, err := marshalSchedulerCacheAccount(account)
			require.NoError(t, err)
			got, err := decodeCachedAccount(payload)
			require.NoError(t, err)
			require.Equal(t, tc.want, got.SupportsOpenAIEndpointCapability(service.OpenAIEndpointCapabilitySeedance))
			require.Equal(t, account.SupportsOpenAIEndpointCapability(service.OpenAIEndpointCapabilityTextGeneration), got.SupportsOpenAIEndpointCapability(service.OpenAIEndpointCapabilityTextGeneration))
			require.Empty(t, got.GetCredential("access_token"))
			require.Empty(t, got.GetCredential("refresh_token"))
		})
	}
}

// Pro 套餐 Argon 独立冷却依赖 plan_type 进入调度元数据，同时不能泄露令牌。
func TestSchedulerMetadataAccountKeepsProArgonQuotaIsolation(t *testing.T) {
	account := service.Account{
		ID: 25, Platform: service.PlatformAntigravity, Type: service.AccountTypeOAuth,
		Status: service.StatusActive, Schedulable: true,
		Credentials: map[string]any{
			"plan_type": "Pro", "access_token": "secret-access-token", "refresh_token": "secret-refresh-token",
		},
		Extra: map[string]any{
			"model_rate_limits": map[string]any{
				"antigravity:gemini:argon": map[string]any{
					"rate_limit_reset_at": time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			},
		},
	}
	_, payload, err := marshalSchedulerCacheAccount(account)
	require.NoError(t, err)
	var metadata service.Account
	require.NoError(t, json.Unmarshal([]byte(payload), &metadata))
	require.Equal(t, "Pro", metadata.GetCredential("plan_type"))
	require.Empty(t, metadata.GetCredential("access_token"))
	require.Empty(t, metadata.GetCredential("refresh_token"))
	require.False(t, metadata.IsSchedulableForModel("gemini-4-argon-low"))
	require.Positive(t, metadata.GetRateLimitRemainingTime("gemini-4-argon-low"))
	require.True(t, metadata.IsSchedulableForModel("gemini-3.8-flash"))
	require.Zero(t, metadata.GetRateLimitRemainingTime("gemini-3.8-flash"))
}
