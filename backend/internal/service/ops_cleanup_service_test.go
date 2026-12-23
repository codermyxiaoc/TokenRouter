package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/stretchr/testify/require"
)

// 错误日志的保留策略不再决定任何请求快照的清理时机，零天也不例外。
func TestOpsCleanupRetentionNeverTouchesRequestDetails(t *testing.T) {
	for _, days := range []int{7, 0} {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		svc := &OpsCleanupService{db: db}
		cfg := config.OpsCleanupConfig{
			Enabled: true, ErrorLogRetentionDays: days, SystemLogRetentionDays: -1,
			MinuteMetricsRetentionDays: -1, HourlyMetricsRetentionDays: -1, BatchSize: 100,
		}
		for _, table := range []string{"ops_error_logs", "ops_ingress_reject_aggregates", "ops_alert_events", "ops_system_log_cleanup_audits"} {
			if days == 0 {
				mock.ExpectQuery("SELECT COALESCE").WithArgs(table).WillReturnRows(sqlmock.NewRows([]string{"estimate"}).AddRow(2))
				mock.ExpectExec("TRUNCATE TABLE " + table + "$").WillReturnResult(sqlmock.NewResult(0, 0))
			} else {
				mock.ExpectExec("DELETE FROM "+table+" AS target").WithArgs(sqlmock.AnyArg(), 100).WillReturnResult(sqlmock.NewResult(0, 2))
			}
		}
		counts, err := svc.runCleanupOnce(t.Context(), cfg, false)
		require.NoError(t, err)
		require.EqualValues(t, 2, counts.errorLogs)
		require.Zero(t, counts.requestDetails)
		require.False(t, counts.requestDetailsTruncated)
		mock.ExpectClose()
		require.NoError(t, db.Close())
		require.NoError(t, mock.ExpectationsWereMet())
	}
}

func TestOpsCleanupPlan(t *testing.T) {
	now := time.Date(2026, 4, 29, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name         string
		days         int
		wantOK       bool
		wantTruncate bool
		wantCutoff   time.Time
	}{
		{name: "negative skips", days: -1, wantOK: false},
		{name: "zero truncates", days: 0, wantOK: true, wantTruncate: true},
		{name: "positive yields past cutoff", days: 7, wantOK: true, wantCutoff: now.AddDate(0, 0, -7)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cutoff, truncate, ok := opsCleanupPlan(now, tc.days)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if truncate != tc.wantTruncate {
				t.Fatalf("truncate = %v, want %v", truncate, tc.wantTruncate)
			}
			if !tc.wantTruncate && !cutoff.Equal(tc.wantCutoff) {
				t.Fatalf("cutoff = %v, want %v", cutoff, tc.wantCutoff)
			}
		})
	}
}

func TestIsMissingRelationError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil is not missing", err: nil, want: false},
		{name: "match relation does not exist", err: fakeErr(`pq: relation "ops_error_logs" does not exist`), want: true},
		{name: "match case-insensitive", err: fakeErr(`ERROR: Relation "x" Does Not Exist`), want: true},
		{name: "non-matching error", err: fakeErr("connection refused"), want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isMissingRelationError(tc.err); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDeleteOldRowsByCTIDBatchesAndThrottles(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	defer func() { _ = db.Close() }()

	cutoff := time.Date(2026, 7, 15, 0, 0, 0, 0, time.UTC)
	query := `(?s)WITH batch AS MATERIALIZED.*ORDER BY created_at ASC, id ASC.*DELETE FROM ops_system_logs AS target`
	mock.ExpectExec(query).WithArgs(cutoff, 2).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec(query).WithArgs(cutoff, 2).WillReturnResult(sqlmock.NewResult(0, 1))

	result, err := deleteOldRowsByCTID(context.Background(), db, "ops_system_logs", "created_at", cutoff, 2, time.Millisecond, false)
	if err != nil {
		t.Fatalf("delete rows: %v", err)
	}
	if result.deleted != 3 || result.batches != 2 {
		t.Fatalf("result = %#v, want deleted=3 batches=2", result)
	}
	if result.throttled <= 0 {
		t.Fatalf("throttled = %v, want positive duration", result.throttled)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sql expectations: %v", err)
	}
}

func TestTruncateOpsTableUsesStatisticsInsteadOfFullCount(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	defer func() { _ = db.Close() }()

	mock.ExpectQuery(`(?s)SELECT COALESCE.*FROM pg_class.*to_regclass`).
		WithArgs("ops_error_logs").
		WillReturnRows(sqlmock.NewRows([]string{"estimated_rows"}).AddRow(int64(4200)))
	mock.ExpectExec(`TRUNCATE TABLE ops_error_logs`).
		WillReturnResult(sqlmock.NewResult(0, 0))

	estimatedRows, err := truncateOpsTable(context.Background(), db, "ops_error_logs")
	if err != nil {
		t.Fatalf("truncate table: %v", err)
	}
	if estimatedRows != 4200 {
		t.Fatalf("estimated rows = %d, want 4200", estimatedRows)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sql expectations: %v", err)
	}
}

func TestSleepOpsCleanupWithContextHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleepOpsCleanupWithContext(ctx, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context canceled", err)
	}
}

type fakeErr string

func (e fakeErr) Error() string { return string(e) }

// 通过与手动全清相同的空类别调用仓库，不能对任一类别再次批删。
type scheduledCacheRepo struct {
	heartbeats []*OpsUpsertJobHeartbeatInput
	OpsRepository
	kinds     []string
	estimated int64
	err       error
}

func (r *scheduledCacheRepo) DeleteRequestDataCache(ctx context.Context, kind string) (int64, error) {
	r.kinds = append(r.kinds, kind)
	return r.estimated, r.err
}

func (r *scheduledCacheRepo) UpsertJobHeartbeat(_ context.Context, beat *OpsUpsertJobHeartbeatInput) error {
	r.heartbeats = append(r.heartbeats, beat)
	return nil
}

// 独立计划应在运维保留策略关闭时照常执行，保存本身不清空任何缓存。
func TestOpsCleanupScheduledRequestDataCache(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	settings := newRuntimeSettingRepoStub()
	repo := &scheduledCacheRepo{estimated: 42}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Ops.Cleanup = config.OpsCleanupConfig{Schedule: "0 3 * * *", ErrorLogRetentionDays: 7, SystemLogRetentionDays: -1, MinuteMetricsRetentionDays: -1, HourlyMetricsRetentionDays: -1, BatchSize: 100}
	svc := NewOpsCleanupService(repo, db, nil, cfg, settings)
	admin := &OpsService{opsRepo: repo, settingRepo: settings}
	ctx := t.Context()
	cache := DefaultRequestDataCacheSettings()
	require.False(t, cache.ScheduledClearAll)
	cache.ScheduledClearAll = true
	cache.ClearAllSchedule = "15 */6 * * *"
	_, err = admin.UpdateRequestDataCacheSettings(ctx, &cache)
	require.NoError(t, err)
	require.Empty(t, repo.kinds)
	loaded, err := admin.GetRequestDataCacheSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, cache.ClearAllSchedule, loaded.ClearAllSchedule)
	loc := time.FixedZone("UTC+8", 8*3600)
	now := time.Date(2026, 12, 24, 6, 15, 2, 0, loc)
	expectLock := func() {
		mock.ExpectQuery("SELECT pg_try_advisory_lock").WithArgs(databaseHeavyMaintenanceLockID).
			WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(true))
	}
	expectUnlock := func() {
		mock.ExpectExec("SELECT pg_advisory_unlock").WithArgs(databaseHeavyMaintenanceLockID).
			WillReturnResult(sqlmock.NewResult(0, 1))
	}
	expectLogs := func() {
		for _, table := range []string{"ops_error_logs", "ops_ingress_reject_aggregates", "ops_alert_events", "ops_system_log_cleanup_audits"} {
			mock.ExpectExec("DELETE FROM "+table+" AS target").WithArgs(sqlmock.AnyArg(), 100).WillReturnResult(sqlmock.NewResult(0, 3))
		}
	}

	// 非计划时间不得锁库。按服务所在时区运行，不把 UTC 日程误作本地时间。
	svc.runScheduled(now.Add(-time.Minute))
	svc.runScheduled(now.UTC())
	require.Empty(t, repo.heartbeats)
	expectLock()
	expectUnlock()
	svc.runScheduled(now)
	require.Equal(t, []string{""}, repo.kinds)
	require.Len(t, repo.heartbeats, 1)
	require.Equal(t, requestCacheCleanupJobName, repo.heartbeats[0].JobName)
	require.NotNil(t, repo.heartbeats[0].LastResult)
	require.Contains(t, *repo.heartbeats[0].LastResult, "request_details=42 request_details_truncated=true")

	// 同一分钟两项都到期，只全清一次；其余表继续执行自己的保留策略。
	cfg.Ops.Cleanup.Enabled = true
	cache.ClearAllSchedule = "0 3 * * *"
	_, err = admin.UpdateRequestDataCacheSettings(ctx, &cache)
	require.NoError(t, err)
	repo.estimated = 0
	atThree := time.Date(2026, 12, 25, 3, 0, 0, 0, loc)
	expectLock()
	expectLogs()
	expectUnlock()
	svc.runScheduled(atThree)
	require.Equal(t, []string{"", ""}, repo.kinds)
	require.Len(t, repo.heartbeats, 2)
	require.Equal(t, opsCleanupJobName, repo.heartbeats[1].JobName)
	require.Contains(t, *repo.heartbeats[1].LastResult, "request_details=0 request_details_truncated=true")

	// 关闭全清后即使运维任务到期，普通、错误以及历史快照也不能被批删。
	cache.ScheduledClearAll = false
	_, err = admin.UpdateRequestDataCacheSettings(ctx, &cache)
	require.NoError(t, err)
	expectLock()
	expectLogs()
	expectUnlock()
	svc.runScheduled(atThree.Add(24 * time.Hour))
	require.Equal(t, []string{"", ""}, repo.kinds)
	require.Len(t, repo.heartbeats, 3)
	require.Contains(t, *repo.heartbeats[2].LastResult, "request_details_truncated=false")
	require.NoError(t, mock.ExpectationsWereMet())
}

// 已启用的旧配置跟随运维计划，旧的分类时长不再触发任何任务。
func TestOpsCleanupRequestCacheLegacyAndInvalidSchedule(t *testing.T) {
	settings := newRuntimeSettingRepoStub()
	svc := &OpsCleanupService{settingRepo: settings}
	ctx := t.Context()
	now := time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)
	for _, raw := range []string{"", `{}`, `{"scheduled_clear_all":"true"}`, `{"scheduled_clear_all":true,`, `{"scheduled_clear_all":true,"clear_all_schedule":"bad"}`, `{"scheduled_clear_all":false,"clear_all_schedule":"* * * * *"}`} {
		settings.values[SettingKeyRequestDataCacheSettings] = raw
		require.False(t, svc.requestCacheClearDue(ctx, now, true))
	}
	settings.values[SettingKeyRequestDataCacheSettings] = `{"scheduled_clear_all":true,"error":{"ttl_minutes":60},"normal":{"ttl_minutes":10}}`
	require.True(t, svc.requestCacheClearDue(ctx, now, true))
	require.False(t, svc.requestCacheClearDue(ctx, now, false))
	settings.values[SettingKeyRequestDataCacheSettings] = `{"scheduled_clear_all":true,"clear_all_schedule":"0 4 * * *"}`
	require.False(t, svc.requestCacheClearDue(ctx, now, true))
	require.True(t, svc.requestCacheClearDue(ctx, now.Add(time.Hour), false))
	settings.getValueFn = func(string) (string, error) { return "", errors.New("读取失败") }
	require.False(t, svc.requestCacheClearDue(ctx, now, true))
}

// 跟随运维的旧计划不得在运维配置不可读时按部署默认值误清空。
func TestOpsCleanupRequestCacheSkipsUnreadableRetention(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	settings := newRuntimeSettingRepoStub()
	settings.values[SettingKeyOpsAdvancedSettings] = "{"
	settings.values[SettingKeyRequestDataCacheSettings] = `{"scheduled_clear_all":true}`
	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Ops.Cleanup.Enabled = true
	cfg.Ops.Cleanup.Schedule = "0 3 * * *"
	repo := &scheduledCacheRepo{}
	svc := NewOpsCleanupService(repo, db, nil, cfg, settings)
	svc.runScheduled(time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC))
	require.Empty(t, repo.kinds)
	require.Empty(t, repo.heartbeats)
	require.NoError(t, mock.ExpectationsWereMet())
}

// 全清失败禁止回退到 DELETE，且其他表仍应按计划清理。
func TestOpsCleanupScheduledRequestDataCacheErrors(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	repo := &scheduledCacheRepo{err: errors.New("表锁超时")}
	svc := &OpsCleanupService{db: db, opsRepo: repo}
	effective := config.OpsCleanupConfig{Enabled: true, ErrorLogRetentionDays: -1, SystemLogRetentionDays: 7, MinuteMetricsRetentionDays: 1, HourlyMetricsRetentionDays: -1}
	mock.ExpectExec("DELETE FROM ops_system_logs AS target").WillReturnResult(sqlmock.NewResult(0, 3))
	mock.ExpectExec("DELETE FROM ops_system_metrics AS target").WillReturnResult(sqlmock.NewResult(0, 7))
	counts, err := svc.runCleanupOnce(t.Context(), effective, true)
	require.EqualValues(t, 3, counts.systemLogs)
	require.EqualValues(t, 7, counts.systemMetrics)
	require.ErrorIs(t, err, repo.err)
	require.Equal(t, []string{""}, repo.kinds)
	require.False(t, counts.requestDetailsTruncated)
	require.NoError(t, mock.ExpectationsWereMet())
}
