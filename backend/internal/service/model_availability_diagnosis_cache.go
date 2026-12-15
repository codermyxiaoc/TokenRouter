package service

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	defaultModelAvailabilityDiagnosisCacheTTL = 5 * time.Second

	modelAvailabilityDiagnosisCacheMaxEntries = 1024
)

// 按映射后的模型、分组、平台和会改变候选条件的上下文隔离诊断结果。
type modelAvailabilityDiagnosisCacheKey struct {
	platform   string
	model      string
	groupID    int64
	noGroup    bool
	grouped    bool
	contextKey string
}

func (k modelAvailabilityDiagnosisCacheKey) singleflightKey() string {
	return strings.Join([]string{
		strconv.Quote(k.platform),
		strconv.Quote(k.model),
		strconv.Quote(k.contextKey),
		strconv.FormatInt(k.groupID, 10),
		strconv.FormatBool(k.noGroup),
		strconv.FormatBool(k.grouped),
	}, "|")
}

type modelAvailabilityDiagnosisCacheEntry struct {
	diagnosis ModelAvailabilityDiagnosis
	expiresAt time.Time
}

type modelAvailabilityDiagnosisCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[modelAvailabilityDiagnosisCacheKey]modelAvailabilityDiagnosisCacheEntry
	sf      singleflight.Group
}

// 只合并等价的无账号诊断，数据库错误不能写入缓存或影响调度。
func (c *modelAvailabilityDiagnosisCache) getOrLoad(
	key modelAvailabilityDiagnosisCacheKey,
	load func() (ModelAvailabilityDiagnosis, bool),
) ModelAvailabilityDiagnosis {
	if load == nil {
		return ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}
	}
	if c == nil {
		diagnosis, _ := load()
		return diagnosis
	}
	if diagnosis, ok := c.get(key, time.Now()); ok {
		return diagnosis
	}
	value, _, _ := c.sf.Do(key.singleflightKey(), func() (any, error) {
		now := time.Now()
		if diagnosis, ok := c.get(key, now); ok {
			return diagnosis, nil
		}
		diagnosis, cacheable := load()
		if cacheable {
			c.set(key, diagnosis, now)
		}
		return diagnosis, nil
	})
	if diagnosis, ok := value.(ModelAvailabilityDiagnosis); ok {
		return diagnosis
	}
	diagnosis, _ := load()
	return diagnosis
}

func (c *modelAvailabilityDiagnosisCache) get(key modelAvailabilityDiagnosisCacheKey, now time.Time) (ModelAvailabilityDiagnosis, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return ModelAvailabilityDiagnosis{}, false
	}
	if !now.Before(entry.expiresAt) {
		delete(c.entries, key)
		return ModelAvailabilityDiagnosis{}, false
	}
	return entry.diagnosis, true
}

func (c *modelAvailabilityDiagnosisCache) set(key modelAvailabilityDiagnosisCacheKey, diagnosis ModelAvailabilityDiagnosis, now time.Time) {
	ttl := c.ttl
	if ttl <= 0 {
		ttl = defaultModelAvailabilityDiagnosisCacheTTL
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[modelAvailabilityDiagnosisCacheKey]modelAvailabilityDiagnosisCacheEntry)
	}
	if len(c.entries) >= modelAvailabilityDiagnosisCacheMaxEntries {
		for cachedKey, entry := range c.entries {
			if !now.Before(entry.expiresAt) {
				delete(c.entries, cachedKey)
			}
		}
	}
	if len(c.entries) >= modelAvailabilityDiagnosisCacheMaxEntries {
		var oldestKey modelAvailabilityDiagnosisCacheKey
		var oldest time.Time
		found := false
		for cachedKey, entry := range c.entries {
			if !found || entry.expiresAt.Before(oldest) {
				oldestKey = cachedKey
				oldest = entry.expiresAt
				found = true
			}
		}
		if found {
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = modelAvailabilityDiagnosisCacheEntry{diagnosis: diagnosis, expiresAt: now.Add(ttl)}
}

// 账号白名单及专项模型声明依赖请求级绑定，直接绕开共享诊断缓存。
func (c *modelAvailabilityDiagnosisCache) diagnose(ctx context.Context, groupID *int64, platform, model string, grouped bool, load func() (ModelAvailabilityDiagnosis, bool)) ModelAvailabilityDiagnosis {
	if ctx.Value(anthropicWindowSelectionKey{}) != nil || ctx.Value(typeSafeModelDeclarationKey{}) != nil || len(model) > 512 {
		result, _ := load()
		return result
	}
	thinking, known := ThinkingEnabledFromContext(ctx)
	key := modelAvailabilityDiagnosisCacheKey{platform: platform, model: strings.Clone(model), noGroup: groupID == nil, grouped: grouped,
		contextKey: strings.Join([]string{strconv.FormatBool(thinking), strconv.FormatBool(known), strconv.FormatBool(requiresGeminiNativeAccountSelection(ctx)), strconv.FormatBool(openAIHTTPPassthroughRoutingFromContext(ctx))}, ",")}
	if groupID != nil {
		key.groupID = *groupID
	}
	return c.getOrLoad(key, load)
}
