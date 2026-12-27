package service

import (
	"github.com/TokenFlux/TokenRouter/internal/pkg/antigravity"
	"testing"

	"github.com/stretchr/testify/require"
)

func newAntigravityAccountWithMapping(mapping map[string]string) *Account {
	mappingAny := make(map[string]any, len(mapping))
	for k, v := range mapping {
		mappingAny[k] = v
	}
	return &Account{
		ID:       1,
		Name:     "ag",
		Platform: PlatformAntigravity,
		Credentials: map[string]any{
			"model_mapping": mappingAny,
		},
	}
}

func TestGeminiThinkingLevelFromBody(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{"empty body", ``, "high"},
		{"no thinkingConfig", `{"contents":[]}`, "high"},
		{"budget -1 dynamic", `{"generationConfig":{"thinkingConfig":{"thinkingBudget":-1}}}`, "high"},
		{"budget 0 off", `{"generationConfig":{"thinkingConfig":{"thinkingBudget":0}}}`, "low"},
		{"budget 1000 (agy low)", `{"generationConfig":{"thinkingConfig":{"thinkingBudget":1000}}}`, "low"},
		{"budget 4000 (agy medium)", `{"generationConfig":{"thinkingConfig":{"thinkingBudget":4000}}}`, "medium"},
		{"budget 24576", `{"generationConfig":{"thinkingConfig":{"thinkingBudget":24576}}}`, "high"},
		{"thinkingLevel wins over budget", `{"generationConfig":{"thinkingConfig":{"thinkingBudget":24576,"thinkingLevel":"low"}}}`, "low"},
		{"thinkingLevel minimal", `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"MINIMAL"}}}`, "low"},
		{"thinkingLevel medium", `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"MEDIUM"}}}`, "medium"},
		{"thinkingLevel xhigh", `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"XHIGH"}}}`, "xhigh"},
		{"thinkingLevel max", `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"MAX"}}}`, "xhigh"},
		{"invalid json", `{"generationConfig":`, "high"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, geminiThinkingLevelFromBody([]byte(tt.body)))
		})
	}
}

func TestResolveGeminiThinkingVariant(t *testing.T) {
	// 与生产 Antigravity 账号从上游同步来的目录一致：只有带后缀的变体，没有裸名。
	catalog := map[string]string{
		"gemini-3.8-flash-low":    "gemini-3.8-flash-low",
		"gemini-3.8-flash-medium": "gemini-3.8-flash-medium",
		"gemini-3.8-flash-high":   "gemini-3.8-flash-high",
		"gemini-3.8-flash-tiered": "gemini-3.8-flash-tiered",
		"gemini-3.6-flash-high":   "gemini-3.6-flash-high",
		"gemini-3.1-pro-high":     "gemini-3.1-pro-high",
		"gemini-2.5-flash":        "gemini-2.5-flash",
	}
	budget := func(v string) []byte {
		return []byte(`{"contents":[],"generationConfig":{"thinkingConfig":{"thinkingBudget":` + v + `}}}`)
	}

	tests := []struct {
		name      string
		mapping   map[string]string
		model     string
		body      []byte
		want      string
		wantMatch bool
	}{
		{"agy high (-1) -> -high", catalog, "gemini-3.8-flash", budget("-1"), "gemini-3.8-flash-high", true},
		{"agy medium (4000) -> -medium", catalog, "gemini-3.8-flash", budget("4000"), "gemini-3.8-flash-medium", true},
		{"agy low (1000) -> -low", catalog, "gemini-3.8-flash", budget("1000"), "gemini-3.8-flash-low", true},
		{"models/ prefix stripped", catalog, "models/gemini-3.8-flash", budget("1000"), "gemini-3.8-flash-low", true},
		{"no thinkingConfig -> -high", catalog, "gemini-3.8-flash", []byte(`{"contents":[]}`), "gemini-3.8-flash-high", true},
		// gemini-3.6/3.7/3.8-flash 的四个变体会被 resolveModelMapping 自动补齐，所以降级用一个不在默认表里的型号
		{"only -high exists: low request degrades to high", map[string]string{
			"gemini-3.5-flash-high": "gemini-3.5-flash-high",
		}, "gemini-3.5-flash", budget("1000"), "gemini-3.5-flash-high", true},
		{"injected default variants are usable", catalog, "gemini-3.6-flash", budget("1000"), "gemini-3.6-flash-low", true},
		{"already suffixed: untouched", catalog, "gemini-3.8-flash-low", budget("-1"), "", false},
		{"bare name explicitly mapped: untouched", catalog, "gemini-2.5-flash", budget("-1"), "", false},
		{"no variants in mapping: untouched", catalog, "gemini-9.9-flash", budget("-1"), "", false},
		{"non-gemini model: untouched", catalog, "claude-sonnet-4-6", budget("-1"), "", false},
		{"explicit bare alias wins over variants", map[string]string{
			"gemini-3.8-flash":      "gemini-3.8-flash-tiered",
			"gemini-3.8-flash-high": "gemini-3.8-flash-high",
		}, "gemini-3.8-flash", budget("-1"), "", false},
		{"variant value is itself a mapping target", map[string]string{
			"gemini-3.8-flash-high": "gemini-3.8-flash-tiered",
		}, "gemini-3.8-flash", budget("-1"), "gemini-3.8-flash-tiered", true},
		{"user-written bare identity passthrough: respected", map[string]string{
			"gemini-3.8-flash":      "gemini-3.8-flash",
			"gemini-3.8-flash-high": "gemini-3.8-flash-high",
		}, "gemini-3.8-flash", budget("1000"), "", false},
		// 通配符的目标恰好等于裸名时，不能把它误当成自动补齐的自映射，
		// 否则候选变体的精确映射会覆盖管理员原本选择的上游模型。
		{"wildcard identity target wins over exact variant", map[string]string{
			"gemini-*":              "gemini-3.8-flash",
			"gemini-3.8-flash-high": "gemini-3.8-flash-tiered",
		}, "gemini-3.8-flash", budget("-1"), "", false},
		{"more specific wildcard identity target wins over variant", map[string]string{
			"gemini-*":             "gemini-3.8-flash-tiered",
			"gemini-3.8-*":         "gemini-3.8-flash",
			"gemini-3.8-flash-low": "gemini-3.8-flash-low",
		}, "gemini-3.8-flash", budget("1000"), "", false},
		{"runtime-injected bare passthrough (not in credentials): still resolved", map[string]string{
			// resolveModelMapping 会补 gemini-3.7-flash → gemini-3.7-flash 的默认透传，
			// 但 credentials 里没有这条，应当继续推导变体。
			"gemini-3.7-flash-medium": "gemini-3.7-flash-medium",
		}, "gemini-3.7-flash", budget("4000"), "gemini-3.7-flash-medium", true},
		// 空 credentials 映射 → 走 DefaultAntigravityModelMapping，其中同样只有带后缀的 3.8 flash
		{"empty mapping falls back to default catalog", map[string]string{}, "gemini-3.8-flash", budget("-1"), "gemini-3.8-flash-high", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			account := newAntigravityAccountWithMapping(tt.mapping)
			got, matched := resolveGeminiThinkingVariant(account, tt.model, tt.body)
			require.Equal(t, tt.wantMatch, matched)
			require.Equal(t, tt.want, got)
		})
	}

	t.Run("nil account", func(t *testing.T) {
		got, matched := resolveGeminiThinkingVariant(nil, "gemini-3.8-flash", budget("-1"))
		require.False(t, matched)
		require.Empty(t, got)
	})
}

// AGY Desktop / CC Switch 按教程把档位写进模型 ID（gemini-4-neon-medium、gemini-4-neon-xhigh …），
// 并在 generationConfig.thinkingConfig 里带上同档位。已带档位后缀的 ID（含 -xhigh）必须原样转发，
// 不能被当作裸名再次解析或被 body 里的 thinkingConfig 改写到其他档位。
func TestGetMappedModelKeepsSuffixedGemini4TierIDs(t *testing.T) {
	mapped := func(account *Account, model, level string) string {
		if variant, ok := resolveGeminiThinkingVariantForLevel(account, model, level); ok {
			return variant
		}
		return mapAntigravityModel(account, model)
	}
	account := newAntigravityAccountWithMapping(map[string]string{
		"gemini-4-neon-low":       "gemini-4-neon-low",
		"gemini-4-neon-medium":    "gemini-4-neon-medium",
		"gemini-4-neon-high":      "gemini-4-neon-high",
		"gemini-4-neon-xhigh":     "gemini-4-neon-xhigh",
		"gemini-4-carbon-low":     "gemini-4-carbon-low",
		"gemini-4-carbon-medium":  "gemini-4-carbon-medium",
		"gemini-4-carbon-high":    "gemini-4-carbon-high",
		"gemini-4-hydrogen-xhigh": "gemini-4-hydrogen-xhigh",
	})

	for _, model := range []string{
		"gemini-4-neon-low", "gemini-4-neon-medium", "gemini-4-neon-high", "gemini-4-neon-xhigh",
		"gemini-4-carbon-low", "gemini-4-carbon-medium", "gemini-4-carbon-high", "gemini-4-hydrogen-xhigh",
	} {
		t.Run(model, func(t *testing.T) {
			require.True(t, hasGeminiThinkingVariantSuffix(model))
			for _, body := range []string{
				``,
				`{"generationConfig":{"thinkingConfig":{"thinkingLevel":"low"}}}`,
				`{"generationConfig":{"thinkingConfig":{"thinkingLevel":"high"}}}`,
				`{"generationConfig":{"thinkingConfig":{"thinkingBudget":-1}}}`,
			} {
				require.Equal(t, model,
					mapped(account, model, geminiThinkingLevelFromBody([]byte(body))))
			}
		})
	}

	t.Run("bare neon still resolves through the tier catalog", func(t *testing.T) {
		require.Equal(t, "gemini-4-neon-medium", mapped(account, "gemini-4-neon", "medium"))
		// 裸名解析不会因为目录里有 -xhigh 而主动升档。
		require.Equal(t, "gemini-4-neon-high", mapped(account, "gemini-4-neon", "high"))
		// 显式请求 thinkingLevel=XHIGH 或 compat output_config.effort=xhigh/max 时命中 -xhigh；
		// 目标模型无 -xhigh 变体时自动降级到 -high。
		require.Equal(t, "gemini-4-neon-xhigh",
			mapped(account, "gemini-4-neon",
				geminiThinkingLevelFromBody([]byte(`{"generationConfig":{"thinkingConfig":{"thinkingLevel":"XHIGH"}}}`))))
		require.Equal(t, "gemini-4-neon-xhigh",
			mapped(account, "gemini-4-neon",
				geminiThinkingLevelFromClaudeBody([]byte(`{"output_config":{"effort":"xhigh"}}`), nil)))
		require.Equal(t, "gemini-4-neon-low",
			mapped(account, "gemini-4-neon",
				geminiThinkingLevelFromClaudeBody([]byte(`{"thinking":{"type":"disabled"},"output_config":{"effort":"xhigh"}}`), &antigravity.ThinkingConfig{Type: "disabled"})))
		require.Equal(t, "gemini-4-carbon-high",
			mapped(account, "gemini-4-carbon",
				geminiThinkingLevelFromBody([]byte(`{"generationConfig":{"thinkingConfig":{"thinkingLevel":"XHIGH"}}}`))))

	})
}

func TestTrimGeminiThinkingTierSuffix(t *testing.T) {
	tests := []struct {
		model    string
		wantBase string
		wantOK   bool
	}{
		{"gemini-4-neon-xhigh", "gemini-4-neon", true},
		{"gemini-4-neon-high", "gemini-4-neon", true},
		{"gemini-4-carbon-medium", "gemini-4-carbon", true},
		{"gemini-3.8-flash-tiered", "gemini-3.8-flash", true},
		{"Gemini-4-Neon-HIGH", "Gemini-4-Neon", true},
		{"gemini-4-neon", "gemini-4-neon", false},
		{"gemini-2.5-flash-lite", "gemini-2.5-flash-lite", false},
		{"-high", "-high", false},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			base, ok := trimGeminiThinkingTierSuffix(tt.model)
			require.Equal(t, tt.wantOK, ok)
			require.Equal(t, tt.wantBase, base)
		})
	}
	require.True(t, geminiModelNameCarriesThinkingTier(" gemini-4-neon-xhigh "))
	require.False(t, geminiModelNameCarriesThinkingTier("gemini-4-carbon"))
}
