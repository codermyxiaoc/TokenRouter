package service

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"sync"
	"time"
)

// 索引和放行缓存归属于同一份运行时配置。更换配置时整体替换，
// 已经开始的旧审核即使稍后完成，也不能把旧结论写到新配置中。
type moderationCompiledScope struct {
	excludedAccounts map[int64]struct{}
	groups           map[int64]struct{}
	models           map[string]struct{}
	apiKeys          []contentModerationAPIKeyRuntimeEntry
	clean            [16]moderationCleanShard
}

func buildModerationCompiledScope(cfg *ContentModerationConfig) *moderationCompiledScope {
	c := &moderationCompiledScope{apiKeys: cfg.apiKeyEntries()}
	if cfg.AccountExclusionEnabled && len(cfg.ExcludedAccountIDs) > 0 {
		c.excludedAccounts = make(map[int64]struct{}, len(cfg.ExcludedAccountIDs))
		for _, id := range cfg.ExcludedAccountIDs {
			if id > 0 {
				c.excludedAccounts[id] = struct{}{}
			}
		}
	}
	if !cfg.AllGroups {
		c.groups = make(map[int64]struct{}, len(cfg.GroupIDs))
		for _, id := range cfg.GroupIDs {
			c.groups[id] = struct{}{}
		}
	}
	if cfg.ModelFilter.Type != ContentModerationModelFilterAll {
		c.models = make(map[string]struct{}, len(cfg.ModelFilter.Models))
		for _, model := range cfg.ModelFilter.Models {
			c.models[strings.ToLower(strings.TrimSpace(model))] = struct{}{}
		}
	}
	return c
}

func (s *contentModerationRuntimeSnapshot) includesGroup(id *int64) bool {
	if s.compiled == nil {
		return s.config.includesGroup(id)
	}
	if s.config.AllGroups {
		return true
	}
	if id == nil {
		return false
	}
	_, ok := s.compiled.groups[*id]
	return ok
}

func (s *contentModerationRuntimeSnapshot) includesModel(model string) bool {
	if s.compiled == nil {
		return s.config.includesModel(model)
	}
	if s.config.ModelFilter.Type == ContentModerationModelFilterAll {
		return true
	}
	_, listed := s.compiled.models[strings.ToLower(strings.TrimSpace(model))]
	if s.config.ModelFilter.Type == ContentModerationModelFilterInclude {
		return listed
	}
	return !listed
}

func completeModerationScores(scores map[string]float64) bool {
	for _, category := range contentModerationCategoryOrder {
		if v, ok := scores[category]; !ok || v < 0 || v > 1 {
			return false
		}
	}
	return true
}

type moderationCleanEntry struct {
	scores     map[string]float64
	textUnits  int
	imageUnits int
	expires    time.Time
}

type moderationCleanShard struct {
	mu      sync.Mutex
	items   map[[sha256.Size]byte]moderationCleanEntry
	pending map[[sha256.Size]byte]chan struct{}
}

// 仅在关键词、阻断哈希和抽样均通过后，复用同一主体、同一密钥下完整且未命中的同步审核。
// 原文被截断、工具结果或图片被过滤时，原始哈希不能代表实际送审范围。
func (s *ContentModerationService) auditWithCleanCache(ctx context.Context, input ContentModerationCheckInput, cfg *ContentModerationConfig, content, audit ContentModerationInput, hashText string, syncCheck bool) *contentModerationAuditResult {
	run := func() *contentModerationAuditResult {
		return s.auditContentModerationInput(ctx, cfg, audit, syncCheck)
	}
	snap := s.runtimeSnapshot.Load()
	if !syncCheck || cfg.RecordNonHits || input.riskControlLogOnly || input.NoMediaRetention ||
		input.UserID <= 0 || input.APIKeyID <= 0 || snap == nil || snap.config != cfg || snap.compiled == nil ||
		hashText == "" || content.Text != audit.Text || len(content.Images) != len(audit.ImageItems) {
		return run()
	}
	for _, image := range audit.ImageItems {
		if !strings.HasPrefix(image.Reference, "data:") || cfg.Engine == ContentModerationEngineTypeSafe {
			return run()
		}
	}
	// 文本长度和图片数消除原有兼容哈希中文本与图片分隔符的歧义。
	key := sha256.Sum256([]byte(fmt.Sprintf("%d/%d/%d/%d/%d/%q/%q/%q/%q/%d/%d/%s",
		input.UserID, input.APIKeyID, input.BillingUserID, contentModerationLogGroupID(input.TeamID),
		contentModerationLogGroupID(input.GroupID), input.Provider, input.Protocol, input.Endpoint,
		input.Model, len(content.Text), len(content.Images), hashText)))
	shard := &snap.compiled.clean[int(key[0])%len(snap.compiled.clean)]
	shard.mu.Lock()
	done := shard.pending[key]
	if done != nil {
		shard.mu.Unlock()
		select {
		case <-ctx.Done():
			// 等待者取消时不再领取凭据，也不取消其他仍在等待的请求。
			return &contentModerationAuditResult{
				FailedUnits:    []ContentModerationFailedUnit{{Type: ContentModerationItemTypeRequest, Error: publicContentModerationError(ctx.Err())}},
				TextUnitCount:  countContentModerationTextChunks(audit.Text, maxModerationInputRunes, contentModerationChunkOverlap),
				ImageUnitCount: len(audit.ImageItems),
			}
		case <-done:
		}
		shard.mu.Lock()
	}
	if cached, ok := shard.items[key]; ok && time.Now().Before(cached.expires) {
		shard.mu.Unlock()
		return &contentModerationAuditResult{
			CategoryScores: cloneFloatMap(cached.scores), AuditComplete: true,
			TextUnitCount: cached.textUnits, ImageUnitCount: cached.imageUnits,
			SuccessfulUnits: cached.textUnits + cached.imageUnits,
		}
	}
	if done != nil {
		// 共享的只有完整放行结论。首个请求失败、取消或命中时其他请求各自执行。
		shard.mu.Unlock()
		return run()
	}
	if shard.pending == nil {
		shard.pending = make(map[[sha256.Size]byte]chan struct{})
		shard.items = make(map[[sha256.Size]byte]moderationCleanEntry)
	}
	delete(shard.items, key)
	shard.pending[key] = make(chan struct{})
	shard.mu.Unlock()
	defer func() {
		shard.mu.Lock()
		close(shard.pending[key])
		delete(shard.pending, key)
		shard.mu.Unlock()
	}()
	result := run()
	if !result.AuditComplete || result.unsafeToReuse || result.SuccessfulUnits == 0 ||
		len(result.CategoryScores) != len(contentModerationCategoryOrder) || ctx.Err() != nil {
		return result
	}
	if flagged, _, _ := evaluateModerationScores(result.CategoryScores, cfg.Thresholds); flagged {
		return result
	}
	shard.mu.Lock()
	// 每片最多 512 条，淘汰一条只影响命中率，不影响审核结论。
	if len(shard.items) >= 512 {
		for old := range shard.items {
			delete(shard.items, old)
			break
		}
	}
	shard.items[key] = moderationCleanEntry{
		scores: cloneFloatMap(result.CategoryScores), expires: time.Now().Add(5 * time.Minute),
		textUnits: result.TextUnitCount, imageUnits: result.ImageUnitCount,
	}
	shard.mu.Unlock()
	return result
}
