package admin

import (
	"encoding/json"
	"strconv"
	"strings"
)

// importCredentials 统一解析普通 JSON、CPA、Sub2API 和 Session 导入记录中的凭据。
// 外部服务有时把凭据放在 credentials、credential、tokens 或 auth 子对象中。
func importCredentials(raw map[string]any) map[string]string {
	result := map[string]string{}
	read := func(source map[string]any) {
		aliases := map[string][]string{
			"access_token":  {"access_token", "accessToken", "token"},
			"refresh_token": {"refresh_token", "refreshToken"},
			"id_token":      {"id_token", "idToken"},
		}
		for target, keys := range aliases {
			for _, key := range keys {
				if value := strings.TrimSpace(textValue(source[key])); value != "" {
					result[target] = value
					break
				}
			}
		}
	}
	read(raw)
	for _, key := range []string{"credentials", "credential", "tokens", "auth"} {
		if nested, ok := raw[key].(map[string]any); ok {
			read(nested)
		}
	}
	return result
}

// normalizeImportedAccountData 统一账号导入字段和凭据位置。
func normalizeImportedAccountData(raw map[string]any, restore bool) map[string]any {
	data := make(map[string]any, len(raw)+6)
	for key, value := range raw {
		data[key] = value
	}
	credentials := importCredentials(raw)
	for key, value := range credentials {
		data[key] = value
	}
	if text := strings.ToLower(strings.TrimSpace(textValue(data["type"]))); text == "codex" {
		data["export_type"] = "codex"
		data["source_type"] = "codex"
		delete(data, "type")
	}
	if strings.EqualFold(strings.TrimSpace(textValue(data["export_type"])), "codex") {
		data["source_type"] = "codex"
	}
	if textValue(data["type"]) == "" && textValue(data["plan_type"]) != "" {
		data["type"] = strings.TrimSpace(textValue(data["plan_type"]))
	}
	if !restore {
		delete(data, "management_id")
		delete(data, "access_token_fingerprints")
	}
	return data
}

func importQuotaNumber(value any) (float64, bool) {
	switch current := value.(type) {
	case float64:
		return current, true
	case float32:
		return float64(current), true
	case int:
		return float64(current), true
	case int64:
		return float64(current), true
	case json.Number:
		parsed, err := current.Float64()
		return parsed, err == nil
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(current), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func imageQuotaLimit(item map[string]any) (float64, string, bool) {
	feature := strings.ToLower(strings.TrimSpace(firstText(item, "feature_name", "feature", "name", "type")))
	if feature != "image_gen" && feature != "image_generation" && feature != "image" && feature != "images" {
		return 0, "", false
	}
	remaining, _ := importQuotaNumber(item["remaining"])
	reset := firstText(item, "reset_after", "restore_at", "reset_at")
	if remaining < 0 {
		remaining = 0
	}
	return remaining, reset, true
}
