package admin

import (
	"strconv"
	"strings"

	"github.com/TokenFlux/TokenRouter/internal/pkg/response"
	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/gin-gonic/gin"
)

func (h *AccountHandler) GetUpstreamBillingProbeSettings(c *gin.Context) {
	if h.upstreamBillingProbe == nil {
		response.ErrorFrom(c, service.ErrUpstreamBillingProbeUnavailable)
		return
	}
	settings, err := h.upstreamBillingProbe.GetSettings(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, settings)
}

func (h *AccountHandler) UpdateUpstreamBillingProbeSettings(c *gin.Context) {
	if h.upstreamBillingProbe == nil {
		response.ErrorFrom(c, service.ErrUpstreamBillingProbeUnavailable)
		return
	}
	var req struct {
		Enabled         *bool `json:"enabled" binding:"required"`
		IntervalMinutes int   `json:"interval_minutes" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	if err := h.upstreamBillingProbe.UpdateSettings(c.Request.Context(), &service.UpstreamBillingProbeSettings{Enabled: *req.Enabled, IntervalMinutes: req.IntervalMinutes}); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	settings, err := h.upstreamBillingProbe.GetSettings(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, settings)
}

func (h *AccountHandler) ProbeUpstreamBilling(c *gin.Context) {
	if h.upstreamBillingProbe == nil {
		response.ErrorFrom(c, service.ErrUpstreamBillingProbeUnavailable)
		return
	}
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || accountID <= 0 {
		response.BadRequest(c, "Invalid account ID")
		return
	}
	snapshot, err := h.upstreamBillingProbe.ProbeAccount(c.Request.Context(), accountID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, service.UpstreamBillingProbeResult{AccountID: accountID, Snapshot: snapshot})
}

// 管理端预览仅读取分组展示信息，不写回账号和探测状态。
func (h *AccountHandler) PreviewUpstreamGroup(c *gin.Context) {
	if h.upstreamBillingProbe == nil {
		response.ErrorFrom(c, service.ErrUpstreamBillingProbeUnavailable)
		return
	}
	var req struct {
		AccountID int64  `json:"account_id" binding:"min=0"`
		Platform  string `json:"platform"`
		BaseURL   string `json:"base_url"`
		APIKey    string `json:"api_key"`
		ProxyID   *int64 `json:"proxy_id" binding:"omitempty,gt=0"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid group preview request")
		return
	}
	ctx := c.Request.Context()
	var account *service.Account
	if req.AccountID > 0 {
		// 保存过的凭据只能随原账号的地址、请求头和代理使用。
		if req.Platform != "" || req.BaseURL != "" || req.APIKey != "" || req.ProxyID != nil {
			response.BadRequest(c, "Use either a saved account or draft credentials")
			return
		}
		var err error
		account, err = h.adminService.GetAccount(ctx, req.AccountID)
		if err != nil {
			response.ErrorFrom(c, err)
			return
		}
	} else {
		if !service.IsUpstreamBillingProbeIdentity(req.Platform, service.AccountTypeAPIKey) || strings.TrimSpace(req.BaseURL) == "" || strings.TrimSpace(req.APIKey) == "" {
			response.BadRequest(c, "A supported platform, base URL and API key are required")
			return
		}
		account = &service.Account{
			Platform: req.Platform, Type: service.AccountTypeAPIKey, ProxyID: req.ProxyID,
			Credentials: map[string]any{"base_url": strings.TrimSpace(req.BaseURL), "api_key": strings.TrimSpace(req.APIKey)},
		}
		if req.ProxyID != nil {
			proxy, err := h.adminService.GetProxy(ctx, *req.ProxyID)
			if err != nil {
				response.ErrorFrom(c, err)
				return
			}
			account.Proxy = proxy
		}
	}
	group, err := h.upstreamBillingProbe.PreviewGroup(ctx, account)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, group)
}
