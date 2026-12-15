package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 使用同步测试仓储，便于逐请求核对审计日志和计数。
func moderationFastPathService(t *testing.T, baseURL string, record bool) (*ContentModerationService, *contentModerationTestRepo) {
	t.Helper()
	cfg := defaultContentModerationConfig()
	cfg.Enabled = true
	cfg.APIKeys = []string{"sk-test"}
	cfg.BaseURL, cfg.RetryCount, cfg.RecordNonHits = baseURL, 0, record
	cfg.PreHashCheckEnabled = true
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	s := runtimeCacheTestService(&contentModerationRuntimeSettingRepo{values: map[string]string{
		SettingKeyRiskControlEnabled: "true", SettingKeyContentModerationConfig: string(raw),
	}}, time.Hour)
	s.hashCache = &contentModerationTestHashCache{}
	return s, s.repo.(*contentModerationTestRepo)
}

func moderationCleanScores() map[string]float64 {
	scores := ContentModerationDefaultThresholds()
	for k := range scores {
		scores[k] = 0.1
	}
	return scores
}

func TestContentModerationFastPathScopeAndInvalidation(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(moderationAPIResponse{Results: []moderationAPIResult{{CategoryScores: moderationCleanScores()}}})
	}))
	defer server.Close()
	s, _ := moderationFastPathService(t, server.URL, false)
	ctx := context.Background()
	input := runtimeCacheTestInput("a")
	input.UserID, input.APIKeyID = 1, 2
	check := func() *ContentModerationDecision {
		decision, err := s.Check(ctx, input)
		require.NoError(t, err)
		return decision
	}
	// 并发的同一输入仅向外发送一次，每个请求都保留本地统计及独立返回值。
	const n = 12
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d, err := s.Check(ctx, input)
			if err != nil || d == nil || !d.Allowed || d.CategoryScores["sexual"] != 0.1 {
				t.Errorf("审核结果异常 %v %v", d, err)
				return
			}
			d.CategoryScores["sexual"] = 1
		}()
	}
	wg.Wait()
	require.EqualValues(t, 1, calls.Load())
	require.EqualValues(t, n, s.preBlockChecked.Load())
	require.Len(t, s.hashCache.(*contentModerationTestHashCache).snapshotChecked(), n)
	require.Equal(t, 0.1, check().CategoryScores["sexual"])
	input.UserID++
	check()
	input.APIKeyID++
	check()
	input.GroupID = moderationProxyIDPtr(3)
	check()
	input.Model = "other"
	check()
	require.EqualValues(t, 5, calls.Load())

	// 新增阻断哈希优先于缓存，随后即使清空哈希也必须使用新的阈值。
	hash := ExtractContentModerationInput(input.Protocol, input.Body).Hash()
	require.NoError(t, s.hashCache.RecordFlaggedInputHash(ctx, hash))
	require.Equal(t, ContentModerationActionHashBlock, check().Action)
	_, err := s.hashCache.DeleteFlaggedInputHash(ctx, hash)
	require.NoError(t, err)
	_, err = s.UpdateConfig(ctx, UpdateContentModerationConfigInput{Thresholds: &map[string]float64{"sexual": 0.09}})
	require.NoError(t, err)
	require.True(t, check().Blocked)
	require.EqualValues(t, 6, calls.Load())
}

func TestContentModerationFastPathExcludesNonReusableInputs(t *testing.T) {
	for _, tc := range []struct {
		name                                        string
		record, private, partial, external, failure bool
	}{
		{name: "记录未命中", record: true},
		{name: "禁止留存", private: true},
		{name: "分类不全", partial: true},
		{name: "外链图片", external: true},
		{name: "部分审核失败", failure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				body, _ := io.ReadAll(r.Body)
				if tc.failure && strings.Contains(string(body), "image_url") {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				scores := moderationCleanScores()
				if tc.partial {
					delete(scores, "sexual")
				}
				_ = json.NewEncoder(w).Encode(moderationAPIResponse{Results: []moderationAPIResult{{CategoryScores: scores}}})
			}))
			defer server.Close()
			s, repo := moderationFastPathService(t, server.URL, tc.record)
			input := runtimeCacheTestInput("same")
			input.UserID, input.APIKeyID, input.NoMediaRetention = 1, 2, tc.private
			if tc.external {
				input.Body = []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":"https://example.invalid/img"}]}]}`)
			}
			if tc.failure {
				input.Body = []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"same"},{"type":"image_url","image_url":"data:image/png;base64,AAAA"}]}]}`)
			}
			for range 2 {
				d, err := s.Check(context.Background(), input)
				require.NoError(t, err)
				require.True(t, d.Allowed)
			}
			if tc.failure {
				require.EqualValues(t, 4, calls.Load())
				require.Len(t, repo.logs, 2)
				require.False(t, repo.logs[1].AuditComplete)
			} else {
				require.EqualValues(t, 2, calls.Load())
			}
			if tc.record {
				require.Len(t, repo.logs, 2)
			}
		})
	}
}

func TestContentModerationRejectsExcessResponse(t *testing.T) {
	for _, suffix := range []string{"{}", strings.Repeat(" ", 1<<20)} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"results":[{"category_scores":{"sexual":0.1}}]}`+suffix)
		}))
		cfg := defaultContentModerationConfig()
		cfg.BaseURL = server.URL
		s := &ContentModerationService{httpClient: server.Client()}
		_, err := s.callModerationOnceWithInput(context.Background(), cfg, "test", "test", nil)
		server.Close()
		require.Error(t, err)
	}
}
