//go:build integration

package repository

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/TokenFlux/TokenRouter/migrations"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

func TestOpsRequestCacheTruncateReclaimsSpace(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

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
	db, err := openSQLWithRetry(ctx, dsn+" search_path=pg_temp", 30*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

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
	write("normal", service.RequestDataCacheKindNormal, &future)
	write("error", service.RequestDataCacheKindError, &future)
	write("legacy", service.RequestDataCacheKindError, nil)

	// 估算行数不作为依据。检查实际行数和堆文件，排除仅执行 DELETE 的情况。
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
	require.Positive(t, size(3))
	_, err = repo.DeleteRequestDataCache(ctx, "")
	require.NoError(t, err)
	require.Zero(t, size(0))
	write("after", service.RequestDataCacheKindNormal, &future)
	require.Positive(t, size(1))
}
