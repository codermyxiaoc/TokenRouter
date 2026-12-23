//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/pkg/timezone"
	"github.com/TokenFlux/TokenRouter/internal/server/middleware"
	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type progressSnapshotRepo struct {
	service.UserSubscriptionRepository
	rows    []service.UserSubscription
	lookups int
	userID  int64
}

func (r *progressSnapshotRepo) ListActiveByUserID(_ context.Context, id int64) ([]service.UserSubscription, error) {
	r.userID = id
	return append([]service.UserSubscription(nil), r.rows...), nil
}

func (r *progressSnapshotRepo) GetByID(_ context.Context, id int64) (*service.UserSubscription, error) {
	r.lookups++
	for i := range r.rows {
		if r.rows[i].ID == id {
			return &r.rows[i], nil
		}
	}
	return nil, service.ErrSubscriptionNotFound
}

func TestSubscriptionProgressUsesCurrentWindows(t *testing.T) {
	now := time.Now()
	expired := now.Add(-32 * 24 * time.Hour)
	limit := 10.0

	original := service.UserSubscription{
		ID: 1, UserID: 23, PlanID: 4, DailyLimitUSD: &limit, WeeklyLimitUSD: &limit, MonthlyLimitUSD: &limit, Status: service.SubscriptionStatusActive,
		StartsAt: now.Add(-40 * 24 * time.Hour), ExpiresAt: now.Add(35 * 24 * time.Hour),
		DailyWindowStart: &expired, DailyUsageUSD: 10,
		WeeklyWindowStart: &expired, WeeklyUsageUSD: 9,
		MonthlyWindowStart: &expired, MonthlyUsageUSD: 8,
	}
	active := original
	active.ID = 2
	active.WeeklyWindowStart = &now
	active.MonthlyWindowStart = &now
	dayPass := original
	dayPass.ID = 3
	dayPass.StartsAt = timezone.StartOfDay(now).Add(-time.Second)
	dayPass.ExpiresAt = dayPass.StartsAt.AddDate(0, 0, 1)
	dayPass.DailyWindowStart = &dayPass.StartsAt
	dayPass.WeeklyWindowStart = nil
	dayPass.MonthlyWindowStart = nil
	repo := &progressSnapshotRepo{rows: []service.UserSubscription{original, active, dayPass}}
	svc := service.NewSubscriptionService(nil, repo, nil, nil, nil)
	t.Cleanup(svc.Stop)

	t.Run("user list reuses the normalized rows", func(t *testing.T) {
		repo.lookups = 0
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/subscriptions/progress", nil)
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 23})
		NewSubscriptionHandler(svc).GetProgress(c)
		require.Equal(t, http.StatusOK, rec.Code)
		var result struct {
			Data []SubscriptionProgressInfo `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		require.Len(t, result.Data, 3)
		require.EqualValues(t, 23, repo.userID)
		first := result.Data[0]
		require.Zero(t, first.Subscription.DailyUsageUSD)
		require.NotNil(t, first.Progress)
		require.Nil(t, first.Progress.Daily)
		require.Nil(t, first.Progress.Weekly)
		require.Nil(t, first.Progress.Monthly)
		require.Nil(t, result.Data[1].Progress.Daily)
		require.NotNil(t, result.Data[1].Progress.Weekly)
		require.NotNil(t, result.Data[1].Progress.Monthly)
		require.Equal(t, 9.0, result.Data[1].Progress.Weekly.UsedUSD)
		require.Equal(t, 8.0, result.Data[1].Progress.Monthly.UsedUSD)
		require.NotNil(t, result.Data[2].Progress.Daily)
		require.Equal(t, 10.0, result.Data[2].Progress.Daily.UsedUSD)
		require.Zero(t, repo.lookups, "the list already includes each group")
	})

	t.Run("single and batch progress agree without mutating stored usage", func(t *testing.T) {
		row, err := svc.GetSubscriptionProgress(t.Context(), original.ID)
		require.NoError(t, err)
		require.Nil(t, row.Daily)
		require.Nil(t, row.Weekly)
		require.Nil(t, row.Monthly)
		batch, err := svc.GetUserSubscriptionsWithProgress(t.Context(), 23)
		require.NoError(t, err)
		require.Len(t, batch, 3)
		require.Equal(t, *row, batch[0])
		require.Equal(t, original, repo.rows[0])
	})

}
