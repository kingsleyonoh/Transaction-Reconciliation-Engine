package observability

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/kingsleyonoh/transaction-reconciliation-engine/internal/domain"
)

// sentryInitialized tracks whether Sentry was successfully initialized.
var sentryInitialized bool

// InitSentry configures the Sentry SDK. If dsn is empty, initialization is
// skipped silently (useful in dev environments).
func InitSentry(dsn string) error {
	if dsn == "" {
		sentryInitialized = false
		return nil
	}

	err := sentry.Init(sentry.ClientOptions{
		Dsn:              dsn,
		TracesSampleRate: 0.2,
		BeforeSend:       scrubSentryEvent,
	})
	if err != nil {
		return fmt.Errorf("sentry init: %s", domain.RedactSecrets(err.Error()))
	}
	sentryInitialized = true
	return nil
}

// scrubSentryEvent strips sensitive headers and masks secrets before events leave the process.
func scrubSentryEvent(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
	if event == nil {
		return nil
	}
	event.Message = domain.RedactSecrets(event.Message)
	for i := range event.Exception {
		event.Exception[i].Value = domain.RedactSecrets(event.Exception[i].Value)
	}
	if event.Request != nil {
		for k := range event.Request.Headers {
			lk := strings.ToLower(k)
			if lk == "authorization" || lk == "x-api-key" || lk == "cookie" || lk == "set-cookie" {
				event.Request.Headers[k] = "[REDACTED]"
			}
		}
		event.Request.Cookies = ""
	}
	return event
}

// CaptureError sends an error event to Sentry with optional string tags.
// Safe to call even if Sentry was not initialized.
func CaptureError(err error, tags map[string]string) {
	if err == nil || !sentryInitialized {
		return
	}
	sentry.WithScope(func(scope *sentry.Scope) {
		for k, v := range tags {
			scope.SetTag(k, domain.RedactSecrets(v))
		}
		sentry.CaptureException(err)
	})
}

// Flush drains the Sentry event buffer. Call before application exit.
func Flush() {
	if sentryInitialized {
		sentry.Flush(2 * time.Second)
	}
}

// RecoveryMiddleware catches panics, returns HTTP 500, and reports to Sentry.
func RecoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rv := recover(); rv != nil {
				if sentryInitialized {
					sentry.CurrentHub().Recover(rv)
				}
				w.WriteHeader(http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}
