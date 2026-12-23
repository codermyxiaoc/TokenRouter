//go:build integration

package repository

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/TokenFlux/TokenRouter/migrations"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

func isolatedCleanupDB(t *testing.T, ctx context.Context, schema string) *sql.DB {
	t.Helper()
	// 不复用共享连接池。容器模式下测试框架不公开其连接串，单独启动测试实例。
	dsn := strings.TrimSpace(os.Getenv("TOKENROUTER_TEST_POSTGRES_DSN"))
	if dsn == "" || strings.TrimSpace(os.Getenv("TOKENROUTER_TEST_REDIS_ADDR")) == "" {
		container, err := tcpostgres.Run(ctx, selectDockerImage(ctx, postgresImageTag),
			tcpostgres.WithDatabase("cache_truncate_test"), tcpostgres.WithUsername("postgres"),
			tcpostgres.WithPassword("postgres"), tcpostgres.BasicWaitStrategies(), loopbackPortBinding("5432/tcp"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, container.Terminate(context.Background())) })
		dsn, err = container.ConnectionString(ctx, "sslmode=disable", "TimeZone=UTC")
		require.NoError(t, err)
	}
	// 每次建立连接只允许查找临时表，意外重连后也不会落到 public 下的同名表。
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		parsed, err := pq.ParseURL(preferIPv4Loopback(dsn))
		require.NoError(t, err)
		dsn = parsed
	}
	db, err := openSQLWithRetry(ctx, dsn+" search_path="+schema, 30*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	return db
}

func TestOpsRequestCacheTruncateReclaimsSpace(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	db := isolatedCleanupDB(t, ctx, "pg_temp")
	// 临时表使用与生产一致的快照列和独立序列，不复制公共表的数据或序列默认值。
	for _, migration := range []string{"278_add_ops_request_details.sql", "328_ops_request_details_cache_scope.sql"} {
		body, err := migrations.FS.ReadFile(migration)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, strings.Replace(string(body), "CREATE TABLE", "CREATE TEMP TABLE", 1))
		require.NoError(t, err)
	}
	var isolated bool
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT relnamespace = pg_my_temp_schema() AND relpersistence = 't'
		FROM pg_class WHERE oid = 'ops_request_details'::regclass`).Scan(&isolated))
	require.True(t, isolated)

	repo := NewOpsRepository(db)
	now := time.Now().UTC()
	future := now.Add(time.Hour)
	write := func(id, kind string, expires *time.Time) {
		t.Helper()
		require.NoError(t, repo.UpsertRequestPayloadDetail(ctx, &service.OpsRequestPayloadDetail{
			RequestID: id, Kind: kind, Method: "POST", Path: "/v1/responses",
			RequestBody: strings.Repeat("x", 1200), CreatedAt: now, CompletedAt: now, ExpiresAt: expires,
		}))
	}
	// 新快照没有分类过期时间，旧快照可能已到期、尚未到期或未指定过期时间。
	write("normal", service.RequestDataCacheKindNormal, nil)
	write("error", service.RequestDataCacheKindError, nil)
	past := now.Add(-time.Hour)
	write("expired", service.RequestDataCacheKindNormal, &past)
	write("future", service.RequestDataCacheKindError, &future)
	write("legacy", service.RequestDataCacheKindError, nil)

	// 统计过滤过期快照，整表清空覆盖所有行。显式刷新小表统计，确认估算取自当前临时表。
	stats, err := repo.CountRequestDataCache(ctx, now)
	require.NoError(t, err)
	require.Equal(t, &service.RequestDataCacheStats{Normal: 1, Error: 3}, stats)
	_, err = db.ExecContext(ctx, "ANALYZE pg_temp.ops_request_details")
	require.NoError(t, err)
	// 检查实际行数和堆文件，排除仅执行 DELETE 的情况。
	size := func(want int) int64 {
		t.Helper()
		var rows int
		var bytes int64
		require.NoError(t, db.QueryRowContext(ctx, `
			SELECT COUNT(*), pg_relation_size('pg_temp.ops_request_details')
			FROM pg_temp.ops_request_details`).Scan(&rows, &bytes))
		require.Equal(t, want, rows)
		return bytes
	}
	require.Positive(t, size(5))
	estimated, err := repo.DeleteRequestDataCache(ctx, "")
	require.NoError(t, err)
	require.Equal(t, int64(5), estimated)
	require.Zero(t, size(0))
	write("after", service.RequestDataCacheKindNormal, nil)
	require.Positive(t, size(1))
}

// 在独立模式模拟业务读锁。锁等待必须由数据库提前结束，失败后仍可在同一连接重试。
func TestRequestCacheAndUsageMigrationLockTimeouts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	schema := "locktest_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	db := isolatedCleanupDB(t, ctx, schema)
	_, err := db.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, err := db.Exec("DROP SCHEMA " + schema + " CASCADE"); require.NoError(t, err) })
	_, err = db.ExecContext(ctx, "CREATE TABLE ops_request_details (id bigint); CREATE TABLE usage_logs(id bigint); INSERT INTO ops_request_details VALUES (1)")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, atlasSchemaRevisionsTableDDL)
	require.NoError(t, err)
	const name = "334_usage_logs_upstream_response_model.sql"
	body, err := migrations.FS.ReadFile(name)
	require.NoError(t, err)
	scripts := fstest.MapFS{name: &fstest.MapFile{Data: body}}
	// 使用第二个独立连接，只锁该测试创建的两张空业务表。
	blocker := isolatedCleanupDB(t, ctx, schema)
	tx, err := blocker.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, "LOCK TABLE ops_request_details,usage_logs IN ACCESS SHARE MODE")
	require.NoError(t, err)
	var before, after string
	require.NoError(t, db.QueryRowContext(ctx, "SHOW lock_timeout").Scan(&before))
	repo := NewOpsRepository(db)
	_, err = repo.DeleteRequestDataCache(ctx, "")
	var pgErr *pq.Error
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "55P03", string(pgErr.Code))
	err = applyMigrationsFS(ctx, db, scripts)
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "55P03", string(pgErr.Code))
	require.NoError(t, tx.Rollback())
	var remaining int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM ops_request_details").Scan(&remaining))
	require.Equal(t, 1, remaining)
	_, err = repo.DeleteRequestDataCache(ctx, "")
	require.NoError(t, err)
	require.NoError(t, applyMigrationsFS(ctx, db, scripts))
	require.NoError(t, db.QueryRowContext(ctx, "SHOW lock_timeout").Scan(&after))
	require.Equal(t, before, after)
}
