package domain

import (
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
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.input)
			assert.Contains(t, got, tc.wantSub)
			assert.NotContains(t, got, tc.notWant)
		})
	}
}

func TestSanitizeAndTruncate(t *testing.T) {
	long := "postgres://u:secretpass@host/db " + string(make([]byte, 300))
	got := SanitizeAndTruncate(long, 64)
	assert.NotContains(t, got, "secretpass")
	assert.LessOrEqual(t, len(got), 64+len("...(truncated)"))
}
