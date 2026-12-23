package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAPIKeyService_SnapshotRoundTrip_PreservesGroupCaptureControls(t *testing.T) {
	svc := NewAPIKeyService(nil, nil, nil, nil, nil, nil, nil)
	groupID := int64(9)
	price8K := 0.42
	videoPrice480P := 0.08
	videoPrice720P := 0.14
	videoPrice1080P := 0.25
	stickyWeighted := false
	lbTopK := 3
	apiKey := &APIKey{
		ID:      1,
		UserID:  2,
		GroupID: &groupID,
		Key:     "k-images-roundtrip",
		Status:  StatusActive,
		User: &User{
			ID:          2,
			Status:      StatusActive,
			Role:        RoleUser,
			Balance:     10,
			Concurrency: 3,
		},
		Group: &Group{
			ID:            groupID,
			Name:          "openai-images",
			Platform:      PlatformOpenAI,
			SchedulerType: GroupSchedulerTypeAdvanced,
			AdvancedSchedulerOverrides: GroupAdvancedSchedulerOverrides{
				StickyWeightedEnabled: &stickyWeighted,
				LBTopK:                &lbTopK,
			},
			Status:                        StatusActive,
			RateMultiplier:                1,
			SessionIsolationEnabled:       true,
			AllowImageGeneration:          true,
			ImageRateIndependent:          true,
			ImageSubscriptionRatePriority: true,
			ImageRateMultiplier:           0.5,
			VideoRateIndependent:          true,
			VideoSubscriptionRatePriority: true,
			VideoRateMultiplier:           0.25,
			ImagePrice8K:                  &price8K,
			VideoPrice480P:                &videoPrice480P,
			VideoPrice720P:                &videoPrice720P,
			VideoPrice1080P:               &videoPrice1080P,
		},
	}

	snapshot := svc.snapshotFromAPIKey(context.Background(), apiKey)
	roundTrip := svc.snapshotToAPIKey(apiKey.Key, snapshot)

	require.NotNil(t, roundTrip)
	require.NotNil(t, roundTrip.Group)
	require.Equal(t, GroupSchedulerTypeAdvanced, roundTrip.Group.SchedulerType)
	require.NotNil(t, roundTrip.Group.AdvancedSchedulerOverrides.StickyWeightedEnabled)
	require.False(t, *roundTrip.Group.AdvancedSchedulerOverrides.StickyWeightedEnabled)
	require.Equal(t, 3, *roundTrip.Group.AdvancedSchedulerOverrides.LBTopK)
	require.NotSame(t, apiKey.Group.AdvancedSchedulerOverrides.LBTopK, roundTrip.Group.AdvancedSchedulerOverrides.LBTopK)
	require.True(t, roundTrip.Group.SessionIsolationEnabled)
	require.True(t, roundTrip.Group.AllowImageGeneration)
	require.True(t, roundTrip.Group.ImageRateIndependent)
	require.True(t, roundTrip.Group.ImageSubscriptionRatePriority)
	require.InDelta(t, 0.5, roundTrip.Group.ImageRateMultiplier, 1e-12)
	require.NotNil(t, roundTrip.Group.ImagePrice8K)
	require.InDelta(t, price8K, *roundTrip.Group.ImagePrice8K, 1e-12)
	require.True(t, roundTrip.Group.VideoRateIndependent)
	require.True(t, roundTrip.Group.VideoSubscriptionRatePriority)
	require.InDelta(t, 0.25, roundTrip.Group.VideoRateMultiplier, 1e-12)
	require.InDelta(t, videoPrice480P, *roundTrip.Group.VideoPrice480P, 1e-12)
	require.InDelta(t, videoPrice720P, *roundTrip.Group.VideoPrice720P, 1e-12)
	require.InDelta(t, videoPrice1080P, *roundTrip.Group.VideoPrice1080P, 1e-12)
}
