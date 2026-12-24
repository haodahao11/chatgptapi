package modelapi

import (
	"fmt"
	"strings"
)

// textValue 统一把可选 JSON 字段转换为干净文本，避免把 nil 展示为 "<nil>"。
func textValue(value any) string {
	if value == nil {
		return ""
	}
	text := strings.TrimSpace(fmt.Sprint(value))
	if text == "<nil>" {
		return ""
	}
	return text
}
