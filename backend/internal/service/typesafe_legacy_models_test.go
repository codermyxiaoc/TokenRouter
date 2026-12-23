package service

import (
	"github.com/stretchr/testify/require"
	"testing"
)

// 旧账号只能访问自己逐名声明的部署，编辑后的映射或独立白名单始终优先。
func TestTypeSafeLegacyAllowedModels(t *testing.T) {
	a := Account{Platform: PlatformTypeSafe, Type: AccountTypeAPIKey, Credentials: map[string]any{}, Extra: map[string]any{"allowed_models": []any{"jev-1.14", "jev-1.13", "*"}}}
	require.ElementsMatch(t, []string{"jev-1.14", "jev-1.13"}, a.GetConfiguredRequestModels())
	require.Contains(t, typeSafePublicModelCandidates([]Account{a}, nil), "jev-1.14")
	target, ok := a.typeSafeSystemOneTarget("jev-1.14")
	require.True(t, ok)
	require.Equal(t, "jev-1.14", target)
	_, ok = a.typeSafeSystemOneTarget("jev-1.16.0")
	require.False(t, ok)
	b := a
	b.Credentials = map[string]any{"model_whitelist": []string{}}
	_, ok = b.typeSafeSystemOneTarget("jev-1.14")
	require.False(t, ok)
	_, ok = b.typeSafeSystemOneTarget(DefaultTypeSafeModel)
	require.True(t, ok)
	c := a
	c.Credentials = map[string]any{"model_mapping": map[string]any{"public": "private"}}
	require.NotContains(t, typeSafePublicModelCandidates([]Account{c}, nil), "jev-1.14")
	require.NotContains(t, typeSafePublicModelCandidates([]Account{c}, nil), "private")
}
