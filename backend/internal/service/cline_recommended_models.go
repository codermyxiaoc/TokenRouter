package service

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
)

const clineRecommendedModelsURL = DefaultClineBaseURL + "/ai/cline/recommended-models"

// appendClineRecommendedModels 为指向官方主机的 Cline 账号补上 recommended-models 中的
// ClinePass 与免费模型。补充请求复制模型列表请求（认证头、头覆写、代理与响应大小上限
// 都相同）；补充请求失败只记日志，原列表原样返回。自定义中转端点不发补充请求。
func (s *AccountTestService) appendClineRecommendedModels(listReq *http.Request, account *Account, models []string) []string {
	if !account.IsCline() || listReq == nil || listReq.URL == nil || !isOfficialProviderHost(listReq.URL.String(), "api.cline.bot") {
		return models
	}
	target, err := url.Parse(clineRecommendedModelsURL)
	if err != nil {
		return models
	}
	req := listReq.Clone(listReq.Context())
	req.URL = target
	req.Host = target.Host
	body, err := s.readUpstreamModelsResponse(req, account)
	if err != nil {
		slog.Warn("cline recommended models fetch failed", "account_id", account.ID)
		return models
	}
	var payload struct {
		ClinePass []struct {
			ID string `json:"id"`
		} `json:"clinePass"`
		Free []struct {
			ID string `json:"id"`
		} `json:"free"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		slog.Warn("cline recommended models response was not valid JSON", "account_id", account.ID)
		return models
	}
	merged := append([]string(nil), models...)
	for _, entry := range append(payload.ClinePass, payload.Free...) {
		merged = append(merged, entry.ID)
	}
	return dedupeAndSortModelIDs(merged)
}
