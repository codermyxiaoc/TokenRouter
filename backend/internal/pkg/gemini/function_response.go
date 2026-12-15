package gemini

import (
	"strconv"
	"strings"
)

// SupportsMultimodalFunctionResponses 判断当前模型是否支持函数响应内的图片。
func SupportsMultimodalFunctionResponses(model string) bool {
	model = strings.TrimPrefix(model, "models/")
	version, ok := strings.CutPrefix(model, "gemini-")
	if !ok {
		return false
	}
	major, _, _ := strings.Cut(version, "-")
	major, _, _ = strings.Cut(major, ".")
	n, err := strconv.Atoi(major)
	return err == nil && n >= 3
}
