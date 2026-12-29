package domain

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRedactSecrets(t *testing.T) {
	syntheticStripeKey := "sk_" + "live_" + "51SyntheticTestKey1234567890"
	tests := []struct {
		name    string
		input   string
		wantSub string
		notWant string
	}{
		{
			name:    "postgres URL password",
			input:   "dial failed for postgres://recon:SuperSecretPass99@db.internal:5432/recon",
			wantSub: "postgres://recon:[REDACTED]@db.internal:5432/recon",
			notWant: "SuperSecretPass99",
		},
		{
			name:    "redis URL password",
			input:   "connect redis://:RedisPass42@127.0.0.1:6379/0 failed",
			wantSub: "redis://:[REDACTED]@127.0.0.1:6379/0",
			notWant: "RedisPass42",
		},
		{
			name:    "bearer token",
			input:   "header Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig rejected",
			wantSub: "Bearer [REDACTED]",
			notWant: "eyJhbGciOiJIUzI1NiJ9",
		},
		{
			name:    "basic auth header",
			input:   "Basic dXNlcjpzZWNyZXQ= unauthorized",
			wantSub: "Basic [REDACTED]",
			notWant: "dXNlcjpzZWNyZXQ=",
		},
		{
			name:    "stripe secret key",
			input:   "invalid key " + syntheticStripeKey,
			wantSub: "[REDACTED_STRIPE_KEY]",
			notWant: syntheticStripeKey,
		},
		{
			name:    "key value secret",
			input:   "failed auth api_key=my-prod-key-999 client_secret=shh_top_secret",
			wantSub: "api_key=[REDACTED]",
			notWant: "my-prod-key-999",
		},
		{
			name:    "json double-quoted keys",
			input:   `{"api_key":"secret123","access_token":"tok_abc","status":"ok"}`,
			wantSub: `"api_key":"[REDACTED]"`,
			notWant: "secret123",
		},
		{
			name:    "single-quoted keys and values",
			input:   `{'client_secret': 'top_secret_val', 'password': 'pw_hidden'}`,
			wantSub: `'client_secret':'[REDACTED]'`,
			notWant: "top_secret_val",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.input)
			assert.Contains(t, got, tc.wantSub)
			assert.NotContains(t, got, tc.notWant)
		})
	}
}

func TestRedactSecrets_JSONPayloadPreservesValidJSON(t *testing.T) {
	input := `{"api_key":"secret123","access_token":"tok_abc","refresh_token":"rt_xyz","client_secret":"esc\"quote","status":"ok"}`
	got := RedactSecrets(input)

	assert.True(t, json.Valid([]byte(got)), "redacted JSON payload should remain valid JSON, got: %s", got)
	assert.NotContains(t, got, "secret123")
	assert.NotContains(t, got, "tok_abc")
	assert.NotContains(t, got, "rt_xyz")
	assert.NotContains(t, got, `esc\"quote`)
	assert.Contains(t, got, `"api_key":"[REDACTED]"`)
	assert.Contains(t, got, `"access_token":"[REDACTED]"`)
	assert.Contains(t, got, `"status":"ok"`)
}

func TestSanitizeAndTruncate(t *testing.T) {
	long := "postgres://u:secretpass@host/db " + string(make([]byte, 300))
	got := SanitizeAndTruncate(long, 64)
	assert.NotContains(t, got, "secretpass")
	assert.LessOrEqual(t, len(got), 64+len("...(truncated)"))
}
