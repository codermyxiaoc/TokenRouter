package main

import (
	"testing"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/TokenFlux/TokenRouter/internal/handler"
	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/stretchr/testify/require"
)

func TestProvideServiceBuildInfo(t *testing.T) {
	in := handler.BuildInfo{
		Version:   "v-test",
		BuildType: "release",
	}
	out := provideServiceBuildInfo(in)
	require.Equal(t, in.Version, out.Version)
	require.Equal(t, in.BuildType, out.BuildType)
}

func TestProvideCleanup_WithMinimalDependencies_NoPanic(t *testing.T) {
	cfg := &config.Config{}

	oauthSvc := service.NewOAuthService(nil, nil)
	openAIOAuthSvc := service.NewOpenAIOAuthService(nil, nil)
	geminiOAuthSvc := service.NewGeminiOAuthService(nil, nil, nil, nil, cfg)
	antigravityOAuthSvc := service.NewAntigravityOAuthService(nil)
	qoderOAuthSvc := service.NewQoderOAuthService(nil)

	tokenRefreshSvc := service.NewTokenRefreshService(
		nil,
		oauthSvc,
		openAIOAuthSvc,
		geminiOAuthSvc,
		antigravityOAuthSvc,
		nil,
		nil,
		cfg,
		nil,
		nil,
		nil,
	)
	accountExpirySvc := service.NewAccountExpiryService(nil, time.Second)
	proxyExpirySvc := service.NewProxyExpiryService(nil, time.Second)
	subscriptionExpirySvc := service.NewSubscriptionExpiryService(nil, time.Second)
	announcementExpirySvc := service.NewAnnouncementExpiryService(nil, time.Second)
	pricingSvc := service.NewPricingService(cfg, nil)
	emailQueueSvc := service.NewEmailQueueService(nil, 1)
	billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	idempotencyCleanupSvc := service.NewIdempotencyCleanupService(nil, cfg)
	schedulerSnapshotSvc := service.NewSchedulerSnapshotService(nil, nil, nil, nil, cfg)
	opsSystemLogSinkSvc := service.NewOpsSystemLogSink(nil)

	cleanup := provideCleanup(
		nil, // 测试不消费上游重置卡
		nil, // 本测试不启动审核队列
		nil, // entClient
		nil, // redis
		&service.OpsMetricsCollector{},
		&service.OpsAggregationService{},
		&service.OpsAlertEvaluatorService{},
		&service.OpsCleanupService{},
		&service.OpsScheduledReportService{},
		opsSystemLogSinkSvc,
		nil, // opsService
		nil, // opsIngressRejectAggregator
		nil, // apiKeyService
		nil, // authCacheInvalidationWorker
		schedulerSnapshotSvc,
		tokenRefreshSvc,
		accountExpirySvc,
		service.NewClaudeCodeVersionSyncService(nil, nil, nil, time.Second),
		proxyExpirySvc,
		subscriptionExpirySvc,
		announcementExpirySvc,
		&service.UsageCleanupService{},
		idempotencyCleanupSvc,
		service.NewGeminiCachedContentService(nil, nil, cfg), // 缓存恢复器未启动时也可安全关闭。
		&service.BatchImageCleanupService{},
		nil,                                     // batchImageWorker
		nil,                                     // creativeWorker
		nil,                                     // creativeCanvas
		service.NewImageTaskService(nil),        // 异步图片租约与补偿循环
		&service.VideoTaskService{},             // 独立视频恢复器允许幂等关闭
		service.NewLegacyVideoRuntime(nil, nil), // 旧视频恢复器未启动时也必须可安全关闭。
		nil,                                     // 待确认媒体资金维护器未启动。
		pricingSvc,
		emailQueueSvc,
		billingCacheSvc,
		&service.UsageRecordWorkerPool{},
		&service.SubscriptionService{},
		oauthSvc,
		openAIOAuthSvc,
		geminiOAuthSvc,
		antigravityOAuthSvc,
		qoderOAuthSvc,
		nil, // grokOAuth
		nil, // openAIGateway
		nil, // scheduledTestRunner
		nil, // groupAvailabilityProbeRunner
		nil, // backupSvc
		nil, // paymentOrderExpiry
		nil, // quotaFlusher
		nil, // tlsFingerprintCollector
		nil, // tlsFingerprintProfile
		nil, // tlsFingerprintRouter
		nil, // ollamaCloudUsage
		nil, // auditLog
		nil, // 国产供应商用量监控
		service.NewUpstreamBillingProbeService(nil, nil, nil), // 倍率探测生命周期也必须安全关闭。
		nil, // 工单后台任务
		service.NewIntelligenceService(nil, nil, nil, nil, nil, nil), // 未启动的检测工作者也可安全关闭
		service.NewChanshuiService(nil, nil, nil, nil),               // 掺水检测工作者未启动时也必须幂等关闭。
		nil, // 插件进程管理
	)

	require.NotPanics(t, func() {
		cleanup()
	})
}
