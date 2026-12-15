package openai

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// CodexBaseInstructionsForModel 应按模型返回对应的真实 Codex base prompt。
func TestCodexBaseInstructionsForModel(t *testing.T) {
	cases := []struct {
		model    string
		wantHead string
	}{
		{"gpt-5-codex", "You are Codex, based on GPT-5"},
		{"gpt-5.3-codex", "You are Codex, based on GPT-5"},
		{"gpt-5.3-codex-spark", "You are Codex, based on GPT-5"},
		{"gpt-5.1-codex-max", "You are Codex, based on GPT-5"},
		{"gpt-5.2-codex", "You are Codex, based on GPT-5"},
		{"gpt-5.5", "You are Codex, a coding agent based on GPT-5"},
		{" GPT-5.5 ", "You are Codex, a coding agent based on GPT-5"},
		{"gpt-5.2", "You are GPT-5.2 running in the Codex CLI"},
		{"gpt-5.1", "You are GPT-5.1 running in the Codex CLI"},
		{"gpt-5", "You are Codex, a coding agent based on GPT-5"},   // 回退到最新（GPT-5.5）
		{"gpt-5.4", "You are Codex, a coding agent based on GPT-5"}, // 未单独维护 → 最新
		{"gpt-5.3", "You are Codex, a coding agent based on GPT-5"}, // 未单独维护 → 最新
		{"some-unknown-model", "You are Codex, a coding agent based on GPT-5"},
		{"", "You are Codex, a coding agent based on GPT-5"}, // 回退到最新
	}
	for _, c := range cases {
		got := strings.TrimSpace(CodexBaseInstructionsForModel(c.model))
		if got == "" {
			t.Errorf("model %q: got empty instructions", c.model)
			continue
		}
		if !strings.HasPrefix(got, c.wantHead) {
			t.Errorf("model %q: got prefix %q, want %q", c.model, firstLine(got), c.wantHead)
		}
	}
}

// 多个模板的首行完全相同，校验上游 v0.2.29 原文摘要以识别错用或漏同步。
func TestCodexLatestInstructionsTemplates(t *testing.T) {
	for model, digest := range map[string]string{
		"gpt-5.1":       "b59d4cf7a17350eee7fe00c897bf7da7454672788317f23f54d2fb3d57af7bca",
		"gpt-5.2":       "415333a461404a790c981fb00a7b9dc73b1906d3f87133dc8afe7ed77e92bd67",
		"gpt-5.5":       "2351631dfc5644dc5a45eaaca4139475bd02810ee6cb792d058b551559b3242e",
		"gpt-5.6":       "a91357a1cd2727a0be06d461248d6e3a7274746e38108f548a3adf2cc2430415",
		"gpt-6-astra":   "4ddce5803b638f01342f657002289d1307634c677df840eeefdd4bc5b451276d",
		"gpt-6-luna":    "e52174f354e3970ad8de5935fff8d04ddf2890a35659283d163befb56490198c",
		"gpt-6-sol":     "a8567d97e0fb03f19942650430e0905fd2e092f102e8d98c03fc1b89995619c2",
		"gpt-6.1-sol":   "d12e6dbdfd4a4ddb26a1f6048b69a32b8b32f74e4add9791d1dff7f4cac0b032",
		"gpt-6.2-astra": "aa47d2dee261594c4944241b646088730d74d87afa4da8d2da0554540a5e7623",
		"gpt-6.3-astra": "6e6fec53f844610a8e2283eb363f6796ac96ae04a6ac9cdbaab04edc1b968655",
	} {
		got := fmt.Sprintf("%x", sha256.Sum256([]byte(LatestCodexBaseInstructionsForModel(model))))
		if got != digest {
			t.Errorf("%s 的模板摘要为 %s，预期 %s", model, got, digest)
		}
	}
	for model, target := range map[string]string{
		"gpt-5.6-sol": "gpt-5.6", "gpt-5.6-luna": "gpt-5.6", "gpt-5.6-terra": "gpt-5.6",
		"gpt-6": "gpt-6-astra", "gpt-6.1-terra": "gpt-6-astra", "gpt-6.2-sol": "gpt-6.2-astra",
		"gpt-5.4": "gpt-5.5", "unknown": "gpt-5.5",
	} {
		if LatestCodexBaseInstructionsForModel(model) != LatestCodexBaseInstructionsForModel(target) {
			t.Errorf("%s 应复用 %s 的基础指令", model, target)
		}
	}
	if LatestCodexBaseInstructionsForModel("gpt-5.2-codex") != DefaultInstructions {
		t.Error("Codex 型号应继续使用 GPT-5-Codex 模板")
	}
}
