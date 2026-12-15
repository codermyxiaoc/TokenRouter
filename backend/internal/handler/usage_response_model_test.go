package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	middleware2 "github.com/TokenFlux/TokenRouter/internal/server/middleware"
	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 复用已有的列表仓储，额外模拟同一记录的详情读取。
type usageResponseModelRepo struct{ userUsageRepoCapture }

func (s *usageResponseModelRepo) GetByID(_ context.Context, id int64) (*service.UsageLog, error) {
	return &s.listRows[id-1], nil
}

type usageResponseModelChannels struct {
	service.ChannelRepository
	queries [][]int64
	allowed map[int64]bool
	err     error
}

func (s *usageResponseModelChannels) ResponseModelExposedChannels(_ context.Context, ids []int64) (map[int64]bool, error) {
	s.queries = append(s.queries, ids)
	return s.allowed, s.err
}

// 团队付款人可见其他成员账单，但渠道授权只适用于请求人本人的记录。
func TestUserUsageResponseModelVisibility(t *testing.T) {
	enabled, disabled := int64(7), int64(8)
	reported, same, sent, chain := " reported ", " alias ", "internal-sent", "alias→intermediate→internal-sent"
	usage := &usageResponseModelRepo{}
	usage.listRows = []service.UsageLog{
		{ID: 1, UserID: 42, ChannelID: &enabled, RequestedModel: "alias", Model: "internal-price", UpstreamModel: &sent, ModelMappingChain: &chain, UpstreamResponseModel: &reported},
		{ID: 2, UserID: 42, ChannelID: &disabled, Model: "other", UpstreamResponseModel: &reported},
		{ID: 3, UserID: 42, Model: "missing-channel", UpstreamResponseModel: &reported},
		{ID: 4, UserID: 42, ChannelID: &enabled, Model: "historical", UpstreamModel: &sent},
		{ID: 5, UserID: 42, ChannelID: &enabled, Model: "alias", UpstreamResponseModel: &same},
		{ID: 6, UserID: 43, BillingUserID: 42, ChannelID: &enabled, Model: "member", UpstreamResponseModel: &reported},
	}
	channels := &usageResponseModelChannels{allowed: map[int64]bool{enabled: true}}
	h := NewUsageHandler(service.NewUsageService(usage), nil, nil, nil, service.NewChannelService(channels, nil))
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 42})
	})
	router.GET("/usage", h.List)
	router.GET("/usage/:id", h.GetByID)
	get := func(path string, status int) gjson.Result {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, status, rec.Code)
		body := rec.Body.String()
		for _, hidden := range []string{"intermediate", "internal-sent", "internal-price", "model_mapping_chain", "upstream_model", "upstream_response_model", "channel_id"} {
			require.NotContains(t, body, hidden)
		}
		return gjson.Get(body, "data")
	}
	items := get("/usage", http.StatusOK).Get("items").Array()
	require.Len(t, items, 6)
	require.Equal(t, [][]int64{{enabled, disabled}}, channels.queries)
	require.Equal(t, "alias", items[0].Get("model").String())
	require.Equal(t, "reported", items[0].Get("response_model").String())
	for _, item := range items[1:] {
		require.False(t, item.Get("response_model").Exists())
	}
	require.Equal(t, "reported", get("/usage/1", http.StatusOK).Get("response_model").String())
	get("/usage/6", http.StatusForbidden)
	require.False(t, get("/usage/4", http.StatusOK).Get("response_model").Exists())
	require.Len(t, channels.queries, 2, "未授权和历史记录不查询渠道")

	// 查询失败即使返回部分结果也须隐藏，撤销授权后历史声明不可见。
	channels.err = errors.New("permission query failed")
	require.False(t, get("/usage/1", http.StatusOK).Get("response_model").Exists())
	channels.allowed, channels.err = nil, nil
	require.False(t, get("/usage/1", http.StatusOK).Get("response_model").Exists())
}
