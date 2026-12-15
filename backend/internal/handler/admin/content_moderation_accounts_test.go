package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 管理员接口只能回显上游账号摘要，模拟已删除的账号以验证旧配置仍可维护。
type moderationAccountLookupStub struct {
	service.ContentModerationRepository
	filter  service.ContentModerationAccountSearchFilter
	deleted bool
}

func (r *moderationAccountLookupStub) SearchModerationAccounts(_ context.Context, filter service.ContentModerationAccountSearchFilter) ([]service.ContentModerationExcludedAccount, error) {
	r.filter = filter
	return []service.ContentModerationExcludedAccount{{ID: 4, Name: "candidate", Platform: "openai", Type: "oauth"}}, nil
}

func (r *moderationAccountLookupStub) ListModerationAccountsByIDs(_ context.Context, ids []int64) ([]service.ContentModerationExcludedAccount, error) {
	if !r.deleted && len(ids) == 1 && ids[0] == 4 {
		return []service.ContentModerationExcludedAccount{{ID: 4, Name: "candidate", Platform: "openai", Type: "oauth"}}, nil
	}
	return nil, nil
}

// 后台审核线程不读取管理员测试正在写入的配置。
type moderationAccountSettings struct{ moderationEngineSettings }

func (*moderationAccountSettings) GetMultiple(context.Context, []string) (map[string]string, error) {
	return map[string]string{}, nil
}

func TestContentModerationAccountExclusionHandlerRoundTrip(t *testing.T) {
	settings := &moderationAccountSettings{}
	settings.value = `{"api_keys":["private-key"]}`
	repo := &moderationAccountLookupStub{}
	svc := service.NewContentModerationService(settings, repo, nil, nil, nil, nil, nil)
	defer svc.Stop()
	h := NewContentModerationHandler(svc)
	router := gin.New()
	router.GET("/config", h.GetConfig)
	router.PUT("/config", h.UpdateConfig)
	router.GET("/accounts/search", h.SearchAccounts)
	request := func(method, path, body string, status int) gjson.Result {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		require.Equal(t, status, w.Code, w.Body.String())
		require.NotContains(t, w.Body.String(), "private-key")
		return gjson.Get(w.Body.String(), "data")
	}
	cfg := request(http.MethodGet, "/config", "", 200)
	require.Equal(t, gjson.False, cfg.Get("account_exclusion_enabled").Type)
	require.Equal(t, "[]", cfg.Get("excluded_account_ids").Raw)
	request(http.MethodGet, "/accounts/search?group_ids=abc", "", 400)
	accounts := request(http.MethodGet, "/accounts/search?group_ids=3,8,3&search=%234", "", 200)
	require.Equal(t, []int64{3, 8}, repo.filter.GroupIDs)
	require.Equal(t, "#4", repo.filter.Search)
	require.Equal(t, "candidate", accounts.Get("0.name").String())
	request(http.MethodPut, "/config", `{"excluded_account_ids":[999],"account_exclusion_enabled":true}`, 400)
	cfg = request(http.MethodPut, "/config", `{"excluded_account_ids":[4,4],"account_exclusion_enabled":true}`, 200)
	require.True(t, cfg.Get("account_exclusion_enabled").Bool())
	require.Equal(t, "[4]", cfg.Get("excluded_account_ids").Raw)
	require.Equal(t, "candidate", cfg.Get("excluded_accounts.0.name").String())
	repo.deleted = true
	cfg = request(http.MethodPut, "/config", `{"account_exclusion_enabled":false}`, 200)
	require.False(t, cfg.Get("account_exclusion_enabled").Bool())
	require.Equal(t, "#4", cfg.Get("excluded_accounts.0.name").String())
	cfg = request(http.MethodPut, "/config", `{"excluded_account_ids":[]}`, 200)
	require.Equal(t, "[]", cfg.Get("excluded_account_ids").Raw)
	require.Contains(t, settings.value, "private-key")
}
