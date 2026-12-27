package handler

import (
	"strings"
	"unsafe"

	"github.com/tidwall/gjson"
)

// 仅供入口同步读取。读体层已拒绝重复的路由和会话字段，此处不替代唯一性校验。
type openAIResponsesIngressFields struct {
	Model                     string
	ModelValid                bool
	Stream                    bool
	StreamValid               bool
	ServiceTier               gjson.Result
	PreviousResponseID        string
	ReasoningEffort           string
	ReasoningEffortTop        string
	OutputConfigEffort        string
	HasExperimentalPersistent bool
}

// parseOpenAIResponsesIngressFields 单次只读扫描 /v1/responses 顶层入口字段，
// 提取出的字符串全部 clone 断开对原始请求体的引用；ServiceTier 仅在本次同步校验期间使用。
func parseOpenAIResponsesIngressFields(body []byte) openAIResponsesIngressFields {
	fields := openAIResponsesIngressFields{StreamValid: true}
	if len(body) == 0 {
		return fields
	}
	root := gjson.Parse(unsafe.String(unsafe.SliceData(body), len(body)))
	if !root.IsObject() {
		return fields
	}
	const (
		seenModel uint8 = 1 << iota
		seenStream
		seenServiceTier
		seenPrevRespID
		seenReasoning
		seenReasoningTop
		seenOutputConfig
		seenAll = seenModel | seenStream | seenServiceTier | seenPrevRespID |
			seenReasoning | seenReasoningTop | seenOutputConfig
	)
	var seen uint8
	root.ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "model":
			if seen&seenModel == 0 {
				seen |= seenModel
				if value.Type == gjson.String && value.String() != "" {
					fields.ModelValid = true
					fields.Model = strings.Clone(value.String())
				}
			}
		case "stream":
			if seen&seenStream == 0 {
				seen |= seenStream
				if value.Type != gjson.True && value.Type != gjson.False {
					fields.StreamValid = false
				} else {
					fields.Stream = value.Bool()
				}
			}
		case "service_tier":
			if seen&seenServiceTier == 0 {
				seen |= seenServiceTier
				fields.ServiceTier = value
			}
		case "previous_response_id":
			if seen&seenPrevRespID == 0 {
				seen |= seenPrevRespID
				fields.PreviousResponseID = strings.Clone(strings.TrimSpace(value.String()))
			}
		case "reasoning":
			fields.HasExperimentalPersistent = value.Get("experimental.persistent").IsObject()
			if seen&seenReasoning == 0 {
				if effort := value.Get("effort"); effort.Exists() {
					seen |= seenReasoning
					fields.ReasoningEffort = strings.Clone(strings.TrimSpace(effort.String()))
				}
			}
		case "reasoning_effort":
			if seen&seenReasoningTop == 0 {
				seen |= seenReasoningTop
				fields.ReasoningEffortTop = strings.Clone(strings.TrimSpace(value.String()))
			}
		case "output_config":
			if seen&seenOutputConfig == 0 {
				if effort := value.Get("effort"); effort.Exists() {
					seen |= seenOutputConfig
					fields.OutputConfigEffort = strings.Clone(strings.TrimSpace(effort.String()))
				}
			}
		}
		return seen != seenAll
	})
	return fields
}
