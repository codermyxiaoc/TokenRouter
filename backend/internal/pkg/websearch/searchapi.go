package websearch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

const (
	searchAPISearchEndpoint = "https://www.searchapi.io/api/v1/search"
	searchAPIProviderName   = "searchapi"
	searchAPIEngine         = "google"
	// 没有搜索结果时服务端也可能返回 HTTP 200 和这条提示。
	searchAPINoResultsError = "Google didn't return any results."
)

// 固定搜索地址只解析一次。
var searchAPISearchURL, _ = url.Parse(searchAPISearchEndpoint) //nolint:errcheck

// SearchAPIProvider 通过 SearchApi 提供 Google 网页搜索。
type SearchAPIProvider struct {
	apiKey     string
	httpClient *http.Client
}

// NewSearchAPIProvider 复用由调用方配置了代理和超时的客户端。
func NewSearchAPIProvider(apiKey string, httpClient *http.Client) *SearchAPIProvider {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &SearchAPIProvider{apiKey: apiKey, httpClient: httpClient}
}

func (s *SearchAPIProvider) Name() string { return searchAPIProviderName }

func (s *SearchAPIProvider) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	maxResults := req.MaxResults
	if maxResults <= 0 {
		maxResults = defaultMaxResults
	}

	// 上游单页最多提供十条，返回后再按请求数量裁剪。
	u := *searchAPISearchURL // copy the pre-parsed URL
	q := u.Query()
	q.Set("engine", searchAPIEngine)
	q.Set("q", req.Query)
	u.RawQuery = q.Encode()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("searchapi: build request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+s.apiKey)
	httpReq.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("searchapi: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return nil, fmt.Errorf("searchapi: read body: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, &providerStatusError{provider: s.Name(), status: resp.StatusCode}
	}

	var raw searchAPIResponse
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("searchapi: decode response: %w", err)
	}
	// 仅把明确的无结果提示视为空列表，其余错误均按失败处理。
	if raw.Error != "" && raw.Error != searchAPINoResultsError {
		return nil, fmt.Errorf("searchapi: provider returned an error")
	}

	organic := raw.OrganicResults
	if len(organic) > maxResults {
		organic = organic[:maxResults]
	}
	results := make([]SearchResult, 0, len(organic))
	for _, r := range organic {
		results = append(results, SearchResult{
			URL:     r.Link,
			Title:   r.Title,
			Snippet: r.Snippet,
			PageAge: r.Date,
		})
	}

	return &SearchResponse{Results: results, Query: req.Query}, nil
}

// 仅保留搜索所需的响应字段。
type searchAPIResponse struct {
	OrganicResults []searchAPIResult `json:"organic_results"`
	Error          string            `json:"error"`
}

type searchAPIResult struct {
	Title   string `json:"title"`
	Link    string `json:"link"`
	Snippet string `json:"snippet"`
	Date    string `json:"date"`
}
