//go:build unit

package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/TokenFlux/TokenRouter/internal/pkg/tlsfingerprint"
	"github.com/TokenFlux/TokenRouter/internal/server/middleware"
	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 仅管理员主动同步访问一次上游，模拟清单没有列出图片模型。
type codexCatalogRecorder struct {
	service.HTTPUpstream
	calls int
}

func (r *codexCatalogRecorder) DoWithTLS(_ *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	r.calls++
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(
		`{"models":[{"slug":"gpt-6.3-astra","display_name":"Private Target","context_window":256000,"max_context_window":1050000,"instructions":"not-for-public"}]}`))}, nil
}

func TestGatewayModelsCodexMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stub := &codexCatalogRecorder{}
	syncer := service.NewAccountTestService(nil, nil, nil, nil, nil, nil, stub, &config.Config{}, nil)
	group := &service.Group{ID: 515, Platform: service.PlatformOpenAI, Status: service.StatusActive, AllowImageGeneration: true}
	account := service.Account{ID: 42, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true,
		Credentials: map[string]any{"access_token": "stub-token", "model_mapping": map[string]any{"writer": "gpt-6.3-astra", "draw": "gpt-image-2"}}}
	_, err := syncer.SyncUpstreamModelCatalog(t.Context(), &account)
	require.NoError(t, err)
	h := newGatewayModelsHandlerForTest(&gatewayModelsAccountRepoStub{byGroup: map[int64][]service.Account{group.ID: {account}}})
	key := &service.APIKey{Group: group, GroupID: &group.ID, ModelMapping: map[string]string{"review": "writer", "paint": "draw"}}
	fetch := func(id string, want int) gjson.Result {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/models/"+id, nil)
		c.Set(string(middleware.ContextKeyAPIKey), key)
		if id != "" {
			c.Params = gin.Params{{Key: "model", Value: "/" + id}}
		}
		h.Models(c)
		require.Equal(t, want, rec.Code, rec.Body.String())
		for _, private := range []string{"not-for-public", "Private Target", "gpt-6.3-astra", "stub-token"} {
			require.NotContains(t, rec.Body.String(), private)
		}
		return gjson.Parse(rec.Body.String())
	}
	list := fetch("", 200)
	require.Len(t, list.Get("data").Array(), 4)
	review := fetch("review", 200)
	require.JSONEq(t, list.Get(`data.#(id=="review")`).Raw, review.Raw)
	require.EqualValues(t, 256000, review.Get("context_window").Int())
	require.EqualValues(t, 1050000, review.Get("max_context_window").Int())
	require.Equal(t, "review", review.Get("display_name").String())
	require.Equal(t, "image", fetch("paint", 200).Get("output_modalities.0").String())
	fetch("gpt-image-2", 404)
	group.AllowImageGeneration = false
	fetch("draw", 404)
	fetch("paint", 404)
	group.AllowImageGeneration = true
	group.ModelsListConfig = service.GroupModelsListConfig{Enabled: true, Models: []string{"writer"}}
	fetch("draw", 404)
	require.EqualValues(t, 256000, fetch("review", 200).Get("context_window").Int())
	key.IsComposite = true
	key.User = &service.User{ID: 9}
	key.CompositeGroups = []service.APIKeyCompositeGroup{{GroupID: group.ID, Group: group, Prefix: "GPT"}}
	require.EqualValues(t, 256000, fetch("GPT/review", 200).Get("context_window").Int())
	fetch("GPT/draw", 404)
	require.Equal(t, 1, stub.calls)
}
