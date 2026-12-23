package claude

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// 型号识别不扩大到相邻版本。
func TestClaude56ModelID(t *testing.T) {
	t.Parallel()
	for model, id := range map[string]string{
		"claude-opus-5-6":                    "claude-opus-5-6",
		"anthropic/claude-sonnet-5.6":        "claude-sonnet-5-6",
		"models/claude-opus-5-6-thinking":    "claude-opus-5-6",
		"claude-sonnet-5-6-20261221":         "claude-sonnet-5-6",
		"claude-opus-5-6@20261221":           "claude-opus-5-6",
		"global.anthropic.claude-opus-5-6":   "claude-opus-5-6",
		"global.anthropic.claude-sonnet-5-6": "claude-sonnet-5-6",
		"us.anthropic.claude-opus-5-6":       "claude-opus-5-6",
		"in.anthropic.claude-sonnet-5-6":     "claude-sonnet-5-6",
		"in.anthropic.claude-opus-5-6":       "",
		"us-gov.anthropic.claude-sonnet-5-6": "claude-sonnet-5-6",
		"claude-opus-5-5":                    "",
		"claude-sonnet-5-6-preview":          "",
		"claude-opus-5-6@latest":             "",
		"claude-opus-5-60":                   "",
	} {
		require.Equal(t, id, Claude56ModelID(model), model)
	}
}

// 原生模型列表与快捷配置使用一致的模型名。

func TestDefaultModelsContainsClaude56(t *testing.T) {
	t.Parallel()

	want := map[string]string{
		"claude-opus-5-6":   "Claude Opus 5.6",
		"claude-sonnet-5-6": "Claude Sonnet 5.6",
	}
	found := make(map[string]string, len(want))
	for _, model := range DefaultModels {
		if _, ok := want[model.ID]; ok {
			found[model.ID] = model.DisplayName
			require.Equal(t, "2026-12-21T00:00:00Z", model.CreatedAt, model.ID)
		}
	}
	require.Equal(t, want, found)
}
