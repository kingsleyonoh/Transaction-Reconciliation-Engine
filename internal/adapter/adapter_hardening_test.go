package adapter

import (
	"context"
	"errors"
	"fmt"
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

func TestStripeAdapter_DefaultClientRejectsRedirects(t *testing.T) {
	var leaked int32
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&leaked, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer attacker.Close()

	var originCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&originCalls, 1)
		http.Redirect(w, r, attacker.URL+"/steal", http.StatusFound)
	}))
	defer srv.Close()

	// Pass nil httpClient to exercise the adapter's default redirect policy.
	a := NewStripeAdapter("sk_test_redirect_secret", srv.URL, nil)
	_, err := a.FetchTransactions(context.Background(), FetchRequest{
		SourceID: "src-1",
		DateFrom: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		DateTo:   time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC),
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "redirect (302) refused")
	assert.Equal(t, int32(0), atomic.LoadInt32(&leaked), "redirect target must never receive Authorization header")
	assert.Equal(t, int32(1), atomic.LoadInt32(&originCalls), "redirect must fail immediately without retries")
}

func TestPayPalAdapter_DefaultClientRejectsRedirects(t *testing.T) {
	t.Run("oauth token redirect", func(t *testing.T) {
		var leaked int32
		attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&leaked, 1)
			w.WriteHeader(http.StatusOK)
		}))
		defer attacker.Close()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, attacker.URL+"/steal-basic", http.StatusFound)
		}))
		defer srv.Close()

		a := NewPayPalAdapter("cid", "csecret", srv.URL, nil)
		_, err := a.FetchTransactions(context.Background(), FetchRequest{
			SourceID: "src-1",
			DateFrom: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
			DateTo:   time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC),
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "redirect (302) refused")
		assert.Equal(t, int32(0), atomic.LoadInt32(&leaked))
	})

	t.Run("transactions redirect", func(t *testing.T) {
		var leaked int32
		attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&leaked, 1)
			w.WriteHeader(http.StatusOK)
		}))
		defer attacker.Close()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/oauth2/token" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"access_token":"tok_123","expires_in":3600}`))
				return
			}
			http.Redirect(w, r, attacker.URL+"/steal-bearer", http.StatusMovedPermanently)
		}))
		defer srv.Close()

		a := NewPayPalAdapter("cid", "csecret", srv.URL, nil)
		_, err := a.FetchTransactions(context.Background(), FetchRequest{
			SourceID: "src-1",
			DateFrom: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
			DateTo:   time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC),
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "redirect (301) refused")
		assert.Equal(t, int32(0), atomic.LoadInt32(&leaked))
	})
}

func TestStripeAdapter_PaginationCapReachedReturnsError(t *testing.T) {
	var pageNum int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&pageNum, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{
			"object": "list",
			"data": [{"id": "txn_%d", "amount": 100, "currency": "usd", "type": "charge", "created": 1700000000}],
			"has_more": true
		}`, n)
	}))
	defer srv.Close()

	a := NewStripeAdapter("sk_test_cap", srv.URL, srv.Client())
	a.maxPages = 3

	res, err := a.FetchTransactions(context.Background(), FetchRequest{
		SourceID: "src-1",
		DateFrom: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		DateTo:   time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC),
	})
	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "pagination cap (3 pages) reached")
	assert.Equal(t, int32(3), atomic.LoadInt32(&pageNum))
}

func TestPayPalAdapter_PaginationCapReachedReturnsError(t *testing.T) {
	var fetchCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/oauth2/token" {
			_, _ = w.Write([]byte(`{"access_token":"tok_cap","expires_in":3600}`))
			return
		}
		n := atomic.AddInt32(&fetchCalls, 1)
		_, _ = fmt.Fprintf(w, `{
			"transaction_details": [{
				"transaction_info": {
					"transaction_id": "PP_%d",
					"transaction_initiation_date": "2025-01-01T10:00:00+0000",
					"transaction_amount": {"currency_code": "USD", "value": "10.00"}
				}
			}],
			"page": %d,
			"total_pages": 5
		}`, n, n)
	}))
	defer srv.Close()

	a := NewPayPalAdapter("cid", "csecret", srv.URL, srv.Client())
	a.maxPages = 3

	res, err := a.FetchTransactions(context.Background(), FetchRequest{
		SourceID: "src-1",
		DateFrom: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		DateTo:   time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC),
	})
	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "pagination cap (3 pages) reached")
	assert.Equal(t, int32(3), atomic.LoadInt32(&fetchCalls))
}

type failingRoundTripper struct {
	err error
}

func (f failingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, f.err
}

func TestPayPalAdapter_AuthenticateErrorSanitizedAndTruncated(t *testing.T) {
	rawErr := errors.New(
		`dial https://user:SuperSecretPayPalPass@api.paypal.com/v1/oauth2/token failed {"client_secret":"pp_secret_xyz"} ` +
			strings.Repeat("z", 400),
	)
	client := &http.Client{Transport: failingRoundTripper{err: rawErr}}
	a := NewPayPalAdapter("cid", "csecret", "https://api.paypal.com", client)

	_, err := a.FetchTransactions(context.Background(), FetchRequest{
		SourceID: "src-1",
		DateFrom: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		DateTo:   time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC),
	})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "SuperSecretPayPalPass")
	assert.NotContains(t, err.Error(), "pp_secret_xyz")
	assert.Contains(t, err.Error(), "[REDACTED]")
	assert.Contains(t, err.Error(), "...(truncated)")
}
