package adapter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStripeAdapter_BackoffRespectsContextCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
	}))
	defer srv.Close()

	a := NewStripeAdapter("sk_test_cancel", srv.URL, srv.Client())
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := a.FetchTransactions(ctx, FetchRequest{
		SourceID: "src-1",
		DateFrom: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		DateTo:   time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC),
	})
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, elapsed, 800*time.Millisecond, "backoff must abort immediately on ctx cancel")
}

func TestStripeAdapter_DuplicateCursorStopsPaginationLoop(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"object": "list",
			"data": [{"id": "txn_same", "amount": 100, "currency": "usd", "type": "charge", "created": 1700000000}],
			"has_more": true
		}`))
	}))
	defer srv.Close()

	a := NewStripeAdapter("sk_test_loop", srv.URL, srv.Client())
	res, err := a.FetchTransactions(context.Background(), FetchRequest{
		SourceID: "src-1",
		DateFrom: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		DateTo:   time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	assert.Equal(t, int32(2), atomic.LoadInt32(&calls), "must terminate when cursor stops advancing")
	assert.Equal(t, 2, res.TotalRecords)
}

func TestStripeAdapter_SanitizesErrorBodySecrets(t *testing.T) {
	syntheticStripeKey := "sk_" + "live_" + "51SyntheticAdapterKey1234567"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("bad request for " + syntheticStripeKey))
	}))
	defer srv.Close()

	a := NewStripeAdapter(syntheticStripeKey, srv.URL, srv.Client())
	_, err := a.FetchTransactions(context.Background(), FetchRequest{
		SourceID: "src-1",
		DateFrom: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		DateTo:   time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC),
	})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), syntheticStripeKey)
	assert.Contains(t, err.Error(), "[REDACTED_STRIPE_KEY]")
}

func TestStripeAdapter_OversizedResponseBodyRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(strings.Repeat("x", int(maxAdapterResponseBytes)+1024)))
	}))
	defer srv.Close()

	a := NewStripeAdapter("sk_test_big", srv.URL, srv.Client())
	_, err := a.FetchTransactions(context.Background(), FetchRequest{
		SourceID: "src-1",
		DateFrom: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		DateTo:   time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeded maximum allowed size")
}
