package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/config"
	infraerrors "github.com/TokenFlux/TokenRouter/internal/pkg/errors"
	"github.com/google/uuid"
)

// VideoTaskService 在明确拒绝时有界换号，已有任务或受理未知时只查询和结算。
type VideoTaskService struct {
	repo         VideoTaskRepository
	upstream     VideoTaskTransport
	pricing      *ModelPricingResolver
	billing      UsageBillingRepository
	logs         UsageLogRepository
	accounts     AccountRepository
	rates        UserGroupRateRepository
	authCache    APIKeyAuthCacheInvalidator
	billingCache *BillingCacheService
	media        *MediaTaskService
	// references 为只收公网素材的协议发布参考图短期链接；为空时 data URL 按原样交给协议校验。
	references   videoReferencePublisher
	cfg          *config.Config
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	stop         sync.Once
	contentOnce  sync.Once
	contentHTTP  *http.Client
	contentSlots chan struct{}
	// deliveryProbe 在扣费前确认成品可取回；生产装配为真实探测，为空时沿用仅校验地址格式的旧行为。
	deliveryProbe func(context.Context, *VideoTaskRecord) error
}

func ProvideVideoTaskService(repo VideoTaskRepository, upstream *VideoUpstreamService, pricing *ModelPricingResolver,
	billing UsageBillingRepository, logs UsageLogRepository, accounts AccountRepository, rates UserGroupRateRepository,
	keys *APIKeyService, cache *BillingCacheService, media *MediaTaskService, cfg *config.Config, references *VideoReferenceService) *VideoTaskService {
	s := &VideoTaskService{repo: repo, upstream: upstream, pricing: pricing, billing: billing, logs: logs, accounts: accounts, rates: rates, authCache: keys, billingCache: cache, media: media, cfg: cfg}
	// 避免把空的具体指针装进非空接口。
	if references != nil {
		s.references = references
	}
	// 扣费前实际取回首字节，产物 404 或不可读时不扣费。
	s.deliveryProbe = s.probeVideoContent
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.wg.Add(1)
	go s.run(ctx)
	// 启动时先补齐预置模板，再把旧端点配置与被取代的厂商方案迁移为模型协议绑定；失败只记录日志，运行时仍可即时换算。
	go func() {
		backfillCtx, done := context.WithTimeout(ctx, 2*time.Minute)
		defer done()
		if upstream != nil {
			if _, err := EnsureVideoProtocolPresets(backfillCtx, upstream.profiles); err != nil {
				slog.Warn("video protocol preset seeding failed", "error", err)
			}
		}
		if _, err := BackfillVideoAccountProtocols(backfillCtx, accounts); err != nil {
			slog.Warn("video account protocol migration failed", "error", err)
		}
	}()
	return s
}

func (s *VideoTaskService) Stop() {
	s.stop.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
	})
	s.wg.Wait()
}

func (s *VideoTaskService) run(ctx context.Context) {
	defer s.wg.Done()
	timer := time.NewTicker(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			tasks, err := s.repo.ClaimReady(ctx, 8, 3*time.Minute)
			if err != nil {
				if ctx.Err() == nil {
					slog.Error("video task recovery scan failed", "error", err)
				}
				continue
			}
			var group sync.WaitGroup
			for _, task := range tasks {
				group.Add(1)
				go func(t *VideoTaskRecord) {
					defer group.Done()
					work, done := context.WithTimeout(ctx, 90*time.Second)
					defer done()
					s.advance(work, t)
				}(task)
			}
			group.Wait()
		}
	}
}

func videoPayloadHash(req VideoTaskSubmitRequest) string {
	sum := sha256.Sum256(append([]byte(req.InboundProtocol+"\x00"+req.NativePath+"\x00"+req.ModelPath+"\x00"), req.Body...))
	return hex.EncodeToString(sum[:])
}

func videoCredentialNumber(account *Account, name string) float64 {
	if account == nil {
		return 0
	}
	data, err := json.Marshal(account.Credentials[name])
	if err != nil {
		return 0
	}
	var number float64
	if json.Unmarshal(data, &number) != nil || math.IsNaN(number) || math.IsInf(number, 0) {
		return 0
	}
	return number
}

// ReplayIdempotent 只查询同一 Key 下已受理的幂等任务，不选号、不预扣、不访问上游。找到且正文一致时返回原任务响应；
// 正文或归属不一致返回冲突；没有记录时 found=false，由调用方继续正常创建。余额已用尽时，同一请求的重放
// 也能取回原任务，而不是被创建前的余额检查拒绝。
// @project-doc docs/domains/video_tasks.md#video_idempotent_replay
func (s *VideoTaskService) ReplayIdempotent(ctx context.Context, key *APIKey, req VideoTaskSubmitRequest) (*VideoTaskResponse, bool, error) {
	if key == nil || key.User == nil || key.Group == nil || key.Group.Platform != PlatformVideo || (s.cfg != nil && s.cfg.RunMode == config.RunModeSimple) || len(req.IdempotencyKey) > 128 {
		return nil, false, nil
	}
	return s.replayIdempotent(ctx, key, req, videoPayloadHash(req))
}

func (s *VideoTaskService) replayIdempotent(ctx context.Context, key *APIKey, req VideoTaskSubmitRequest, hash string) (*VideoTaskResponse, bool, error) {
	if req.IdempotencyKey == "" {
		return nil, false, nil
	}
	old, err := s.repo.FindIdempotent(ctx, key.ID, req.IdempotencyKey)
	if errors.Is(err, ErrVideoTaskNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if old.PayloadHash != hash || old.UserID != usageActorUserID(key, key.User) {
		return nil, false, ErrVideoTaskConflict
	}
	if !videoStoredResponseMatchesTask(old) {
		return nil, false, errVideoTaskResponseMismatch
	}
	return videoCreateProtocolResponse(old, req), true, nil
}

func (s *VideoTaskService) Submit(ctx context.Context, key *APIKey, req VideoTaskSubmitRequest) (*VideoTaskResponse, error) {
	if key == nil || key.User == nil || key.Group == nil || key.Group.Platform != PlatformVideo {
		return nil, ErrVideoTaskNotFound
	}
	if s.cfg != nil && s.cfg.RunMode == config.RunModeSimple {
		return nil, ErrVideoTaskMode
	}
	if len(req.IdempotencyKey) > 128 {
		return nil, ErrVideoTaskConflict
	}
	hash := videoPayloadHash(req)
	// 统一入口直接提交 Base64 参考图时，若选中的协议只收公网素材，按画布同样的方式把调用者自己上传的图片
	// 发布为短期访问链接；只处理 data URL，公网 URL 原样转发。链接不参与幂等摘要。
	if req.Canonical != nil && req.canvasPrepareReferences == nil && s.references != nil {
		req.canvasPrepareReferences = newCreativeVideoReferencePreparer(s.references, usageActorUserID(key, key.User))
	}
	if replay, found, err := s.replayIdempotent(ctx, key, req, hash); err != nil || found {
		return replay, err
	}
	var task *VideoTaskRecord
	var selection *VideoUpstreamSelection
	var created bool
	var err error
	// 仅在创建本地任务被账号待处理上限拒绝时重选；预留或付费 POST 开始后绝不重提。
	for {
		task, selection, created, err = s.prepareTask(ctx, key, req, hash)
		if !errors.Is(err, ErrVideoTaskBusy) || selection == nil || selection.Account == nil {
			break
		}
		if req.ExcludedAccountIDs == nil {
			req.ExcludedAccountIDs = make(map[int64]struct{})
		}
		if _, alreadyExcluded := req.ExcludedAccountIDs[selection.Account.ID]; alreadyExcluded {
			break
		}
		req.ExcludedAccountIDs[selection.Account.ID] = struct{}{}
	}
	if err != nil {
		return nil, err
	}
	if !created {
		if task.PayloadHash != hash || task.UserID != usageActorUserID(key, key.User) {
			return nil, ErrVideoTaskConflict
		}
		if !videoStoredResponseMatchesTask(task) {
			return nil, errVideoTaskResponseMismatch
		}
		return videoCreateProtocolResponse(task, req), nil
	}
	return s.submitPreparedTask(ctx, key, req, task, selection)
}

// prepareTask 保存前只做选号和价格校验；失败和幂等命中都会立即释放账号槽。
func (s *VideoTaskService) prepareTask(ctx context.Context, key *APIKey, req VideoTaskSubmitRequest, hash string) (*VideoTaskRecord, *VideoUpstreamSelection, bool, error) {
	selection, err := s.upstream.SelectAccount(ctx, key, req)
	if err != nil {
		return nil, nil, false, err
	}
	keepSlot := false
	defer func() {
		if !keepSlot && selection.Release != nil {
			selection.Release()
		}
	}()
	if err := req.Moderation.checkAccount(ctx, selection.Account.ID); err != nil {
		return nil, selection, false, err
	}
	quote, err := s.pricing.QuoteVideo(ctx, VideoPriceInput{Group: key.Group, Model: selection.BillingModel, Resolution: selection.Metadata.Resolution,
		HasReferenceVideo: selection.Metadata.HasReferenceVideo, ReferenceImageCount: selection.Metadata.ReferenceImageCount, RateMultiplier: 1})
	if err != nil {
		return nil, selection, false, ErrVideoTaskPricing.WithCause(err)
	}
	seconds := selection.Metadata.DurationSeconds
	var tokens *int64
	deferredBilling := false
	tokenPrepay := quote.Mode == BillingModeVideoToken && quote.TokenPrepay != nil
	if quote.Mode == BillingMode("video_token") {
		value := int64(0)
		// 新任务只按模型预扣开关建账，遗留账号 Token 上限不再参与；旧任务继续读取自身快照。
		deferredBilling = !tokenPrepay
		tokens = &value
	}
	if (quote.Mode == BillingModeVideo || tokenPrepay) && seconds <= 0 {
		seconds = videoCredentialNumber(selection.Account, "video_max_duration_seconds")
		if seconds <= 0 {
			return nil, selection, false, ErrVideoTaskBudget
		}
	}
	estimate, err := quote.Calculate(seconds, tokens)
	if err != nil {
		return nil, selection, false, err
	}
	// 未开启预扣时仍按零预留模式建账，图片固定费随最终视频费用在同一事务结算。
	fixedImageCost := estimate.ImageInputCost
	if deferredBilling {
		estimate = &CostBreakdown{}
	}
	prepaySeconds := 0.0
	if tokenPrepay {
		if quote.TokenPrepay.PricePerSecond == nil || seconds <= 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
			return nil, selection, false, ErrVideoTaskBudget
		}
		// 预扣秒价是独立固定金额，不能叠乘渠道、分组、套餐或余额倍率。
		prepaySeconds = seconds
		estimate.OutputCost = seconds * *quote.TokenPrepay.PricePerSecond
		if estimate.OutputCost < 0 || math.IsNaN(estimate.OutputCost) || math.IsInf(estimate.OutputCost, 0) {
			return nil, selection, false, ErrVideoTaskBudget
		}
	}
	now := time.Now().UTC()
	t := &VideoTaskRecord{ID: "vid_" + strings.ReplaceAll(uuid.NewString(), "-", ""), UserID: usageActorUserID(key, key.User), APIKeyID: key.ID, GroupID: key.Group.ID, AccountID: selection.Account.ID,
		IdempotencyKey: req.IdempotencyKey, PayloadHash: hash, Status: "prepared", BillingStatus: "pending", Target: selection.Target, Metadata: selection.Metadata,
		RequestedModel: selection.RequestedModel, InternalModel: selection.InternalModel, Native: req.Native, InboundPath: req.NativePath, Quote: quote,
		CreatedAt: now, NextPollAt: now.Add(videoTaskPollDelay(selection.Target, 15*time.Second)), LeaseToken: uuid.NewString(), LeaseUntil: now.Add(s.videoSubmissionLease()), AccountRateMultiplier: selection.Account.BillingRateMultiplier()}
	if t.InboundPath == "" {
		t.InboundPath = "/v1/video/generations"
		if req.InboundProtocol == string(VideoEndpointOpenAIVideos) {
			t.InboundPath = "/v1/videos"
		}
	}
	if t.RequestedModel == "" {
		t.RequestedModel = selection.InternalModel
	}
	subRate, balanceRate := key.Group.RateMultiplier, key.Group.RateMultiplier
	if s.rates != nil {
		rate, e := s.rates.GetByUserAndGroup(ctx, key.User.ID, key.Group.ID)
		if e != nil {
			return nil, selection, false, e
		}
		if rate != nil {
			balanceRate = *rate
		}
	}
	if key.Group.VideoRateIndependent {
		subRate, balanceRate = key.Group.VideoRateMultiplier, key.Group.VideoRateMultiplier
	}
	t.Hold = BatchImageBalanceHoldCommand{RequestID: "video_hold:" + t.ID, APIKeyID: key.ID, UserID: key.User.ID, ActorUserID: t.UserID, TeamID: key.TeamID, GroupID: &t.GroupID,
		APIKeyBillingMode: APIKeyEffectiveBillingMode(key), PreferredSubscriptionID: key.PreferredSubscriptionID, BatchID: t.ID, PricingSnapshotVersion: 3,
		BaseAmountUSD: estimate.OutputCost, VideoFixedAmountUSD: fixedImageCost, SubscriptionRateMultiplier: subRate, SubscriptionRateMultiplierScale: 1, BalanceRateMultiplier: balanceRate,
		SettlementRateScale: 1, DisablePlanGroupRateMultiplier: key.Group.VideoRateIndependent && !key.Group.VideoSubscriptionRatePriority, ReservedAt: now, RequestPayloadHash: hash, VideoEntity: true, VideoAccountID: t.AccountID, VideoLeaseToken: t.LeaseToken,
		VideoDeferredBilling: deferredBilling, VideoTokenPrepay: tokenPrepay, VideoPrepayDurationSeconds: prepaySeconds}
	maxPending := int(videoCredentialNumber(selection.Account, "video_max_pending_tasks"))
	if maxPending <= 0 {
		maxPending = 10
	}
	existing, created, err := s.repo.Create(ctx, t, maxPending)
	if err != nil {
		return nil, selection, false, err
	}
	keepSlot = created
	return existing, selection, created, nil
}

// submitPreparedTask 保留唯一预算合同，仅在明确拒绝且没有任务 ID 时迁移账号。
func (s *VideoTaskService) submitPreparedTask(ctx context.Context, key *APIKey, req VideoTaskSubmitRequest, t *VideoTaskRecord, selection *VideoUpstreamSelection) (*VideoTaskResponse, error) {
	release := selection.Release
	releaseSelection := func() {
		if release != nil {
			release()
			release = nil
		}
	}
	defer releaseSelection()
	if _, err := s.billing.ReserveBatchImageBalance(ctx, &t.Hold); err != nil {
		// 提交事务的网络错误可能发生在成功之后；先重读账务状态，不能直接宣称已释放。
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer done()
		if fresh, readErr := s.repo.Get(cleanup, t.ID); readErr == nil && fresh.LeaseToken == t.LeaseToken {
			t = fresh
			t.Status = "failed"
			t.ErrorMessage = "视频预算预留失败"
			if t.BillingStatus == "pending" {
				t.BillingStatus = "released"
			}
			if s.repo.Save(cleanup, t, false) == nil {
				s.finish(cleanup, t)
			}
			_ = s.repo.Save(cleanup, t, true)
		}
		return nil, err
	}
	s.invalidate(ctx, t)
	ownedToken := t.LeaseToken
	var err error
	t, err = s.repo.Get(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	// 预留较慢时恢复器可能已经接管；原请求不能借用新租约继续发起生成。
	if t.LeaseToken != ownedToken {
		return nil, ErrVideoTaskConflict
	}
	started := time.Now().UTC()
	deadline := started.Add(s.videoCreateTimeout())
	t.Status = "submitting"
	t.SubmissionStartedAt, t.SubmissionDeadlineAt = &started, &deadline
	t.LeaseUntil = started.Add(s.videoSubmissionLease())
	if err = s.repo.Save(ctx, t, false); err != nil {
		return nil, err
	}
	// 客户端断连不能中断已经开始的上游受理与归属保存，所有操作仍有独立截止时间。
	work, done := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer done()
	maxSwitches := 3
	if s.cfg != nil && s.cfg.Gateway.MaxAccountSwitches > 0 {
		maxSwitches = min(s.cfg.Gateway.MaxAccountSwitches, 10)
	}
	var response *VideoUpstreamResponse
	// 首次提交及换号都在实际发送前检查取消；独立清理预算不受客户端或创建总预算中断影响。
	stopUnsubmittedAttempt := func() (*VideoTaskResponse, error) {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		t.Status = "failed"
		t.ErrorMessage = "视频提交前执行中断"
		now := time.Now().UTC()
		t.CompletedAt = &now
		if s.repo.Save(cleanup, t, false) == nil {
			s.finish(cleanup, t)
		}
		_ = s.repo.Save(cleanup, t, true)
		// 首次尝试还没有上游响应，返回原中断原因；换号仍保留上一次明确拒绝的响应。
		if response == nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, work.Err()
		}
		return &VideoTaskResponse{StatusCode: response.StatusCode, Header: response.Header, Body: response.Body, LocalTaskID: t.ID}, nil
	}
	for switches := 0; ; switches++ {
		// 写入 submitting 也可能等待数据库；首次或重试 POST 都不能忽略期间发生的取消。
		if ctx.Err() != nil || work.Err() != nil {
			return stopUnsubmittedAttempt()
		}
		var callErr error
		response, callErr = s.upstream.Submit(work, selection)
		if callErr != nil {
			t.Status = "submission_unknown"
			t.ErrorMessage = "上游受理结果未确认，请勿重新提交"
			t.BillingStatus = "reconciliation"
			t.SubmissionFailureKind = videoSubmissionFailureKind(callErr)
			unknownSince := time.Now().UTC()
			t.SubmissionUnknownSince = &unknownSince
			t.NextPollAt = time.Now().Add(time.Hour)
			if t.SubmissionFailureKind == "timeout" {
				t.NextPollAt = unknownSince.Add(videoUnknownSubmissionGrace)
			}
			// 替代传输即使同时返回错误，也不能丢掉已得到的响应证据后进入无 ID 自动退款。
			if response != nil {
				t.SubmissionFailureKind = "response"
				t.RawResponse, t.CreateResponse = append([]byte(nil), response.Body...), append([]byte(nil), response.Body...)
				t.ResponseStatus, t.CreateResponseStatus = response.StatusCode, response.StatusCode
				if !VideoProtocolResponseHasConflictingTaskIDs(t.Target, response.Body) && videoProtocolUpstreamResponseMatchesTask(t.Target, response, response.TaskID) {
					t.UpstreamTaskID = response.TaskID
					if t.UpstreamTaskID != "" {
						t.NextPollAt = time.Now().Add(15 * time.Second)
					}
				}
			}
			s.saveVideoUnknownSubmission(ctx, t)
			result := videoProtocolResponse(t, req.InboundProtocol, false)
			result.StatusCode = http.StatusBadGateway
			return result, nil
		}
		s.applySubmissionResponse(t, response)
		if err = s.saveVideoTaskState(ctx, t, false); err != nil {
			return &VideoTaskResponse{StatusCode: http.StatusServiceUnavailable, LocalTaskID: t.ID, Body: []byte(fmt.Sprintf(`{"error":{"code":"video_task_storage_unavailable","message":"任务可能已受理，请勿重新提交","task_id":%q,"upstream_task_id":%q}}`, t.ID, t.UpstreamTaskID))}, nil
		}
		if !videoStoredResponseMatchesTask(t) {
			// 首次原生创建也不能绕过投影门禁直接回传冲突包，预算留给人工核对。
			t.NextPollAt = time.Now().Add(time.Hour)
			s.saveVideoUnknownSubmission(ctx, t)
			return videoTaskMismatchResponse(t), nil
		}
		if switches >= maxSwitches || ctx.Err() != nil || work.Err() != nil || !VideoTaskCanRetrySubmission(t) {
			break
		}
		releaseSelection()
		nextTask, nextSelection, retryErr := s.nextRejectedVideoAccount(work, key, &req, t)
		if retryErr != nil && infraerrors.Reason(retryErr) == "content_policy_violation" {
			// 上个账号已明确拒绝，尚未迁移归属。按该次拒绝释放原预扣，不能把本地策略错误当成存储故障。
			s.finish(ctx, t)
			_ = s.saveVideoTaskState(ctx, t, true)
			return nil, retryErr
		}
		if retryErr != nil {
			// 仓储提交结果未知时不发送下一次 POST，持久租约恢复会释放尚未发送的 prepared 任务。
			return &VideoTaskResponse{StatusCode: http.StatusServiceUnavailable, LocalTaskID: t.ID, Body: []byte(fmt.Sprintf(`{"error":{"code":"video_task_storage_unavailable","message":"任务正在恢复，请查询原任务，不要重新提交","task_id":%q}}`, t.ID))}, nil
		}
		if nextSelection == nil {
			break
		}
		t, selection, release = nextTask, nextSelection, nextSelection.Release
		// 选账号及容量迁移使用独立上下文收尾，但不能据此忽略期间发生的客户端取消。
		if ctx.Err() != nil || work.Err() != nil {
			return stopUnsubmittedAttempt()
		}
		t.Status = "submitting"
		attemptStarted := time.Now().UTC()
		t.SubmissionStartedAt, t.SubmissionDeadlineAt = &attemptStarted, &deadline
		t.SubmissionUnknownSince, t.SubmissionFailureKind = nil, ""
		t.LeaseUntil = deadline.Add(30 * time.Second)
		if err = s.repo.Save(work, t, false); err != nil {
			return &VideoTaskResponse{StatusCode: http.StatusServiceUnavailable, LocalTaskID: t.ID, Body: []byte(fmt.Sprintf(`{"error":{"code":"video_task_storage_unavailable","message":"任务正在恢复，请查询原任务，不要重新提交","task_id":%q}}`, t.ID))}, nil
		}
	}
	s.finish(ctx, t)
	t.NextPollAt = time.Now().Add(videoTaskPollDelay(t.Target, 15*time.Second))
	_ = s.saveVideoTaskState(ctx, t, true)
	if req.Native || response.StatusCode < 200 || response.StatusCode >= 300 {
		return &VideoTaskResponse{StatusCode: response.StatusCode, Header: response.Header, Body: response.Body, LocalTaskID: t.ID}, nil
	}
	return videoProtocolResponse(t, req.InboundProtocol, false), nil
}

// applySubmissionResponse 只处理创建响应，不能用查询失败触发退款。
// 创建错误无任务 ID 最终仍释放预算；只有有明确拒绝证据的响应允许在释放前有界换号。
func (s *VideoTaskService) applySubmissionResponse(t *VideoTaskRecord, response *VideoUpstreamResponse) {
	// 已取得完整响应的未知受理不得混入纯传输超时的十五分钟退款范围。
	t.SubmissionFailureKind = "response"
	t.ResponseStatus = response.StatusCode
	t.RawResponse = append([]byte(nil), response.Body...)
	t.CreateResponse = append([]byte(nil), response.Body...)
	t.CreateResponseStatus = response.StatusCode
	if VideoProtocolResponseHasConflictingTaskIDs(t.Target, response.Body) {
		// 多个矛盾的受理 ID 不能被当作无 ID 的错误退款，也不能任选一个任务自动结算。
		t.UpstreamTaskID = ""
		t.Status = "submission_unknown"
		t.BillingStatus = "reconciliation"
		t.ErrorMessage = "上游创建响应任务归属冲突，需要核对"
		return
	}
	if response.TaskID != "" {
		// 错误响应也可能携带已经受理的任务，必须保留其归属供原账号继续查询。
		t.UpstreamTaskID = response.TaskID
		if t.Target.Version == videoTargetVersionProfile && len(t.Target.TaskRefs) == 0 && len(response.TaskRefs) > 0 {
			// 模板声明的查询上下文只在首次受理时写入，之后不随重放或查询改变。
			t.Target.TaskRefs = response.TaskRefs
		}
	}
	if t.Target.Endpoint == VideoEndpointMiniMax && t.UpstreamTaskID == "" && videoMiniMaxHasUnusableTaskID(response.Body) {
		// 存在异常类型的受理字段时，错误状态也不能证明未生成；保留预算核对且不自动重提。
		t.Status = "submission_unknown"
		t.BillingStatus = "reconciliation"
		t.ErrorMessage = "上游创建响应任务 ID 类型异常，需要核对"
		return
	}
	if !videoProtocolUpstreamResponseMatchesTask(t.Target, response, t.UpstreamTaskID) {
		// 替代传输返回的结构化 ID 与原包冲突时保留归属证据，但不得停在提交中或自动结算。
		t.Status = "submission_unknown"
		t.BillingStatus = "reconciliation"
		t.ErrorMessage = "上游创建响应任务归属冲突，需要核对"
		return
	}
	if response.Status == "failed" || response.Status == "cancelled" {
		s.applyObservation(t, response)
		return
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if response.StatusCode >= 400 && response.StatusCode <= 599 && t.UpstreamTaskID == "" {
			failed := *response
			failed.Status = "failed"
			s.applyObservation(t, &failed)
			t.ErrorMessage = "上游创建请求返回错误且未提供任务 ID"
			return
		}
		t.Status = "submission_unknown"
		t.BillingStatus = "reconciliation"
		t.ErrorMessage = "上游创建响应异常，需要核对任务状态"
		return
	}
	if t.UpstreamTaskID == "" {
		t.Status = "submission_unknown"
		t.BillingStatus = "reconciliation"
		t.ErrorMessage = "上游响应缺少任务 ID，请勿重新提交"
		return
	}
	s.applyObservation(t, response)
}

// recoverSubmissionResponse 按保存的创建包修复旧版误留预算；绝不使用后续查询的错误响应。
func (s *VideoTaskService) recoverSubmissionResponse(ctx context.Context, t *VideoTaskRecord) bool {
	if t.UpstreamTaskID != "" || (t.Status != "submission_unknown" && t.Status != "submitting") || t.CreateResponseStatus == 0 {
		return false
	}
	response, err := ExtractVideoProtocolResponse(t.Target, t.CreateResponseStatus, t.CreateResponse, "")
	if err != nil {
		// 不支持的历史协议或错误归属不能用当前账号配置重新解释，更不能据此退款。
		return false
	}
	response.StatusCode, response.Body = t.CreateResponseStatus, t.CreateResponse
	if response.TaskID == "" && response.Status != "failed" && response.Status != "cancelled" &&
		(response.StatusCode < 400 || response.StatusCode > 599) {
		return false
	}
	s.applySubmissionResponse(t, response)
	if err := s.repo.Save(ctx, t, false); err != nil {
		// 终态持久化成功之后才能调用资金事务；失败由下一次持有租约的恢复器重试。
		return true
	}
	if t.Status == "failed" || t.Status == "cancelled" {
		s.finish(ctx, t)
		return true
	}
	return false
}

// 结构化观测与原包都必须通过冻结协议的归属检查。
func videoProtocolUpstreamResponseMatchesTask(target VideoUpstreamTarget, response *VideoUpstreamResponse, taskID string) bool {
	return response != nil && (taskID == "" || response.TaskID == "" || response.TaskID == taskID) &&
		VideoProtocolResponseMatchesTask(target, response.Body, taskID)
}

// 已保存的响应也需要校验；升级前错误保存的原包不能通过无租约查询、幂等重放或预览再次泄漏。
func videoStoredResponseMatchesTask(t *VideoTaskRecord) bool {
	return t != nil && !VideoProtocolResponseHasConflictingTaskIDs(t.Target, t.RawResponse) &&
		!VideoProtocolResponseHasConflictingTaskIDs(t.Target, t.CreateResponse) &&
		VideoProtocolResponseMatchesTask(t.Target, t.RawResponse, t.UpstreamTaskID) &&
		VideoProtocolResponseMatchesTask(t.Target, t.CreateResponse, t.UpstreamTaskID)
}

// 响应投影的最后一道防线只返回固定错误，不回传供应商正文、产物或费用元数据。
func videoTaskMismatchResponse(t *VideoTaskRecord) *VideoTaskResponse {
	return &VideoTaskResponse{StatusCode: http.StatusBadGateway, LocalTaskID: t.ID,
		Body: []byte(`{"error":{"code":"VIDEO_TASK_RESPONSE_MISMATCH","message":"Upstream video task response does not match the requested task"}}`)}
}

// 幂等提交重放原创建响应，避免原生轮询包被误当成创建包。
func videoCreateResponse(t *VideoTaskRecord, native bool) *VideoTaskResponse {
	if !videoStoredResponseMatchesTask(t) {
		return videoTaskMismatchResponse(t)
	}
	if native && len(t.CreateResponse) > 0 {
		return &VideoTaskResponse{StatusCode: t.CreateResponseStatus, Body: t.CreateResponse, LocalTaskID: t.ID}
	}
	return videoTaskResponse(t, native)
}

func videoTaskResponse(t *VideoTaskRecord, native bool) *VideoTaskResponse {
	if !videoStoredResponseMatchesTask(t) {
		return videoTaskMismatchResponse(t)
	}
	if native && len(t.RawResponse) > 0 {
		return &VideoTaskResponse{StatusCode: t.ResponseStatus, Body: t.RawResponse, LocalTaskID: t.ID}
	}
	status := t.Status
	if status == "prepared" || status == "submitting" {
		status = "pending"
	}
	if status == "submission_unknown" {
		status = "unknown"
	}
	data := []map[string]string{}
	// 成品地址只在结算后返回；待核对或已释放的任务不能让用户绕过计费取得视频。
	if t.Status == "completed" && t.BillingStatus == "settled" && safeMediaPreviewURL(t.VideoURL) {
		data = append(data, map[string]string{"url": t.VideoURL})
	}
	value := map[string]any{"id": t.ID, "task_id": t.ID, "object": "video.generation", "model": t.RequestedModel, "status": status, "billing_status": t.BillingStatus, "data": data, "created": t.CreatedAt.Unix()}
	if t.ErrorMessage != "" {
		value["message"] = t.ErrorMessage
	}
	if t.Metadata.Tokens != nil {
		value["usage"] = map[string]any{"completion_tokens": *t.Metadata.Tokens}
	}
	body, _ := json.Marshal(value)
	return &VideoTaskResponse{StatusCode: http.StatusOK, Body: body, LocalTaskID: t.ID}
}

func (s *VideoTaskService) Query(ctx context.Context, key *APIKey, id, protocol string) (*VideoTaskResponse, error) {
	if key == nil {
		return nil, ErrVideoTaskNotFound
	}
	t, err := s.repo.Find(ctx, key.ID, usageActorUserID(key, key.User), id, protocol)
	if err != nil {
		return nil, err
	}
	if !videoStoredResponseMatchesTask(t) {
		return nil, errVideoTaskResponseMismatch
	}
	if t.NextPollAt.Before(time.Now()) && !t.EffectsDone {
		claimed, e := s.repo.Claim(ctx, t.ID, 3*time.Minute)
		if e == nil {
			work, done := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
			s.advance(work, claimed)
			done()
			if updated, e := s.repo.Get(ctx, t.ID); e == nil {
				t = updated
			}
		}
	}
	if !videoStoredResponseMatchesTask(t) {
		return nil, errVideoTaskResponseMismatch
	}
	return videoProtocolResponse(t, protocol, videoNativeProtocol(protocol)), nil
}

func (s *VideoTaskService) Cancel(ctx context.Context, key *APIKey, id, protocol string) (*VideoTaskResponse, error) {
	if key == nil {
		return nil, ErrVideoTaskNotFound
	}
	t, err := s.repo.Find(ctx, key.ID, usageActorUserID(key, key.User), id, protocol)
	if err != nil {
		return nil, err
	}
	if !videoStoredResponseMatchesTask(t) {
		return nil, errVideoTaskResponseMismatch
	}
	if t.Status == "completed" || t.Status == "failed" || t.Status == "cancelled" {
		return nil, ErrVideoTaskConflict
	}
	t, err = s.repo.Claim(ctx, t.ID, 3*time.Minute)
	if err != nil {
		return nil, ErrVideoTaskConflict
	}
	defer func() {
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer done()
		_ = s.repo.Save(cleanup, t, true)
	}()
	if !videoStoredResponseMatchesTask(t) {
		return nil, errVideoTaskResponseMismatch
	}
	// Find 与 Claim 之间可能已有恢复器完成任务，领取租约后必须再次核对终态。
	if t.Status == "completed" || t.Status == "failed" || t.Status == "cancelled" || t.Status == "expired" {
		return nil, ErrVideoTaskConflict
	}
	if t.UpstreamTaskID == "" {
		return nil, ErrVideoTaskConflict
	}
	account, err := s.accounts.GetByID(ctx, t.AccountID)
	if err != nil {
		return nil, err
	}
	response, err := s.upstream.Cancel(ctx, account, t.Target, t.UpstreamTaskID)
	if err != nil {
		return nil, err
	}
	if !videoProtocolUpstreamResponseMatchesTask(t.Target, response, t.UpstreamTaskID) {
		return nil, errVideoTaskResponseMismatch
	}
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		s.applyObservation(t, response)
		if err = s.repo.Save(ctx, t, false); err != nil {
			return nil, err
		}
		s.finish(ctx, t)
	}
	if videoNativeProtocol(protocol) {
		return &VideoTaskResponse{StatusCode: response.StatusCode, Header: response.Header, Body: response.Body, LocalTaskID: t.ID}, nil
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return &VideoTaskResponse{StatusCode: response.StatusCode, Body: response.Body, LocalTaskID: t.ID}, nil
	}
	return videoTaskResponse(t, false), nil
}

// Yezonghui 文档建议分钟级查询；只调整该冻结方案，不改变现有模型和错误退避上限。
func videoTaskPollDelay(target VideoUpstreamTarget, fallback time.Duration) time.Duration {
	if target.Version == videoTargetVersionProfile {
		// 模板声明的查询间隔只作为下限，错误退避仍可更长。
		if spec, err := videoProfileSpecFromTarget(target); err == nil && spec.Poll.IntervalSeconds > 0 {
			if interval := time.Duration(spec.Poll.IntervalSeconds) * time.Second; fallback < interval {
				return interval
			}
		}
		return fallback
	}
	adapter, err := VideoTargetProtocolAdapter(target)
	if err == nil && adapter == VideoProtocolAdapterYezonghui && fallback < time.Minute {
		return time.Minute
	}
	return fallback
}

func (s *VideoTaskService) advance(ctx context.Context, t *VideoTaskRecord) {
	defer func() {
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer done()
		if err := s.repo.Save(cleanup, t, true); err != nil {
			slog.Error("video task state save failed", "task_id", t.ID, "error", err)
		}
	}()
	t.NextPollAt = time.Now().Add(videoTaskPollDelay(t.Target, 30*time.Second))
	if !videoStoredResponseMatchesTask(t) {
		// 不追溯修改历史费用，已知不匹配的旧观测也不能继续结算或生成列表投影。
		t.ErrorMessage = "上游任务响应归属不匹配，需要核对"
		t.NextPollAt = time.Now().Add(time.Hour)
		return
	}
	if t.BillingStatus == "settled" || t.BillingStatus == "released" {
		s.finish(ctx, t)
		return
	}
	if t.Status == "prepared" {
		t.Status = "failed"
		t.ErrorMessage = "视频提交前执行中断"
		if t.BillingStatus == "pending" {
			t.BillingStatus = "released"
		}
		if s.repo.Save(ctx, t, false) == nil {
			s.finish(ctx, t)
		}
		return
	}
	if t.Status == "failed" || t.Status == "cancelled" {
		s.finish(ctx, t)
		return
	}
	if t.Status == "expired" {
		// 上游过期即用户拿不到成品，不再转人工核对，直接失败释放预扣。
		s.releaseUndeliveredVideo(ctx, t, "上游任务已过期，未交付成品，预扣已释放")
		return
	}
	if s.recoverSubmissionResponse(ctx, t) {
		return
	}
	if s.recoverUnknownVideoSubmission(ctx, t, time.Now().UTC()) {
		return
	}
	if t.UpstreamTaskID == "" {
		deadline := s.videoUnknownSubmissionDeadline(t)
		if time.Now().Before(deadline) {
			t.Status = "submission_unknown"
			t.BillingStatus = "reconciliation"
			if t.ErrorMessage == "" {
				t.ErrorMessage = "受理结果未知，等待核对期限后释放预留，请勿重新提交"
			}
			t.NextPollAt = deadline
			_ = s.observe(ctx, t)
			return
		}
		// 期限内始终没有可查询的任务 ID，用户不可能拿到成品；平台承担可能的上游成本。
		s.releaseUndeliveredVideo(ctx, t, "受理结果始终无法确认且未取得任务 ID，未交付成品，预扣已释放")
		return
	}
	// 上次取回探测失败时不能走免查询快速结算，需重新查询以取得可能更新的成品地址。
	if t.Status == "completed" && videoTaskDeliverable(t) && t.ErrorMessage != videoContentProbePendingMessage && !t.PricingMismatch && (t.Metadata.Tokens != nil || t.Quote.Mode == BillingModeVideo || t.Quote.Mode == BillingModeVideoPerRequest || t.Quote.UnitPrice == 0) {
		s.finish(ctx, t)
		return
	}
	account, err := s.accounts.GetByID(ctx, t.AccountID)
	if err != nil {
		// 原账号被删除或长期不可读时同样不能绕过持久期限：未完成任务到期释放，已完成任务交给结算裁决。
		if t.Status != "completed" && !time.Now().Before(s.videoProcessingDeadline(t)) {
			s.releaseUndeliveredVideo(ctx, t, "任务账号长期不可用，未交付成品，预扣已释放")
			return
		}
		if t.Status == "completed" && !time.Now().Before(s.videoDeliveryDeadline(t)) {
			s.finish(ctx, t)
			return
		}
		t.ErrorMessage = "任务账号暂不可读取"
		t.NextPollAt = time.Now().Add(videoTaskPollDelay(t.Target, time.Duration(min(300, 15+t.PollAttempts*5))*time.Second))
		_ = s.observe(ctx, t)
		return
	}
	response, err := s.upstream.Poll(ctx, account, t.Target, t.UpstreamTaskID)
	t.PollAttempts++
	if err != nil || !videoProtocolUpstreamResponseMatchesTask(t.Target, response, t.UpstreamTaskID) || response.StatusCode < 200 || response.StatusCode >= 300 {
		if !time.Now().Before(s.videoProcessingDeadline(t)) && t.Status != "completed" {
			// 查询长期不可用且已超过最长处理时间，用户拿不到成品，失败释放而非无限等待。
			s.releaseUndeliveredVideo(ctx, t, "上游任务长时间无法查询或未完成，未交付成品，预扣已释放")
			return
		}
		if t.Status == "completed" && !time.Now().Before(s.videoDeliveryDeadline(t)) {
			// 已完成但缺产物或可靠用量、且查询持续失败：不能无限轮询冻结。交给结算统一裁决——
			// 成品可取回且用量可靠则结算，否则按未交付释放预扣。
			s.finish(ctx, t)
			return
		}
		// HTTP查询失败不代表视频生成失败，更不能触发退款或重新生成。
		t.ErrorMessage = "上游任务状态查询暂不可用"
		t.NextPollAt = time.Now().Add(videoTaskPollDelay(t.Target, time.Duration(min(300, 15+t.PollAttempts*5))*time.Second))
		_ = s.observe(ctx, t)
		return
	}
	s.applyObservation(t, response)
	if (t.Status == "queued" || t.Status == "processing" || t.Status == "submitting") && !time.Now().Before(s.videoProcessingDeadline(t)) {
		// 未识别的状态或上游长期不推进都不能让预扣永久冻结；之后迟到的完成也不会补扣。
		s.releaseUndeliveredVideo(ctx, t, "上游任务超过最长处理时间仍未完成，未交付成品，预扣已释放")
		return
	}
	if t.Status == "expired" {
		s.releaseUndeliveredVideo(ctx, t, "上游任务已过期，未交付成品，预扣已释放")
		return
	}
	if err = s.repo.Save(ctx, t, false); err != nil {
		return
	}
	s.finish(ctx, t)
}

func (s *VideoTaskService) applyObservation(t *VideoTaskRecord, r *VideoUpstreamResponse) {
	if !videoProtocolUpstreamResponseMatchesTask(t.Target, r, t.UpstreamTaskID) {
		return
	}
	// 生成终态不可被迟到的排队状态回退；用量和产物可以在成功后继续补齐。
	terminal := t.Status == "completed" || t.Status == "failed" || t.Status == "cancelled"
	if terminal && r.Status != t.Status {
		return
	}
	if !terminal && r.Status != "" {
		t.Status = r.Status
	}
	if t.Status == "submitting" {
		t.Status = "queued"
	}
	t.UpstreamStatus = r.UpstreamStatus
	t.ResponseStatus = r.StatusCode
	t.RawResponse = append([]byte(nil), r.Body...)
	metadataValid := r.Status != "completed" || r.MetadataError == ""
	if r.Status == "completed" {
		if r.MetadataError != "" {
			previousMismatch, previousError := t.PricingMismatch, t.ResponseMetadataError
			t.PricingMismatch = true
			t.ResponseMetadataError = r.MetadataError
			if adapter, err := VideoTargetProtocolAdapter(t.Target); err == nil && adapter == VideoProtocolAdapterKling {
				resolutionConflict := false
				if r.Metadata.Resolution != "" && videoProtocolQuoteRequiresResolution(t.Quote) {
					resolution, normalizeErr := NormalizeVideoPriceResolution(r.Metadata.Resolution)
					resolutionConflict = normalizeErr != nil || resolution != t.Quote.Resolution
				}
				if resolutionConflict || (previousMismatch && !videoKlingOutputErrorRecoverable(previousError)) {
					// 同包或此前的档位冲突都要保留，不能被产物错误覆盖后绕过确认。
					t.ResponseMetadataError = videoKlingResolutionConfirmationRequired
				}
			}
			if videoViduResponseTarget(t.Target) && (videoViduOutputDimensionsConflict(t, r) || (previousMismatch && !videoViduOutputErrorRecoverable(previousError))) {
				// 产物稍后补齐不能抹掉同包或历史的真实维度异常，必须继续取得明确用量确认。
				t.ResponseMetadataError = videoViduDimensionConfirmationNeeded
			}
		} else if t.ResponseMetadataError != "" {
			// 空完成包不能证明先前冲突已消除，必须重新提供收费所需的可信终态元数据。
			if videoViduResponseTarget(t.Target) && videoViduOutputDimensionsConflict(t, r) {
				// 补产物响应自身新出现的维度冲突也要保留，不能被再下一次省略维度的查询绕过。
				t.ResponseMetadataError = videoViduDimensionConfirmationNeeded
			}
			metadataValid = videoProtocolMetadataRecovered(t, r)
			if metadataValid {
				t.PricingMismatch = false
				t.ResponseMetadataError = ""
			}
		}
	}
	// 排队包里的零通常是占位值，只有完成响应的显式用量才可用于结算。
	if r.Status == "completed" && metadataValid && r.Metadata.Tokens != nil {
		t.Metadata.Tokens = r.Metadata.Tokens
	}
	if r.Status == "completed" && metadataValid && r.Metadata.DurationSeconds > 0 {
		t.Metadata.DurationSeconds = r.Metadata.DurationSeconds
	}
	if r.Status == "completed" && metadataValid && r.Metadata.Size != "" {
		t.Metadata.Size = r.Metadata.Size
	}
	if r.Status == "completed" && metadataValid && r.Metadata.Resolution != "" {
		resolution, err := NormalizeVideoPriceResolution(r.Metadata.Resolution)
		if t.Quote.Mode == BillingModeVideoPerRequest && t.Quote.Resolution == "" && t.Quote.FallbackUsed {
			// 统一按次价没有分辨率条件，完成时的真实档位只用于展示，不重新读取或改写价卡。
			t.PricingMismatch = err != nil
			if err == nil {
				t.Metadata.Resolution = resolution
			}
		} else {
			t.PricingMismatch = err != nil || resolution != t.Quote.Resolution
		}
	}
	if r.VideoURL != "" && safeMediaPreviewURL(r.VideoURL) {
		t.VideoURL = r.VideoURL
	}
	if (t.Status == "completed" || t.Status == "failed" || t.Status == "cancelled") && t.CompletedAt == nil {
		now := time.Now().UTC()
		t.CompletedAt = &now
	}
	t.ErrorMessage = ""
	if t.Status == "failed" {
		t.ErrorMessage = "上游视频生成失败"
	}
}

func (s *VideoTaskService) finish(ctx context.Context, t *VideoTaskRecord) {
	// 上游刚好在创建截止时间返回时，结算与投影仍有独立预算；失败留给持久恢复器重试。
	cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer done()
	ctx = cleanup
	if t.BillingStatus != "settled" && t.BillingStatus != "released" {
		if err := s.prepareSeedanceFrameSettlement(ctx, t); err != nil {
			slog.Error("video frame metadata save pending", "task_id", t.ID, "error", err)
			return
		}
		command := t.Hold
		command.RequestFingerprint = ""
		command.VideoAccountID = t.AccountID
		var err error
		switch t.Status {
		case "completed":
			if !videoTaskDeliverable(t) {
				// 完成但没有可取回的成品：最长处理时间内继续等待产物补齐，到期失败释放，绝不为拿不到的视频扣费。
				if !time.Now().Before(s.videoProcessingDeadline(t)) {
					s.releaseUndeliveredVideo(ctx, t, "上游已完成但未提供可取回的成品，预扣已释放")
					return
				}
				t.ErrorMessage = "视频已完成，等待上游提供成品地址"
				_ = s.observe(ctx, t)
				return
			}
			if s.deliveryProbe != nil {
				if probeErr := s.deliveryProbe(ctx, t); probeErr != nil {
					// 地址格式正确不代表可取回：实际读取失败时不扣费，期限内重新查询以取得新地址，到期失败释放。
					if !time.Now().Before(s.videoDeliveryDeadline(t)) {
						s.releaseUndeliveredVideo(ctx, t, "上游已完成但成品始终无法取回，预扣已释放")
						return
					}
					slog.Warn("video content probe failed before settlement", "task_id", t.ID, "error", probeErr)
					t.ErrorMessage = videoContentProbePendingMessage
					t.NextPollAt = time.Now().Add(videoTaskPollDelay(t.Target, time.Duration(min(300, 15+t.PollAttempts*5))*time.Second))
					_ = s.observe(ctx, t)
					return
				}
				// 探测可能耗去大部分结算预算：扣费与后续落库另起完整的 10 秒预算，避免慢探测让扣费上下文过期而长期冻结。
				settleCtx, settleDone := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer settleDone()
				ctx = settleCtx
			}
			cost, e := videoTaskCost(t)
			if e != nil && !time.Now().Before(s.videoProcessingDeadline(t)) {
				// 计费用量或维度到最长处理时间仍无法确认：成品在结算前不会交给用户，按未交付释放预扣，不能长期冻结。
				s.releaseUndeliveredVideo(ctx, t, "上游已完成但计费用量始终无法确认，成品未交付，预扣已释放")
				return
			}
			if e != nil {
				t.BillingStatus = "reconciliation"
				t.ErrorMessage = "视频已完成，等待可靠用量结算"
				_ = s.observe(ctx, t)
				return
			}
			command.RequestID = "video_capture:" + t.ID
			command.ActualBaseAmountUSD = cost.OutputCost
			command.VideoActualFixedAmountUSD = cost.ImageInputCost
			// 账号成本属于独立的上游统计口径，保持与现有报表、账号配额计算一致；不参与用户收费。
			command.VideoAccountQuotaCost = cost.TotalCost * t.AccountRateMultiplier
			_, err = s.billing.CaptureBatchImageBalance(ctx, &command)
		case "failed", "cancelled":
			command.RequestID = "video_release:" + t.ID
			_, err = s.billing.ReleaseBatchImageBalance(ctx, &command)
		default:
			_ = s.observe(ctx, t)
			return
		}
		if err != nil {
			t.BillingStatus = "reconciliation"
			t.ErrorMessage = "视频任务费用待对账"
			slog.Error("video task settlement pending", "task_id", t.ID, "error", err)
			_ = s.observe(ctx, t)
			return
		}
		fresh, e := s.repo.Get(ctx, t.ID)
		if e != nil {
			return
		}
		t.Hold = fresh.Hold
		t.BillingResult = fresh.BillingResult
		t.BillingStatus = fresh.BillingStatus
		s.invalidate(ctx, t)
	}
	if t.BillingStatus == "settled" {
		// 完成任务补结算成功后清理临时对账错误，失败或取消任务的原始错误继续保留。
		if t.Status == "completed" {
			t.ErrorMessage = ""
		}
		if err := s.writeUsage(ctx, t); err != nil {
			slog.Error("video task usage log pending", "task_id", t.ID, "error", err)
			return
		}
	}
	if err := s.observe(ctx, t); err != nil {
		return
	}
	t.EffectsDone = true
}

func (s *VideoTaskService) invalidate(ctx context.Context, t *VideoTaskRecord) {
	if s.authCache != nil {
		s.authCache.InvalidateAuthCacheByUserID(ctx, t.Hold.UserID)
	}
	if s.billingCache != nil {
		_ = s.billingCache.InvalidateUserBalance(ctx, t.Hold.UserID)
		_ = s.billingCache.InvalidateAPIKeyRateLimit(ctx, t.APIKeyID)
	}
}

func (s *VideoTaskService) observe(ctx context.Context, t *VideoTaskRecord) error {
	if s.media == nil {
		return nil
	}
	status := t.Status
	if status == "prepared" || status == "submitting" {
		status = "queued"
	}
	if status == "submission_unknown" {
		status = "processing"
	}
	o := MediaTaskObservation{Source: "video", TaskID: t.ID, MediaType: "video", Platform: PlatformVideo, Model: t.RequestedModel, Status: status, UpstreamStatus: t.UpstreamStatus,
		UserID: t.UserID, APIKeyID: t.APIKeyID, GroupID: &t.GroupID, AccountID: &t.AccountID, HTTPStatus: t.ResponseStatus, ErrorMessage: t.ErrorMessage,
		RequestID: "video_capture:" + t.ID, CreatedAt: t.CreatedAt, CompletedAt: t.CompletedAt}
	if err := s.media.ObserveMediaTask(ctx, o); err != nil {
		return err
	}
	if t.VideoURL != "" && t.BillingStatus == "settled" {
		// 预览只在结算后登记，避免待核对任务的成品先被取走。
		if t.CompletedAt != nil {
			expires := t.CompletedAt.Add(24 * time.Hour)
			o.ExpiresAt = &expires
		}
		_ = s.media.ObserveMediaTaskVideoPreview(ctx, o, &MediaTaskVideoSnapshot{URL: t.VideoURL, DurationSeconds: t.Metadata.DurationSeconds, MimeType: "video/mp4"})
	}
	return nil
}

func (s *VideoTaskService) writeUsage(ctx context.Context, t *VideoTaskRecord) error {
	if s.logs == nil || t.BillingResult == nil {
		return errors.New("video usage repository or settlement result missing")
	}
	cost, err := videoTaskCost(t)
	if err != nil {
		return err
	}
	mode := string(t.Quote.Mode)
	media := "video"
	var duration *int
	if t.Metadata.DurationSeconds > 0 {
		seconds := int(math.Ceil(t.Metadata.DurationSeconds))
		duration = &seconds
	}
	// 视频计价档位仅由分辨率决定，参考素材仍保留在任务输入元数据中。
	tier := t.Metadata.Resolution
	finishedAt := time.Now()
	if t.CompletedAt != nil {
		finishedAt = *t.CompletedAt
	}
	// 长期停机后的恢复耗时可能超出旧日志字段，遥测缺失不能阻断已经完成的结算。
	var elapsed *int
	if milliseconds := finishedAt.Sub(t.CreatedAt).Milliseconds(); milliseconds >= 0 && milliseconds <= math.MaxInt32 {
		value := int(milliseconds)
		elapsed = &value
	}
	rate := t.Hold.BalanceRateMultiplier
	if cost.OutputCost > 0 {
		// 展示视频部分的有效倍率，固定图片费不能被混入倍率造成虚假折扣。
		rate = math.Max(0, t.BillingResult.ActualAmountUSD-cost.ImageInputCost) / cost.OutputCost
	}
	log := &UsageLog{UserID: t.UserID, BillingUserID: t.Hold.UserID, TeamID: t.Hold.TeamID, APIKeyID: t.APIKeyID, AccountID: t.AccountID, GroupID: &t.GroupID,
		RequestID: "video_capture:" + t.ID, Model: t.InternalModel, RequestedModel: t.RequestedModel, UpstreamModel: &t.Target.Model,
		BillingMode: &mode, BillingTier: &tier, MediaType: &media, VideoCount: 1, VideoResolution: &t.Metadata.Resolution, VideoDurationSeconds: duration,
		OutputCost: cost.OutputCost, ImageInputCost: cost.ImageInputCost, TotalCost: cost.TotalCost, ActualCost: t.BillingResult.ActualAmountUSD,
		SubscriptionAmountUSD: t.BillingResult.SubscriptionAmountUSD, BalanceAmountUSD: t.BillingResult.BalanceAmountUSD,
		BillingAllocations: t.BillingResult.BillingAllocations, RateMultiplier: rate, AccountRateMultiplier: &t.AccountRateMultiplier,
		InboundEndpoint: &t.InboundPath, UpstreamEndpoint: &t.Target.CreatePath, DurationMs: elapsed, CreatedAt: t.CreatedAt}
	if t.Metadata.Tokens != nil {
		log.OutputTokens = int(*t.Metadata.Tokens)
	}
	if t.BillingResult.SubscriptionAmountUSD > 0 {
		log.BillingType = 1
		for _, a := range t.BillingResult.BillingAllocations {
			// 免费覆盖只用于固定原视频预算，不应被展示成实际支付图片费的套餐。
			if a.SubscriptionID != nil && a.AmountUSD > 0 {
				log.SubscriptionID = a.SubscriptionID
				break
			}
		}
	}
	_, err = s.logs.Create(ctx, log)
	return err
}

// 只有明确的零价可在供应商不返回用量时结算；缺价与缺用量不得按免费处理。
func videoTaskCost(t *VideoTaskRecord) (*CostBreakdown, error) {
	if t.Quote == nil || t.PricingMismatch {
		return nil, ErrVideoUsageUnavailable
	}
	// 使用记录沿用现有 INT32 Token 字段，异常上游用量先对账，避免扣费后无法落账。
	if t.Metadata.Tokens != nil && (*t.Metadata.Tokens < 0 || *t.Metadata.Tokens > math.MaxInt32) {
		return nil, ErrVideoUsageUnavailable
	}
	if math.IsNaN(t.Metadata.DurationSeconds) || math.IsInf(t.Metadata.DurationSeconds, 0) || t.Metadata.DurationSeconds > math.MaxInt32 {
		return nil, ErrVideoUsageUnavailable
	}
	if t.Quote.UnitPrice == 0 {
		// 零视频价无需上游用量，但明确配置的固定图片费仍须计算。
		zero := int64(0)
		return t.Quote.Calculate(1, &zero)
	}
	return t.Quote.Calculate(t.Metadata.DurationSeconds, t.Metadata.Tokens)
}

// 统一入口及 compat 都使用本地任务 ID；openai_videos 仅采用不同的客户端响应形状。
func videoNativeProtocol(protocol string) bool {
	return protocol != "" && protocol != "compat" && protocol != "unified" && protocol != string(VideoEndpointOpenAIVideos)
}
