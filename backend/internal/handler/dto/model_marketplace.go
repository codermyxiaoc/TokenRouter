package dto

import (
	"time"

	"github.com/TokenFlux/TokenRouter/internal/service"
)

type ModelMarketplaceStats struct {
	TodayTokens int64 `json:"today_tokens"`
	TotalTokens int64 `json:"total_tokens"`
	TotalUsers  int64 `json:"total_users"`
}

type ModelMarketplacePricing struct {
	// 按次模式必须向客户端返回零价，避免被误判成未配置。
	PerRequestPrice            *float64           `json:"per_request_price,omitempty"`
	ReasoningEffortMultipliers map[string]float64 `json:"reasoning_effort_multipliers,omitempty"`
	PricingMode                string             `json:"pricing_mode"`
	PriceStatus                string             `json:"price_status"`
	InputPricePerToken         float64            `json:"input_price_per_token,omitempty"`
	ImageInputPricePerToken    float64            `json:"image_input_price_per_token,omitempty"`
	OutputPricePerToken        float64            `json:"output_price_per_token,omitempty"`
	CacheWritePricePerToken    float64            `json:"cache_write_price_per_token,omitempty"`
	CacheWrite1hPricePerToken  float64            `json:"cache_write_1h_price_per_token,omitempty"`
	// CacheWrite12hPricePerToken 为 OpenAI 12 小时缓存写入单价；缺省表示未单独定价，显式 0 会输出。
	CacheWrite12hPricePerToken     *float64                          `json:"cache_write_12h_price_per_token,omitempty"`
	CacheReadPricePerToken         float64                           `json:"cache_read_price_per_token,omitempty"`
	ImageOutputPricePerToken       float64                           `json:"image_output_price_per_token,omitempty"`
	FastInputPricePerToken         float64                           `json:"fast_input_price_per_token,omitempty"`
	FastImageInputPricePerToken    float64                           `json:"fast_image_input_price_per_token,omitempty"`
	FastOutputPricePerToken        float64                           `json:"fast_output_price_per_token,omitempty"`
	FastCacheWritePricePerToken    float64                           `json:"fast_cache_write_price_per_token,omitempty"`
	FastCacheWrite1hPricePerToken  float64                           `json:"fast_cache_write_1h_price_per_token,omitempty"`
	FastCacheWrite12hPricePerToken *float64                          `json:"fast_cache_write_12h_price_per_token,omitempty"`
	FastCacheReadPricePerToken     float64                           `json:"fast_cache_read_price_per_token,omitempty"`
	FastImageOutputPricePerToken   float64                           `json:"fast_image_output_price_per_token,omitempty"`
	ContextIntervals               []ModelMarketplacePricingInterval `json:"context_intervals,omitempty"`
	ImagePrice1K                   float64                           `json:"image_price_1k,omitempty"`
	ImagePrice2K                   float64                           `json:"image_price_2k,omitempty"`
	ImagePrice4K                   float64                           `json:"image_price_4k,omitempty"`
	ImagePrice8K                   float64                           `json:"image_price_8k,omitempty"`
	VideoPrices                    []ModelMarketplaceVideoPrice      `json:"video_prices,omitempty"`
	VideoImageInputPricing         *service.VideoImageInputPricing   `json:"video_image_input_pricing,omitempty"`
	VideoFallbackPrice             *float64                          `json:"video_fallback_price,omitempty"`
	VideoFallbackPricing           *ModelMarketplaceVideoPrice       `json:"video_fallback_pricing,omitempty"`
	VideoTokenPrepay               *service.VideoTokenPrepayConfig   `json:"video_token_prepay,omitempty"`
	AudioPrice                     *ModelMarketplaceAudioPrice       `json:"audio_price,omitempty"`
}

// ModelMarketplaceAudioPrice 明确连续计量单位；零价必须输出，不能显示成未知价格。
type ModelMarketplaceAudioPrice struct {
	Mode  string  `json:"mode"`
	Price float64 `json:"price"`
	Unit  string  `json:"unit"`
}

// ModelMarketplaceVideoPrice 的零价格不可省略，避免免费档位在前端被误判为未定价。
type ModelMarketplaceVideoPrice struct {
	Resolution        string  `json:"resolution"`
	HasReferenceVideo *bool   `json:"has_reference_video,omitempty"`
	Price             float64 `json:"price"`
	Unit              string  `json:"unit"`
	// 显式 null 表示本档关闭，前端不得回退继承其它档位的模型级配置。
	VideoImageInputPricing *service.VideoImageInputPricing `json:"video_image_input_pricing"`
	VideoTokenPrepay       *service.VideoTokenPrepayConfig `json:"video_token_prepay"`
}

// ModelMarketplacePricingInterval 是前端模型广场展示用的上下文区间价格。
type ModelMarketplacePricingInterval struct {
	// 按次模式必须向客户端返回零价，避免被误判成未配置。
	PerRequestPrice                *float64 `json:"per_request_price,omitempty"`
	MinTokens                      int      `json:"min_tokens"`
	MaxTokens                      *int     `json:"max_tokens,omitempty"`
	InputPricePerToken             float64  `json:"input_price_per_token,omitempty"`
	ImageInputPricePerToken        float64  `json:"image_input_price_per_token,omitempty"`
	OutputPricePerToken            float64  `json:"output_price_per_token,omitempty"`
	CacheWritePricePerToken        float64  `json:"cache_write_price_per_token,omitempty"`
	CacheWrite1hPricePerToken      float64  `json:"cache_write_1h_price_per_token,omitempty"`
	CacheWrite12hPricePerToken     *float64 `json:"cache_write_12h_price_per_token,omitempty"`
	CacheReadPricePerToken         float64  `json:"cache_read_price_per_token,omitempty"`
	ImageOutputPricePerToken       float64  `json:"image_output_price_per_token,omitempty"`
	FastInputPricePerToken         float64  `json:"fast_input_price_per_token,omitempty"`
	FastImageInputPricePerToken    float64  `json:"fast_image_input_price_per_token,omitempty"`
	FastOutputPricePerToken        float64  `json:"fast_output_price_per_token,omitempty"`
	FastCacheWritePricePerToken    float64  `json:"fast_cache_write_price_per_token,omitempty"`
	FastCacheWrite1hPricePerToken  float64  `json:"fast_cache_write_1h_price_per_token,omitempty"`
	FastCacheWrite12hPricePerToken *float64 `json:"fast_cache_write_12h_price_per_token,omitempty"`
	FastCacheReadPricePerToken     float64  `json:"fast_cache_read_price_per_token,omitempty"`
	FastImageOutputPricePerToken   float64  `json:"fast_image_output_price_per_token,omitempty"`
}

type ModelMarketplaceModel struct {
	ModelDescription string                          `json:"model_description,omitempty"`
	ID               string                          `json:"id"`
	DisplayName      string                          `json:"display_name"`
	Pricing          ModelMarketplacePricing         `json:"pricing"`
	InputModalities  []string                        `json:"input_modalities,omitempty"`
	OutputModalities []string                        `json:"output_modalities,omitempty"`
	VideoEndpoints   []ModelMarketplaceVideoEndpoint `json:"video_endpoints,omitempty"`
}

// ModelMarketplaceVideoEndpoint 只向客户端公开本站可调用的创建路径。
type ModelMarketplaceVideoEndpoint struct {
	Method   string `json:"method"`
	Path     string `json:"path"`
	Protocol string `json:"protocol"`
}

type ModelMarketplaceCapacity struct {
	ConcurrencyUsed int `json:"concurrency_used"`
	ConcurrencyMax  int `json:"concurrency_max"`
	SessionsUsed    int `json:"sessions_used"`
	SessionsMax     int `json:"sessions_max"`
	RPMUsed         int `json:"rpm_used"`
	RPMMax          int `json:"rpm_max"`
}

type ModelMarketplaceAvailabilityDay struct {
	Date             string   `json:"date"`
	SuccessCount     int64    `json:"success_count"`
	TotalCount       int64    `json:"total_count"`
	AvailabilityRate *float64 `json:"availability_rate,omitempty"`
}

type ModelMarketplaceAvailability struct {
	WindowDays       int                               `json:"window_days"`
	BucketMinutes    int                               `json:"bucket_minutes"`
	SuccessCount     int64                             `json:"success_count"`
	TotalCount       int64                             `json:"total_count"`
	AvailabilityRate *float64                          `json:"availability_rate,omitempty"`
	LastStatus       string                            `json:"last_status,omitempty"`
	LastCheckedAt    *time.Time                        `json:"last_checked_at,omitempty"`
	Days             []ModelMarketplaceAvailabilityDay `json:"days"`
}

type ModelMarketplaceGroup struct {
	ID                            int64                         `json:"id"`
	Name                          string                        `json:"name"`
	Description                   string                        `json:"description"`
	Platform                      string                        `json:"platform"`
	DisplayBrand                  string                        `json:"display_brand"`
	SortOrder                     int                           `json:"sort_order"`
	RateMultiplier                float64                       `json:"rate_multiplier"`
	ImageRateIndependent          bool                          `json:"image_rate_independent"`
	ImageSubscriptionRatePriority bool                          `json:"image_subscription_rate_priority"`
	ImageRateMultiplier           float64                       `json:"image_rate_multiplier"`
	OfficialPriceRatio            *float64                      `json:"official_price_ratio,omitempty"`
	OfficialPriceRMBEquivalent    *float64                      `json:"official_price_rmb_equivalent,omitempty"`
	Capacity                      *ModelMarketplaceCapacity     `json:"capacity,omitempty"`
	Availability                  *ModelMarketplaceAvailability `json:"availability,omitempty"`
	ModelCount                    int                           `json:"model_count"`
	Models                        []ModelMarketplaceModel       `json:"models"`
}

// ModelMarketplaceGroupsFromService 按请求语言翻译展示字段，不改变模型与定价。
func ModelMarketplaceGroupsFromService(groups []service.ModelMarketplaceGroup, languages ...string) []ModelMarketplaceGroup {
	language := ""
	if len(languages) > 0 {
		language = languages[0]
	}
	out := make([]ModelMarketplaceGroup, 0, len(groups))
	for _, group := range groups {
		name, description := group.I18n.Localize(language, group.Name, group.Description)
		models := make([]ModelMarketplaceModel, 0, len(group.Models))
		for _, model := range group.Models {
			endpoints := make([]ModelMarketplaceVideoEndpoint, 0, len(model.VideoEndpoints))
			for _, endpoint := range model.VideoEndpoints {
				endpoints = append(endpoints, ModelMarketplaceVideoEndpoint{Method: endpoint.Method, Path: endpoint.Path, Protocol: endpoint.Protocol})
			}
			models = append(models, ModelMarketplaceModel{
				ID:               model.ID,
				DisplayName:      model.DisplayName,
				ModelDescription: model.ModelDescription,
				Pricing:          modelMarketplacePricingFromService(model.Pricing),
				InputModalities:  model.InputModalities,
				OutputModalities: model.OutputModalities,
				VideoEndpoints:   endpoints,
			})
		}

		out = append(out, ModelMarketplaceGroup{
			ID:                            group.ID,
			Name:                          name,
			Description:                   description,
			Platform:                      group.Platform,
			DisplayBrand:                  group.DisplayBrand,
			SortOrder:                     group.SortOrder,
			RateMultiplier:                group.RateMultiplier,
			ImageRateIndependent:          group.ImageRateIndependent,
			ImageSubscriptionRatePriority: group.ImageSubscriptionRatePriority,
			ImageRateMultiplier:           group.ImageRateMultiplier,
			OfficialPriceRatio:            group.OfficialPriceRatio,
			OfficialPriceRMBEquivalent:    group.OfficialPriceRMBEquivalent,
			Capacity:                      modelMarketplaceCapacityFromService(group.Capacity),
			Availability:                  modelMarketplaceAvailabilityFromService(group.Availability),
			ModelCount:                    group.ModelCount,
			Models:                        models,
		})
	}

	return out
}

// modelMarketplaceAvailabilityFromService 将主动可用性摘要转换为公开 DTO。
func modelMarketplaceAvailabilityFromService(availability *service.GroupAvailabilitySummary) *ModelMarketplaceAvailability {
	if availability == nil {
		return nil
	}
	days := make([]ModelMarketplaceAvailabilityDay, 0, len(availability.Days))
	for _, day := range availability.Days {
		days = append(days, ModelMarketplaceAvailabilityDay{
			Date:             day.Date,
			SuccessCount:     day.SuccessCount,
			TotalCount:       day.TotalCount,
			AvailabilityRate: day.AvailabilityRate,
		})
	}
	return &ModelMarketplaceAvailability{
		WindowDays:       availability.WindowDays,
		BucketMinutes:    availability.BucketMinutes,
		SuccessCount:     availability.SuccessCount,
		TotalCount:       availability.TotalCount,
		AvailabilityRate: availability.AvailabilityRate,
		LastStatus:       availability.LastStatus,
		LastCheckedAt:    availability.LastCheckedAt,
		Days:             days,
	}
}

// modelMarketplaceCapacityFromService 将分组容量快照转换为公开 DTO。
func modelMarketplaceCapacityFromService(capacity *service.GroupCapacitySummary) *ModelMarketplaceCapacity {
	if capacity == nil {
		return nil
	}
	return &ModelMarketplaceCapacity{
		ConcurrencyUsed: capacity.ConcurrencyUsed,
		ConcurrencyMax:  capacity.ConcurrencyMax,
		SessionsUsed:    capacity.SessionsUsed,
		SessionsMax:     capacity.SessionsMax,
		RPMUsed:         capacity.RPMUsed,
		RPMMax:          capacity.RPMMax,
	}
}

// modelMarketplacePricingFromService 将服务层价格快照转换为接口 DTO。
func modelMarketplacePricingFromService(pricing service.ModelDisplayPricing) ModelMarketplacePricing {
	var audioPrice *ModelMarketplaceAudioPrice
	if pricing.AudioPrice != nil {
		audioPrice = &ModelMarketplaceAudioPrice{Mode: pricing.AudioPrice.Mode, Price: pricing.AudioPrice.Price, Unit: pricing.AudioPrice.Unit}
	}
	videoPrices := make([]ModelMarketplaceVideoPrice, 0, len(pricing.VideoPrices))
	for _, price := range pricing.VideoPrices {
		videoPrices = append(videoPrices, modelMarketplaceVideoPriceFromService(price))
	}
	var videoFallbackPricing *ModelMarketplaceVideoPrice
	if pricing.VideoFallbackPricing != nil {
		fallback := modelMarketplaceVideoPriceFromService(*pricing.VideoFallbackPricing)
		videoFallbackPricing = &fallback
	}
	intervals := make([]ModelMarketplacePricingInterval, 0, len(pricing.ContextIntervals))
	for _, interval := range pricing.ContextIntervals {
		intervals = append(intervals, ModelMarketplacePricingInterval{
			PerRequestPrice:                interval.PerRequestPrice,
			MinTokens:                      interval.MinTokens,
			MaxTokens:                      interval.MaxTokens,
			InputPricePerToken:             interval.InputPricePerToken,
			ImageInputPricePerToken:        interval.ImageInputPricePerToken,
			OutputPricePerToken:            interval.OutputPricePerToken,
			CacheWritePricePerToken:        interval.CacheWritePricePerToken,
			CacheWrite1hPricePerToken:      interval.CacheWrite1hPricePerToken,
			CacheWrite12hPricePerToken:     interval.CacheWrite12hPricePerToken,
			CacheReadPricePerToken:         interval.CacheReadPricePerToken,
			ImageOutputPricePerToken:       interval.ImageOutputPricePerToken,
			FastInputPricePerToken:         interval.FastInputPricePerToken,
			FastImageInputPricePerToken:    interval.FastImageInputPricePerToken,
			FastOutputPricePerToken:        interval.FastOutputPricePerToken,
			FastCacheWritePricePerToken:    interval.FastCacheWritePricePerToken,
			FastCacheWrite1hPricePerToken:  interval.FastCacheWrite1hPricePerToken,
			FastCacheWrite12hPricePerToken: interval.FastCacheWrite12hPricePerToken,
			FastCacheReadPricePerToken:     interval.FastCacheReadPricePerToken,
			FastImageOutputPricePerToken:   interval.FastImageOutputPricePerToken,
		})
	}

	return ModelMarketplacePricing{
		PerRequestPrice:                pricing.PerRequestPrice,
		ReasoningEffortMultipliers:     pricing.ReasoningEffortMultipliers,
		PricingMode:                    pricing.PricingMode,
		PriceStatus:                    pricing.PriceStatus,
		InputPricePerToken:             pricing.InputPricePerToken,
		ImageInputPricePerToken:        pricing.ImageInputPricePerToken,
		OutputPricePerToken:            pricing.OutputPricePerToken,
		CacheWritePricePerToken:        pricing.CacheWritePricePerToken,
		CacheWrite1hPricePerToken:      pricing.CacheWrite1hPricePerToken,
		CacheWrite12hPricePerToken:     pricing.CacheWrite12hPricePerToken,
		CacheReadPricePerToken:         pricing.CacheReadPricePerToken,
		ImageOutputPricePerToken:       pricing.ImageOutputPricePerToken,
		FastInputPricePerToken:         pricing.FastInputPricePerToken,
		FastImageInputPricePerToken:    pricing.FastImageInputPricePerToken,
		FastOutputPricePerToken:        pricing.FastOutputPricePerToken,
		FastCacheWritePricePerToken:    pricing.FastCacheWritePricePerToken,
		FastCacheWrite1hPricePerToken:  pricing.FastCacheWrite1hPricePerToken,
		FastCacheWrite12hPricePerToken: pricing.FastCacheWrite12hPricePerToken,
		FastCacheReadPricePerToken:     pricing.FastCacheReadPricePerToken,
		FastImageOutputPricePerToken:   pricing.FastImageOutputPricePerToken,
		ContextIntervals:               intervals,
		ImagePrice1K:                   pricing.ImagePrice1K,
		ImagePrice2K:                   pricing.ImagePrice2K,
		ImagePrice4K:                   pricing.ImagePrice4K,
		ImagePrice8K:                   pricing.ImagePrice8K,
		VideoPrices:                    videoPrices,
		VideoImageInputPricing:         pricing.VideoImageInputPricing.Clone(),
		VideoFallbackPrice:             (service.ChannelModelPricing{VideoFallbackPrice: pricing.VideoFallbackPrice}).Clone().VideoFallbackPrice,
		VideoFallbackPricing:           videoFallbackPricing,
		VideoTokenPrepay:               pricing.VideoTokenPrepay.Clone(),
		AudioPrice:                     audioPrice,
	}
}

// modelMarketplaceVideoPriceFromService 深拷贝逐档合同，保持公开快照与服务缓存隔离。
func modelMarketplaceVideoPriceFromService(price service.ModelDisplayVideoPrice) ModelMarketplaceVideoPrice {
	var hasReference *bool
	if price.HasReferenceVideo != nil {
		value := *price.HasReferenceVideo
		hasReference = &value
	}
	return ModelMarketplaceVideoPrice{Resolution: price.Resolution, HasReferenceVideo: hasReference, Price: price.Price, Unit: price.Unit,
		VideoImageInputPricing: price.VideoImageInputPricing.Clone(), VideoTokenPrepay: price.VideoTokenPrepay.Clone()}
}

func ModelMarketplaceStatsFromService(stats *service.DashboardPublicStats) ModelMarketplaceStats {
	return ModelMarketplaceStats{
		TodayTokens: stats.TodayTokens,
		TotalTokens: stats.TotalTokens,
		TotalUsers:  stats.TotalUsers,
	}
}
