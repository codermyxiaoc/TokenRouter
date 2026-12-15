package service

import (
	"fmt"
	"strconv"
	"strings"

	infraerrors "github.com/TokenFlux/TokenRouter/internal/pkg/errors"
	"github.com/TokenFlux/TokenRouter/internal/pkg/openai_compat"
)

// bulkOpenAISettings 描述批量 OpenAI API Key 配置中需要统一校验的字段。
type bulkOpenAISettings struct {
	tierOverride            bool
	workloadCapabilities    bool
	textRouteMode           bool
	continuationSupported   bool
	capabilitiesIncludeText bool
	forcedTextRoute         bool
}

func (s bulkOpenAISettings) any() bool {
	return s.tierOverride || s.workloadCapabilities || s.textRouteMode || s.continuationSupported
}

// normalizeBulkOpenAISettings 严格校验批量配置，避免部分账号写入无法路由的组合。
// long-context 计费开关不属于 fork 的账号配置，因此这里不会识别或生成该字段。
func normalizeBulkOpenAISettings(input *BulkUpdateAccountsInput) (bulkOpenAISettings, error) {
	var settings bulkOpenAISettings
	if input == nil {
		return settings, nil
	}

	_, settings.tierOverride = input.Extra[OpenAIIgnoreDefaultServiceTierDowngradeExtraKey]
	if raw, exists := input.Credentials[openAIWorkloadCapabilitiesCredentialKey]; exists {
		settings.workloadCapabilities = true
		includeText, err := validateBulkOpenAIWorkloadCapabilities(raw)
		if err != nil {
			return settings, err
		}
		settings.capabilitiesIncludeText = includeText
	}
	if raw, exists := input.Credentials[legacyOpenAICapabilitiesCredentialKey]; exists {
		settings.workloadCapabilities = true
		includeText, err := validateBulkOpenAIWorkloadCapabilities(raw)
		if err != nil {
			return settings, err
		}
		settings.capabilitiesIncludeText = includeText
	}

	if raw, exists := input.Extra[openai_compat.ExtraKeyTextRouteMode]; exists {
		settings.textRouteMode = true
		forced, err := validateBulkOpenAITextRouteMode(raw, false)
		if err != nil {
			return settings, err
		}
		settings.forcedTextRoute = forced
	}
	if raw, exists := input.Extra[legacyOpenAIResponsesModeExtraKey]; exists {
		settings.textRouteMode = true
		forced, err := validateBulkOpenAITextRouteMode(raw, true)
		if err != nil {
			return settings, err
		}
		settings.forcedTextRoute = forced
	}
	if raw, exists := input.Extra[openai_compat.ExtraKeyResponsesContinuationSupported]; exists {
		settings.continuationSupported = true
		if err := validateBulkOpenAIResponsesContinuationSupported(raw); err != nil {
			return settings, err
		}
	}

	if settings.workloadCapabilities && !settings.capabilitiesIncludeText {
		if settings.forcedTextRoute {
			return settings, infraerrors.BadRequest(
				"OPENAI_TEXT_ROUTE_MODE_INVALID",
				"a forced text route requires the text_generation workload capability",
			)
		}
		if input.Extra == nil {
			input.Extra = make(map[string]any, 1)
		}
		// 仅保留非文本能力时清除旧的强制文本路由，避免账号仍被选中转发文本请求。
		input.Extra[openai_compat.ExtraKeyTextRouteMode] = string(openai_compat.TextRouteModePreserveClientProtocol)
		settings.textRouteMode = true
	}
	return settings, nil
}

func validateBulkOpenAIWorkloadCapabilities(raw any) (bool, error) {
	if raw == nil {
		return true, nil
	}
	selected := make(map[string]bool, 3)
	add := func(value string) error {
		switch strings.ToLower(strings.TrimSpace(value)) {
		case string(OpenAIEndpointCapabilityTextGeneration), "chat_completions":
			selected[string(OpenAIEndpointCapabilityTextGeneration)] = true
		case string(OpenAIEndpointCapabilityEmbeddings):
			selected[string(OpenAIEndpointCapabilityEmbeddings)] = true
		case string(OpenAIEndpointCapabilitySeedance):
			selected[string(OpenAIEndpointCapabilitySeedance)] = true
		default:
			return invalidBulkOpenAIWorkloadCapabilities()
		}
		return nil
	}

	switch typed := raw.(type) {
	case []any:
		for _, item := range typed {
			value, ok := item.(string)
			if !ok {
				return false, invalidBulkOpenAIWorkloadCapabilities()
			}
			if err := add(value); err != nil {
				return false, err
			}
		}
	case []string:
		for _, value := range typed {
			if err := add(value); err != nil {
				return false, err
			}
		}
	case map[string]any:
		for key, value := range typed {
			selectedValue, ok := value.(bool)
			if !ok {
				return false, invalidBulkOpenAIWorkloadCapabilities()
			}
			if !selectedValue {
				continue
			}
			if err := add(key); err != nil {
				return false, err
			}
		}
	case map[string]bool:
		for key, selectedValue := range typed {
			if !selectedValue {
				continue
			}
			if err := add(key); err != nil {
				return false, err
			}
		}
	default:
		return false, invalidBulkOpenAIWorkloadCapabilities()
	}
	if len(selected) == 0 {
		return false, invalidBulkOpenAIWorkloadCapabilities()
	}
	return selected[string(OpenAIEndpointCapabilityTextGeneration)], nil
}

func invalidBulkOpenAIWorkloadCapabilities() error {
	return infraerrors.BadRequest(
		"OPENAI_WORKLOAD_CAPABILITIES_INVALID",
		"openai_workload_capabilities must contain one or more of text_generation, embeddings, seedance",
	)
}

func validateBulkOpenAITextRouteMode(raw any, legacy bool) (bool, error) {
	if raw == nil {
		return false, nil
	}
	mode, ok := raw.(string)
	if !ok {
		return false, invalidBulkOpenAITextRouteMode()
	}
	if legacy && mode == "auto" {
		return false, nil
	}
	switch openai_compat.TextRouteMode(mode) {
	case openai_compat.TextRouteModeForceResponses, openai_compat.TextRouteModeForceChatCompletions:
		return true, nil
	case openai_compat.TextRouteModePreserveClientProtocol:
		return false, nil
	default:
		return false, invalidBulkOpenAITextRouteMode()
	}
}

func invalidBulkOpenAITextRouteMode() error {
	return infraerrors.BadRequest(
		"OPENAI_TEXT_ROUTE_MODE_INVALID",
		"openai_text_route_mode must be preserve_client_protocol, force_responses, force_chat_completions, or null",
	)
}

func validateBulkOpenAIResponsesContinuationSupported(raw any) error {
	if raw == nil {
		return nil
	}
	if _, ok := raw.(bool); !ok {
		return infraerrors.BadRequest(
			"OPENAI_RESPONSES_CONTINUATION_INVALID",
			"openai_responses_continuation_supported must be a boolean or null",
		)
	}
	return nil
}

// validateBulkOpenAISettingsTargets 在任何批量写入前检查所有目标，避免漏查 ID 或混入非 API Key。
func validateBulkOpenAISettingsTargets(input *BulkUpdateAccountsInput, settings bulkOpenAISettings, targetsByID map[int64]*Account) error {
	if input == nil || !settings.any() {
		return nil
	}
	for _, accountID := range input.AccountIDs {
		account, ok := targetsByID[accountID]
		if !ok || account == nil {
			return invalidBulkOpenAITarget(accountID, "account does not exist")
		}
		if !isOpenAIAPIKeyAccount(account) {
			return invalidBulkOpenAITarget(accountID, "workload capabilities, text route and continuation settings require an OpenAI API-key account")
		}
		if settings.tierOverride {
			// 批量改地址时按本次提交后的地址验证，任一账号不满足则整批拒绝。
			target := &Account{Platform: account.Platform, Type: account.Type, Credentials: account.Credentials}
			if _, changed := input.Credentials["base_url"]; changed {
				target.Credentials = input.Credentials
			}
			if err := validateTierOverride(target, input.Extra); err != nil {
				return invalidBulkOpenAITarget(accountID, err.Error())
			}
		}
		if settings.forcedTextRoute && !settings.capabilitiesIncludeText && !account.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityTextGeneration) {
			return invalidBulkOpenAITarget(accountID, "a forced text route requires the text_generation workload capability")
		}
	}
	return nil
}

func invalidBulkOpenAITarget(accountID int64, message string) error {
	return infraerrors.BadRequest(
		"OPENAI_CONFIGURATION_TARGET_INVALID",
		fmt.Sprintf("account %d: %s", accountID, message),
	).WithMetadata(map[string]string{"account_id": strconv.FormatInt(accountID, 10)})
}
