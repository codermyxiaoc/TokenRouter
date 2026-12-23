package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/TokenFlux/TokenRouter/internal/pkg/logger"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/robfig/cron/v3"
	"go.uber.org/zap"
)

const (
	opsCleanupJobName          = "ops_cleanup"
	requestCacheCleanupJobName = "request_cache_cleanup"

	opsCleanupLeaderLockKeyDefault = "ops:cleanup:leader"
	opsCleanupLeaderLockTTLDefault = 30 * time.Minute
)

var opsCleanupCronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

var opsCleanupReleaseScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
  return redis.call("DEL", KEYS[1])
end
return 0
`)

// OpsCleanupService 在同一时区调度运维保留策略和请求缓存全清，两项同时到期时共用维护锁。
type OpsCleanupService struct {
	opsRepo     OpsRepository
	db          *sql.DB
	redisClient *redis.Client
	cfg         *config.Config
	settingRepo SettingRepository

	instanceID string

	// 保护调度器生命周期与当前运维保留设置。
	mu        sync.Mutex
	cron      *cron.Cron
	started   bool
	stopped   bool
	effective config.OpsCleanupConfig

	warnNoRedisOnce sync.Once
}

func NewOpsCleanupService(
	opsRepo OpsRepository,
	db *sql.DB,
	redisClient *redis.Client,
	cfg *config.Config,
	settingRepo SettingRepository,
) *OpsCleanupService {
	return &OpsCleanupService{
		opsRepo:     opsRepo,
		db:          db,
		redisClient: redisClient,
		cfg:         cfg,
		settingRepo: settingRepo,
		instanceID:  uuid.NewString(),
	}
}

// Start 用单个分钟时钟检查两个五段计划，避免同一分钟的清理任务互相抢锁。
// @project-doc docs/operations/observability_and_data_lifecycle.md#request_cache_scheduled_clear
func (s *OpsCleanupService) Start() {
	if s == nil || (s.cfg != nil && !s.cfg.Ops.Enabled) {
		return
	}
	if s.opsRepo == nil || s.db == nil {
		logger.LegacyPrintf("service.ops_cleanup", "[OpsCleanup] not started (missing deps)")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.stopped {
		return
	}
	loc := time.Local
	if s.cfg != nil && strings.TrimSpace(s.cfg.Timezone) != "" {
		if parsed, err := time.LoadLocation(strings.TrimSpace(s.cfg.Timezone)); err == nil {
			loc = parsed
		}
	}
	c := cron.New(cron.WithParser(opsCleanupCronParser), cron.WithLocation(loc))
	if _, err := c.AddFunc("* * * * *", func() { s.runScheduled(time.Now().In(loc)) }); err != nil {
		logger.LegacyPrintf("service.ops_cleanup", "[OpsCleanup] not started: %v", err)
		return
	}
	s.started = true
	s.cron = c
	c.Start()
}

// Stop 停止调度，在锁外等待已进入的任务退出。
func (s *OpsCleanupService) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.stopped = true
	c := s.cron
	s.cron = nil
	s.mu.Unlock()
	if c == nil {
		return
	}
	ctx := c.Stop()
	select {
	case <-ctx.Done():
	case <-time.After(opsCleanupCronStopTimeout):
		logger.LegacyPrintf("service.ops_cleanup", "[OpsCleanup] cron stop timed out")
	}
}

// Reload 立即更新当前保留设置，调度器在下一个分钟边界重新核对持久化配置。
func (s *OpsCleanupService) Reload(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started && !s.stopped {
		s.computeEffectiveLocked(ctx)
	}
	return nil
}

// computeEffectiveLocked 计算"生效配置"并写入 s.effective。调用方持锁。
//
// 优先级：UI 写入的 settings.ops_advanced_settings.data_retention（权威）覆盖 cfg.Ops.Cleanup 的副本。
//   - Enabled：settings 直接覆盖
//   - Schedule：settings 非空时覆盖，否则保留 cfg
//   - *RetentionDays：settings >=0 时覆盖（包括 0=TRUNCATE），<0 沿用 cfg
//
// 若 settings 表无该 key（ErrSettingNotFound）或解析失败，整体 fallback 到 cfg.Ops.Cleanup。
// 返回值表示运维计划可用于本轮调度。读取异常时不得在部署配置的默认时间意外执行清除。
func (s *OpsCleanupService) computeEffectiveLocked(ctx context.Context) bool {
	base := config.OpsCleanupConfig{}
	if s.cfg != nil {
		base = s.cfg.Ops.Cleanup
	}
	if base.BatchSize <= 0 {
		base.BatchSize = opsCleanupDefaultBatchSize
	}
	if base.BatchPauseMS <= 0 {
		base.BatchPauseMS = int(opsCleanupDefaultBatchPause / time.Millisecond)
	}

	if s.settingRepo == nil {
		s.effective = base
		return true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	scheduleValid := true
	raw, err := s.settingRepo.GetValue(ctx, SettingKeyOpsAdvancedSettings)
	if err != nil {
		if !errors.Is(err, ErrSettingNotFound) {
			scheduleValid = false
			logger.LegacyPrintf("service.ops_cleanup",
				"[OpsCleanup] read advanced settings failed, skipping retention: %v", err)
		}
	} else if strings.TrimSpace(raw) != "" {
		var adv OpsAdvancedSettings
		if err := json.Unmarshal([]byte(raw), &adv); err != nil {
			scheduleValid = false
			logger.LegacyPrintf("service.ops_cleanup",
				"[OpsCleanup] parse advanced settings failed, skipping retention: %v", err)
		} else {
			dr := adv.DataRetention
			base.Enabled = dr.CleanupEnabled
			if sched := strings.TrimSpace(dr.CleanupSchedule); sched != "" {
				base.Schedule = sched
			}
			if dr.CleanupBatchSize > 0 {
				base.BatchSize = dr.CleanupBatchSize
			}
			if dr.CleanupPauseMS > 0 {
				base.BatchPauseMS = dr.CleanupPauseMS
			}
			if dr.ErrorLogRetentionDays >= 0 {
				base.ErrorLogRetentionDays = dr.ErrorLogRetentionDays
			}
			if dr.MinuteMetricsRetentionDays >= 0 {
				base.MinuteMetricsRetentionDays = dr.MinuteMetricsRetentionDays
			}
			if dr.HourlyMetricsRetentionDays >= 0 {
				base.HourlyMetricsRetentionDays = dr.HourlyMetricsRetentionDays
			}
		}
	}

	// 系统日志保留期由运行时日志配置负责，避免与错误日志保留期错误绑定。
	runtimeRaw, runtimeErr := s.settingRepo.GetValue(ctx, SettingKeyOpsRuntimeLogConfig)
	if runtimeErr != nil && !errors.Is(runtimeErr, ErrSettingNotFound) {
		logger.LegacyPrintf("service.ops_cleanup",
			"[OpsCleanup] read runtime log config failed, using cfg: %v", runtimeErr)
	} else if strings.TrimSpace(runtimeRaw) != "" {
		var runtimeCfg OpsRuntimeLogConfig
		if err := json.Unmarshal([]byte(runtimeRaw), &runtimeCfg); err != nil {
			logger.LegacyPrintf("service.ops_cleanup",
				"[OpsCleanup] parse runtime log config failed, using cfg: %v", err)
		} else if runtimeCfg.RetentionDays > 0 {
			base.SystemLogRetentionDays = runtimeCfg.RetentionDays
		}
	}
	s.effective = base
	return scheduleValid
}

// 每分钟重新读取设置，跨实例修改从下一个分钟边界生效。
func (s *OpsCleanupService) refreshEffectiveBeforeRun(ctx context.Context) (config.OpsCleanupConfig, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	valid := s.computeEffectiveLocked(ctx)
	return s.effective, valid
}

// 五段 Cron 的最小粒度为分钟，使用服务时区匹配当前分钟，忽略唤醒的秒级偏差。
func opsCleanupDue(now time.Time, spec string) bool {
	schedule, err := opsCleanupCronParser.Parse(spec)
	if err != nil {
		logger.LegacyPrintf("service.ops_cleanup", "[OpsCleanup] invalid schedule: %v", err)
		return false
	}
	minute := now.Truncate(time.Minute)
	return schedule.Next(minute.Add(-time.Minute)).Equal(minute)
}

// 缓存计划独立于错误日志保留期。旧配置没有独立计划时仅跟随已启用的运维清理。
func (s *OpsCleanupService) requestCacheClearDue(ctx context.Context, now time.Time, opsDue bool) bool {
	if s.settingRepo == nil {
		return false
	}
	raw, err := s.settingRepo.GetValue(ctx, SettingKeyRequestDataCacheSettings)
	if err != nil {
		if !errors.Is(err, ErrSettingNotFound) {
			logger.LegacyPrintf("service.ops_cleanup", "[OpsCleanup] skipping request cache cleanup: %v", err)
		}
		return false
	}
	cfg := parseRequestDataCacheSettings(raw)
	if !cfg.ScheduledClearAll || ValidateRequestDataCacheSettings(cfg) != nil {
		return false
	}
	if cfg.ClearAllSchedule == "" {
		return opsDue
	}
	return opsCleanupDue(now, cfg.ClearAllSchedule)
}

func (s *OpsCleanupService) runScheduled(now time.Time) {
	if s == nil || s.db == nil || s.opsRepo == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), opsCleanupRunTimeout)
	defer cancel()

	effective, valid := s.refreshEffectiveBeforeRun(ctx)
	schedule := strings.TrimSpace(effective.Schedule)
	if schedule == "" {
		schedule = opsCleanupDefaultSchedule
	}
	opsDue := valid && effective.Enabled && opsCleanupDue(now, schedule)
	clearAll := s.requestCacheClearDue(ctx, now, opsDue)
	if !opsDue && !clearAll {
		return
	}
	jobName := opsCleanupJobName
	if !opsDue {
		jobName = requestCacheCleanupJobName
	}

	release, ok := s.tryAcquireLeaderLock(ctx)
	if !ok {
		return
	}
	if release != nil {
		defer release()
	}

	releaseMaintenance, acquired, lockErr := tryAcquireDatabaseHeavyMaintenanceLock(ctx, s.db)
	if lockErr != nil {
		s.recordHeartbeatError(jobName, time.Now().UTC(), 0, lockErr)
		logger.LegacyPrintf("service.ops_cleanup", "[OpsCleanup] acquire maintenance lock failed: %v", lockErr)
		return
	}
	if !acquired {
		s.recordHeartbeatError(jobName, time.Now().UTC(), 0, ErrDatabaseMaintenanceBusy)
		logger.LegacyPrintf("service.ops_cleanup", "[OpsCleanup] skipped: database maintenance task is running")
		return
	}
	defer releaseMaintenance()

	startedAt := time.Now().UTC()
	effective.Enabled = opsDue
	counts, err := s.runCleanupOnce(ctx, effective, clearAll)
	if err != nil {
		s.recordHeartbeatError(jobName, startedAt, time.Since(startedAt), err)
		logger.LegacyPrintf("service.ops_cleanup", "[OpsCleanup] cleanup failed: %v", err)
		return
	}
	s.recordHeartbeatSuccess(jobName, startedAt, time.Since(startedAt), counts)
	// 成功完成属于常规运行事件，显式写入 info 并保留可查询的删除计数字段。
	logger.L().Info("[OpsCleanup] cleanup complete",
		zap.String("component", "service.ops_cleanup"),
		zap.String("deleted_counts", counts.String()),
	)
}

// runCleanupOnce 只执行本轮到期的任务。缓存清理只允许通过仓库整表清空。
func (s *OpsCleanupService) runCleanupOnce(ctx context.Context, effective config.OpsCleanupConfig, clearAll bool) (opsCleanupDeletedCounts, error) {
	out := opsCleanupDeletedCounts{}
	if s == nil || s.db == nil {
		return out, nil
	}

	// 优先释放快照空间，直接复用手动“清除全部”的 TRUNCATE。估算为零也表示本轮已处理。
	var clearErr error
	if clearAll {
		if s.opsRepo == nil {
			clearErr = errors.New("request cache cleanup repository unavailable")
		} else {
			clearCtx, cancel := context.WithTimeout(ctx, opsCleanupBatchTimeout)
			estimated, err := s.opsRepo.DeleteRequestDataCache(clearCtx, "")
			cancel()
			if err != nil {
				clearErr = fmt.Errorf("truncate scheduled request data cache: %w", err)
			} else {
				out.requestDetails = estimated
				out.requestDetailsTruncated = true
				out.batches++
			}
		}
		if clearErr != nil {
			logger.LegacyPrintf("service.ops_cleanup", "[OpsCleanup] request cache cleanup failed, continuing other tables: %v", clearErr)
		}
	}

	// 仅缓存计划到期时，不得触碰运维日志、错误记录及指标表。
	if !effective.Enabled {
		return out, clearErr
	}
	now := time.Now().UTC()
	targets := []opsCleanupTarget{
		{effective.ErrorLogRetentionDays, "ops_error_logs", "created_at", false, &out.errorLogs},
		{effective.ErrorLogRetentionDays, "ops_ingress_reject_aggregates", "bucket_start", false, &out.ingressRejects},
		{effective.ErrorLogRetentionDays, "ops_alert_events", "fired_at", false, &out.alertEvents},
		{effective.SystemLogRetentionDays, "ops_system_logs", "created_at", false, &out.systemLogs},
		{effective.ErrorLogRetentionDays, "ops_system_log_cleanup_audits", "created_at", false, &out.logAudits},
		{effective.MinuteMetricsRetentionDays, "ops_system_metrics", "created_at", false, &out.systemMetrics},
		{effective.HourlyMetricsRetentionDays, "ops_metrics_hourly", "bucket_start", false, &out.hourlyPreagg},
		{effective.HourlyMetricsRetentionDays, "ops_metrics_daily", "bucket_date", true, &out.dailyPreagg},
	}
	batchSize := effective.BatchSize
	if batchSize <= 0 {
		batchSize = opsCleanupDefaultBatchSize
	}
	batchPause := time.Duration(effective.BatchPauseMS) * time.Millisecond
	if batchPause <= 0 {
		batchPause = opsCleanupDefaultBatchPause
	}

	for _, t := range targets {
		cutoff, truncate, ok := opsCleanupPlan(now, t.retentionDays)
		if !ok {
			continue
		}
		result, err := opsCleanupRunOne(ctx, s.db, truncate, cutoff, t.table, t.timeCol, t.castDate, batchSize, batchPause)
		if err != nil {
			return out, errors.Join(clearErr, err)
		}
		*t.counter = result.deleted
		out.batches += result.batches
		out.throttled += result.throttled
		logger.LegacyPrintf("service.ops_cleanup",
			"[OpsCleanup] table complete: table=%s deleted=%d batches=%d throttled_ms=%d",
			t.table, result.deleted, result.batches, result.throttled.Milliseconds())
	}

	// 全清失败也不回退到逐行删除，其他表处理完再将错误交给心跳。
	return out, clearErr
}

func (s *OpsCleanupService) tryAcquireLeaderLock(ctx context.Context) (func(), bool) {
	if s == nil {
		return nil, false
	}
	// In simple run mode, assume single instance.
	if s.cfg != nil && s.cfg.RunMode == config.RunModeSimple {
		return nil, true
	}

	key := opsCleanupLeaderLockKeyDefault
	ttl := opsCleanupLeaderLockTTLDefault

	// Prefer Redis leader lock when available, but avoid stampeding the DB when Redis is flaky by
	// falling back to a DB advisory lock.
	if s.redisClient != nil {
		ok, err := s.redisClient.SetNX(ctx, key, s.instanceID, ttl).Result()
		if err == nil {
			if !ok {
				return nil, false
			}
			return func() {
				_, _ = opsCleanupReleaseScript.Run(ctx, s.redisClient, []string{key}, s.instanceID).Result()
			}, true
		}
		// Redis error: fall back to DB advisory lock.
		s.warnNoRedisOnce.Do(func() {
			logger.LegacyPrintf("service.ops_cleanup", "[OpsCleanup] leader lock SetNX failed; falling back to DB advisory lock: %v", err)
		})
	} else {
		s.warnNoRedisOnce.Do(func() {
			logger.LegacyPrintf("service.ops_cleanup", "[OpsCleanup] redis not configured; using DB advisory lock")
		})
	}

	release, ok := tryAcquireDBAdvisoryLock(ctx, s.db, hashAdvisoryLockID(key))
	if !ok {
		return nil, false
	}
	return release, true
}

func (s *OpsCleanupService) recordHeartbeatSuccess(jobName string, runAt time.Time, duration time.Duration, counts opsCleanupDeletedCounts) {
	if s == nil || s.opsRepo == nil {
		return
	}
	now := time.Now().UTC()
	durMs := duration.Milliseconds()
	result := truncateString(counts.String(), 2048)
	ctx, cancel := context.WithTimeout(context.Background(), opsCleanupHeartbeatTimeout)
	defer cancel()
	_ = s.opsRepo.UpsertJobHeartbeat(ctx, &OpsUpsertJobHeartbeatInput{
		JobName:        jobName,
		LastRunAt:      &runAt,
		LastSuccessAt:  &now,
		LastDurationMs: &durMs,
		LastResult:     &result,
	})
}

func (s *OpsCleanupService) recordHeartbeatError(jobName string, runAt time.Time, duration time.Duration, err error) {
	if s == nil || s.opsRepo == nil || err == nil {
		return
	}
	now := time.Now().UTC()
	durMs := duration.Milliseconds()
	msg := truncateString(err.Error(), 2048)
	ctx, cancel := context.WithTimeout(context.Background(), opsCleanupHeartbeatTimeout)
	defer cancel()
	_ = s.opsRepo.UpsertJobHeartbeat(ctx, &OpsUpsertJobHeartbeatInput{
		JobName:        jobName,
		LastRunAt:      &runAt,
		LastErrorAt:    &now,
		LastError:      &msg,
		LastDurationMs: &durMs,
	})
}
