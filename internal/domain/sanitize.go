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

	// Matches key=value or key: value secret assignments in error/log strings.
	kvSecretPattern = regexp.MustCompile(`(?i)\b(api[_-]?key|password|passwd|client[_-]?secret|access[_-]?token|refresh[_-]?token|secret[_-]?key|x-api-key)\s*([=:])\s*("[^"]*"|'[^']*'|[^\s,;]+)`)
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
	out = kvSecretPattern.ReplaceAllString(out, "${1}${2}[REDACTED]")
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
