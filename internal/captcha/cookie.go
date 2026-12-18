package captcha

import "strings"

// ParseCookieHeader splits a Cookie header into name/value pairs.
func ParseCookieHeader(header string) map[string]string {
	cookies := make(map[string]string)
	for _, part := range strings.Split(header, ";") {
		name, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || strings.TrimSpace(name) == "" {
			continue
		}
		cookies[strings.TrimSpace(name)] = strings.TrimSpace(value)
	}
	return cookies
}

// MergeCookieHeader merges two Cookie headers; values in fresh override base by name.
func MergeCookieHeader(base, fresh string) string {
	merged := ParseCookieHeader(base)
	for name, value := range ParseCookieHeader(fresh) {
		merged[name] = value
	}
	if len(merged) == 0 {
		return ""
	}
	parts := make([]string, 0, len(merged))
	for name, value := range merged {
		parts = append(parts, name+"="+value)
	}
	return strings.Join(parts, "; ")
}
