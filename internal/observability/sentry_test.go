package observability

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getsentry/sentry-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInitSentry_EmptyDSN_Skips(t *testing.T) {
	err := InitSentry("")
	assert.NoError(t, err, "empty DSN should skip initialization without error")
}

func TestInitSentry_InvalidDSN_Error(t *testing.T) {
	err := InitSentry("not-a-valid-dsn")
	assert.Error(t, err, "invalid DSN should return an error")
}

func TestCaptureError_NilSafe(t *testing.T) {
	// CaptureError must not panic even if Sentry was never initialized
	require.NotPanics(t, func() {
		CaptureError(nil, nil)
	})
	require.NotPanics(t, func() {
		CaptureError(assert.AnError, map[string]string{"key": "val"})
	})
}

func TestRecoveryMiddleware_CatchesPanic(t *testing.T) {
	handler := RecoveryMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("test explosion")
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()

	require.NotPanics(t, func() {
		handler.ServeHTTP(rec, req)
	})
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestScrubSentryEvent_RedactsHeadersAndSecrets(t *testing.T) {
	ev := &sentry.Event{
		Message: "failed postgres://recon:TopSecret99@db:5432/recon",
		Exception: []sentry.Exception{
			{Value: "Bearer super_secret_token_abc"},
		},
		Request: &sentry.Request{
			Headers: map[string]string{
				"X-API-Key":     "prod-api-key-999",
				"Authorization": "Bearer super_secret_token_abc",
				"Content-Type":  "application/json",
			},
			Cookies: "session=abc123",
		},
	}

	got := scrubSentryEvent(ev, nil)
	assert.NotContains(t, got.Message, "TopSecret99")
	assert.NotContains(t, got.Exception[0].Value, "super_secret_token_abc")
	assert.Equal(t, "[REDACTED]", got.Request.Headers["X-API-Key"])
	assert.Equal(t, "[REDACTED]", got.Request.Headers["Authorization"])
	assert.Equal(t, "application/json", got.Request.Headers["Content-Type"])
	assert.Empty(t, got.Request.Cookies)
}
