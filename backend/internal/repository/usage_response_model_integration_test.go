//go:build integration

package repository

import (
	"context"
	"testing"

	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// 实际写入和回读，确保上游发送模型、响应声明及旧记录的 NULL 互不覆盖。
func (s *UsageLogRepoSuite) TestResponseModel() {
	user := mustCreateUser(s.T(), s.client, &service.User{Email: "response-model@example.com"})
	key := mustCreateApiKey(s.T(), s.client, &service.APIKey{UserID: user.ID, Key: "sk-response-model", Name: "key"})
	account := mustCreateAccount(s.T(), s.client, &service.Account{Name: "response-model"})
	sent, observed := "internal-sent", "reported-final"
	for _, model := range []*string{nil, &observed} {
		log := &service.UsageLog{
			UserID: user.ID, APIKeyID: key.ID, AccountID: account.ID, RequestID: uuid.NewString(),
			Model: "billing", RequestedModel: "client", UpstreamModel: &sent, UpstreamResponseModel: model,
		}
		_, err := s.repo.Create(s.ctx, log)
		s.Require().NoError(err)
		record, err := s.repo.GetByID(s.ctx, log.ID)
		s.Require().NoError(err)
		s.Require().Equal(model, record.UpstreamResponseModel)
		s.Require().Equal(&sent, record.UpstreamModel)
		s.Require().Equal("client", record.RequestedModel)
	}
}

// 模拟另一实例改配置，查询即时生效，不依赖本机长效路由缓存。
func TestChannelResponseModelVisibility(t *testing.T) {
	ctx := context.Background()
	repo := &channelRepository{db: integrationDB}
	reader := service.NewChannelService(repo, nil)
	enabled := &service.Channel{
		Name: uuid.NewString(), Status: service.StatusActive, Features: "[]",
		BillingModelSource: service.BillingModelSourceRequested,
		FeaturesConfig:     map[string]any{"expose_response_model": true},
	}
	require.NoError(t, repo.Create(ctx, enabled))
	t.Cleanup(func() { _ = repo.Delete(ctx, enabled.ID) })
	other := &service.Channel{
		Name: uuid.NewString(), Status: service.StatusActive, Features: "[]",
		BillingModelSource: service.BillingModelSourceRequested,
		FeaturesConfig:     map[string]any{"expose_response_model": "true"},
	}
	require.NoError(t, repo.Create(ctx, other))
	t.Cleanup(func() { _ = repo.Delete(ctx, other.ID) })
	ids := []int64{enabled.ID, other.ID}
	require.Equal(t, map[int64]bool{enabled.ID: true}, reader.ResponseModelExposedChannels(ctx, ids))
	enabled.FeaturesConfig["expose_response_model"] = false
	require.NoError(t, repo.Update(ctx, enabled))
	require.Empty(t, reader.ResponseModelExposedChannels(ctx, ids))
	enabled.FeaturesConfig["expose_response_model"] = true
	enabled.Status = service.StatusDisabled
	require.NoError(t, repo.Update(ctx, enabled))
	require.Empty(t, reader.ResponseModelExposedChannels(ctx, ids))
}
