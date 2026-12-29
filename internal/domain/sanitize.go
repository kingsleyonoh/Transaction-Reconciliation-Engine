package domain

import (
	"regexp"
	"strings"
)

var (
	// Matches URL credentials: scheme://user:pass@host or scheme://:pass@host
	urlCredsPattern = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@]*):([^/\s@]+)@`)

	// Matches Bearer / Basic authorization tokens.
	authHeaderPattern = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=-]+`)

	// Matches Stripe secret / restricted API keys.
	stripeKeyPattern = regexp.MustCompile(`\b([sr]k_(?:live|test)_[A-Za-z0-9]{8,})\b`)

	// Matches key=value, key: value, and JSON/quoted "key": "value" secret assignments in error/log strings.
	kvSecretPattern = regexp.MustCompile(`(?i)(["']?)\b(api[_-]?key|password|passwd|client[_-]?secret|access[_-]?token|refresh[_-]?token|secret[_-]?key|x-api-key)\b(["']?)\s*([=:])\s*("(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s,;}\]"']+)`)
)

// RedactSecrets masks credentials, API keys, and auth tokens from free-form text
// such as error messages, URLs, and log strings.
func RedactSecrets(s string) string {
	if s == "" {
		return s
	}
	out := urlCredsPattern.ReplaceAllString(s, "${1}:[REDACTED]@")
	out = authHeaderPattern.ReplaceAllString(out, "${1} [REDACTED]")
	out = stripeKeyPattern.ReplaceAllString(out, "[REDACTED_STRIPE_KEY]")
	out = kvSecretPattern.ReplaceAllStringFunc(out, func(match string) string {
		parts := kvSecretPattern.FindStringSubmatch(match)
		if len(parts) < 6 {
			return "[REDACTED]"
		}
		val := parts[5]
		redactedVal := "[REDACTED]"
		if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
			redactedVal = `"[REDACTED]"`
		} else if len(val) >= 2 && val[0] == '\'' && val[len(val)-1] == '\'' {
			redactedVal = `'[REDACTED]'`
		}
		return parts[1] + parts[2] + parts[3] + parts[4] + redactedVal
	})
	return out
}

// SanitizeAndTruncate redacts secrets and limits length for safe logging/storage.
func SanitizeAndTruncate(s string, maxLen int) string {
	cleaned := strings.TrimSpace(RedactSecrets(s))
	if maxLen > 0 && len(cleaned) > maxLen {
		return cleaned[:maxLen] + "...(truncated)"
	}
	return cleaned
}
