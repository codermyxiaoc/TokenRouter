package service

import (
	"context"
	"encoding/json"
	"strings"
)

// 仅提取 Codex 清单公开字段。可选字段即使格式异常也不能影响模型 ID 或其它能力的同步。
// @project-doc docs/interfaces/model_catalog_and_marketplace.md#codex_catalog_metadata
func (catalog *UpstreamModelCatalog) collectCodexMetadata(entry upstreamModelEntry) string {
	id := catalog.collectInputModalities(entry)
	if id == "" {
		return id
	}
	meta := catalog.Metadata[id]
	var display string
	if json.Unmarshal(entry.DisplayName, &display) == nil {
		meta.DisplayName = strings.TrimSpace(display)
	}
	meta.ContextWindow = positiveCodexWindow(entry.ContextWindow)
	meta.MaxContextWindow = positiveCodexWindow(entry.MaxContextWindow)
	if meta.DisplayName != "" || meta.ContextWindow > 0 || meta.MaxContextWindow > 0 {
		if catalog.Metadata == nil {
			catalog.Metadata = make(map[string]UpstreamModelMetadata)
		}
		catalog.Metadata[id] = meta
	}
	return id
}

func positiveCodexWindow(raw json.RawMessage) int64 {
	var n int64
	if len(raw) == 0 || json.Unmarshal(raw, &n) != nil || n <= 0 {
		return 0
	}
	return n
}

// CodexModelInfo 只描述已通过目录准入检查的公开型号，不产生新的授权或计价依据。
type CodexModelInfo struct {
	DisplayName      string
	ContextWindow    int64
	MaxContextWindow int64
	Image            bool
}

// CodexModelCatalog 仅供单次列表或详情请求使用，键始终为当前层的公开型号。
type CodexModelCatalog map[string]CodexModelInfo

// Merge 取同一公开名全部合法路由都能保证的能力，未知窗口不能由另一账号代填。
func (catalog CodexModelCatalog) Merge(name string, info CodexModelInfo) {
	if prior, ok := catalog[name]; ok {
		if info.DisplayName != prior.DisplayName {
			info.DisplayName = ""
		}
		info.ContextWindow = min(info.ContextWindow, prior.ContextWindow)
		info.MaxContextWindow = min(info.MaxContextWindow, prior.MaxContextWindow)
		info.Image = info.Image && prior.Image
	}
	catalog[name] = info
}

// 单次查询每个账号只解码一次。换绑后不沿用旧快照，别名也不暴露后端显示名。
func (catalog CodexModelCatalog) observer() func(string, *Account, string) {
	if catalog == nil {
		return nil
	}
	snapshots := make(map[*Account]map[string]UpstreamModelMetadata)
	return func(public string, account *Account, target string) {
		var info CodexModelInfo
		if account.IsOpenAIOAuthLike() {
			models, ok := snapshots[account]
			if !ok {
				models = loadAccountInputs(account).synced
				snapshots[account] = models
			}
			meta := models[target]
			if public == target {
				info.DisplayName = meta.DisplayName
			}
			if meta.ContextWindow > 0 {
				info.ContextWindow = meta.ContextWindow
			}
			if meta.MaxContextWindow > 0 {
				info.MaxContextWindow = meta.MaxContextWindow
			}
			info.Image = IsGPTImageGenerationModel(target) && account.SupportsOpenAIImageCapability(OpenAIImagesCapabilityBasic)
		}
		catalog.Merge(public, info)
	}
}

// ForKey 只沿用 Key 的一次映射，不把后台型号或私有目标名称作为别名展示。
func (catalog CodexModelCatalog) ForKey(key *APIKey, name string) CodexModelInfo {
	target, _ := key.ResolveModelMapping(name)
	info := catalog[target]
	if name != target {
		info.DisplayName = ""
	}
	return info
}

// 形似图片的 OAuth 公开名必须命中实际图片目标，不能凭前缀推断可生图。
func codexImageTargetMismatch(account *Account, public, target string) bool {
	return account.IsOpenAIOAuthLike() && IsGPTImageGenerationModel(public) && !IsGPTImageGenerationModel(target)
}

// OpenAIAccountTestCatalog 复用管理员测试列表的文本候选。Codex 清单遗漏的生图别名
// 必须由账号精确声明，且最终映射目标必须可用；公开目录仍按分组独立解析。
func OpenAIAccountTestCatalog(ctx context.Context, account *Account, ids []string) ([]string, CodexModelCatalog) {
	if !account.IsOpenAIOAuthLike() {
		return ids, nil
	}
	result := make([]string, 0, len(ids))
	catalog := make(CodexModelCatalog)
	observe := catalog.observer()
	add := func(name string, supplement bool) {
		if _, seen := catalog[name]; seen || strings.Contains(name, "*") {
			return
		}
		target := resolveAccountUpstreamModel(ctx, account, name)
		if supplement || IsGPTImageGenerationModel(name) || IsGPTImageGenerationModel(target) {
			if !IsGPTImageGenerationModel(target) || !accountDeclaresCatalogModel(account, name) || !account.IsModelSupported(name) {
				return
			}
		}
		observe(name, account, target)
		result = append(result, name)
	}
	for _, name := range ids {
		add(name, false)
	}
	for _, name := range sortedModelMappingSources(account.GetModelMapping()) {
		add(name, true)
	}
	return result, catalog
}
