package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kingsleyonoh/transaction-reconciliation-engine/internal/adapter"
	"github.com/kingsleyonoh/transaction-reconciliation-engine/internal/domain"
)

func TestAPIKeyAuth_EmptyExpectedKey_FailsClosed(t *testing.T) {
	for _, configured := range []string{"", "   ", "\t\n"} {
		handler := APIKeyAuth(configured)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("handler must never be reached when API key is empty/whitespace")
		}))

		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header.Set("X-API-Key", configured)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code)
	}
}

func TestRateLimiter_StripsPortAndBoundsBuckets(t *testing.T) {
	var mu sync.Mutex
	buckets := make(map[string]*rateBucket)
	nowTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := func() time.Time { return nowTime }

	// Limit = 2/min, maxBuckets = 2
	mw := rateLimiterWithConfig(2, 2, &mu, buckets, now)
	handler := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Same IP across different ephemeral ports must share ONE bucket
	for i, port := range []int{10001, 10002, 10003} {
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.RemoteAddr = fmt.Sprintf("198.51.100.10:%d", port)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if i < 2 {
			assert.Equal(t, http.StatusOK, w.Code)
		} else {
			assert.Equal(t, http.StatusTooManyRequests, w.Code, "rotating TCP port must not bypass rate limit")
		}
	}

	// Second distinct IP fills bucket table to maxBuckets=2
	req2 := httptest.NewRequest(http.MethodGet, "/test", nil)
	req2.RemoteAddr = "198.51.100.11:5555"
	w2 := httptest.NewRecorder()
	handler.ServeHTTP(w2, req2)
	assert.Equal(t, http.StatusOK, w2.Code)
	assert.Len(t, buckets, 2)

	// Third IP while table full and non-expired fails closed (429) without unbounded map growth
	req3 := httptest.NewRequest(http.MethodGet, "/test", nil)
	req3.RemoteAddr = "198.51.100.12:5555"
	w3 := httptest.NewRecorder()
	handler.ServeHTTP(w3, req3)
	assert.Equal(t, http.StatusTooManyRequests, w3.Code)
	assert.Len(t, buckets, 2, "bucket table must stay strictly bounded")

	// After 1 minute, stale buckets are evicted so new IP succeeds
	nowTime = nowTime.Add(61 * time.Second)
	req4 := httptest.NewRequest(http.MethodGet, "/test", nil)
	req4.RemoteAddr = "198.51.100.12:5556"
	w4 := httptest.NewRecorder()
	handler.ServeHTTP(w4, req4)
	assert.Equal(t, http.StatusOK, w4.Code)
	assert.Len(t, buckets, 1)
}

func TestSecurityHeaders_AppliedByRouter(t *testing.T) {
	router := newTestRouter()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, "DENY", w.Header().Get("X-Frame-Options"))
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
}

func TestHandlers_OversizedPayload_Returns413(t *testing.T) {
	oversized := `{"source_id":"` + strings.Repeat("a", int(maxSingleJSONBodyBytes)+128) + `"}`

	t.Run("IngestHandler", func(t *testing.T) {
		h := IngestHandler(&mockIngester{})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/transactions/ingest", strings.NewReader(oversized))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rr.Code)
	})

	t.Run("ReconcileHandler", func(t *testing.T) {
		h := ReconcileHandler(&mockReconciler{})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/reconcile", strings.NewReader(oversized))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rr.Code)
	})

	t.Run("UpdateDiscrepancyHandler", func(t *testing.T) {
		h := UpdateDiscrepancyHandler(&mockDiscUpdater{})
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", "disc-1")
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/discrepancies/disc-1", strings.NewReader(oversized))
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rr.Code)
	})

	t.Run("UploadHandler_OversizedMultipart", func(t *testing.T) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("source_id", "src-1")
		fw, _ := mw.CreateFormFile("file", "huge.txt")
		_, _ = fw.Write(bytes.Repeat([]byte("A"), int(maxUploadBodyBytes)+1024))
		_ = mw.Close()

		h := UploadHandler(&mockIngester{}, map[string]adapter.SourceAdapter{"mock": &mockAdapter{}})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/files/upload", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rr.Code)
	})
}

func TestHandlers_FailClosedValidation(t *testing.T) {
	t.Run("Reconcile_InvertedDates", func(t *testing.T) {
		body, _ := json.Marshal(domain.ReconcileRequest{
			DateFrom: time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC),
			DateTo:   time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC),
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/reconcile", bytes.NewReader(body))
		rr := httptest.NewRecorder()
		ReconcileHandler(&mockReconciler{}).ServeHTTP(rr, req)
		assert.Equal(t, http.StatusBadRequest, rr.Code)
	})

	t.Run("Reconcile_LockedErrorReturns409", func(t *testing.T) {
		body, _ := json.Marshal(domain.ReconcileRequest{
			DateFrom: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
			DateTo:   time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC),
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/reconcile", bytes.NewReader(body))
		rr := httptest.NewRecorder()
		ReconcileHandler(&mockReconciler{err: domain.ErrReconciliationLocked}).ServeHTTP(rr, req)
		assert.Equal(t, http.StatusConflict, rr.Code)
	})

	t.Run("ListDiscrepancies_InvalidStatus", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/discrepancies?status=bogus", nil)
		rr := httptest.NewRecorder()
		ListDiscrepanciesHandler(&mockDiscLister{}).ServeHTTP(rr, req)
		assert.Equal(t, http.StatusBadRequest, rr.Code)
	})

	t.Run("ListDiscrepancies_InvalidDate", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/discrepancies?date_from=not-a-date", nil)
		rr := httptest.NewRecorder()
		ListDiscrepanciesHandler(&mockDiscLister{}).ServeHTTP(rr, req)
		assert.Equal(t, http.StatusBadRequest, rr.Code)
	})

	t.Run("UpdateDiscrepancy_WhitespaceResolutionNoteRejected", func(t *testing.T) {
		body, _ := json.Marshal(patchDiscrepancyRequest{
			Status:         domain.StatusResolved,
			ResolutionNote: "   \t  ",
		})
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", "disc-1")
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/discrepancies/disc-1", bytes.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
		rr := httptest.NewRecorder()
		UpdateDiscrepancyHandler(&mockDiscUpdater{}).ServeHTTP(rr, req)
		assert.Equal(t, http.StatusBadRequest, rr.Code)
	})

	t.Run("Report_InvalidFormatRejected", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/reports/settlement?date_from=2025-01-01&date_to=2025-01-31&format=xml", nil)
		rr := httptest.NewRecorder()
		SettlementReportHandler(NewStaticReportGenerator()).ServeHTTP(rr, req)
		assert.Equal(t, http.StatusBadRequest, rr.Code)
	})

	t.Run("Report_InvertedDatesRejected", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/reports/settlement?date_from=2025-12-31&date_to=2025-01-01", nil)
		rr := httptest.NewRecorder()
		SettlementReportHandler(NewStaticReportGenerator()).ServeHTTP(rr, req)
		assert.Equal(t, http.StatusBadRequest, rr.Code)
	})
}

func TestHandlers_InternalErrorsNeverLeakRawSecrets(t *testing.T) {
	secretDBErr := errors.New("pq: connection refused postgres://recon:SuperSecretDBPass@10.0.0.5:5432/recon")

	t.Run("IngestHandler_InternalError", func(t *testing.T) {
		ing := &mockIngester{err: domain.NewInternalError("checking dedup", secretDBErr)}
		body, _ := json.Marshal(validIngestRequest())
		req := httptest.NewRequest(http.MethodPost, "/api/v1/transactions/ingest", bytes.NewReader(body))
		rr := httptest.NewRecorder()
		IngestHandler(ing).ServeHTTP(rr, req)

		require.Equal(t, http.StatusInternalServerError, rr.Code)
		assert.NotContains(t, rr.Body.String(), "SuperSecretDBPass")
		assert.NotContains(t, rr.Body.String(), "10.0.0.5")
	})

	t.Run("ReconcileHandler_InternalError", func(t *testing.T) {
		body, _ := json.Marshal(domain.ReconcileRequest{
			DateFrom: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
			DateTo:   time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC),
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/reconcile", bytes.NewReader(body))
		rr := httptest.NewRecorder()
		ReconcileHandler(&mockReconciler{err: secretDBErr}).ServeHTTP(rr, req)

		require.Equal(t, http.StatusInternalServerError, rr.Code)
		assert.NotContains(t, rr.Body.String(), "SuperSecretDBPass")
		assert.NotContains(t, rr.Body.String(), "pq:")
	})

	t.Run("ListDiscrepanciesHandler_InternalError", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/discrepancies", nil)
		rr := httptest.NewRecorder()
		ListDiscrepanciesHandler(&mockDiscLister{err: secretDBErr}).ServeHTTP(rr, req)

		require.Equal(t, http.StatusInternalServerError, rr.Code)
		assert.NotContains(t, rr.Body.String(), "SuperSecretDBPass")
	})
}

type mockBatchIngester struct {
	batchCalls  int
	singleCalls int
}

func (m *mockBatchIngester) Ingest(_ context.Context, _ domain.IngestRequest) (domain.IngestResult, error) {
	m.singleCalls++
	return domain.IngestResult{TransactionID: "single", Status: domain.IngestStatusCreated}, nil
}

func (m *mockBatchIngester) IngestBatch(_ context.Context, reqs []domain.IngestRequest) []domain.IngestResult {
	m.batchCalls++
	out := make([]domain.IngestResult, len(reqs))
	for i := range reqs {
		out[i] = domain.IngestResult{TransactionID: fmt.Sprintf("tx-%d", i), Status: domain.IngestStatusCreated}
	}
	return out
}

func TestBatchIngestHandler_UsesBulkIngesterWhenAvailable(t *testing.T) {
	ing := &mockBatchIngester{}
	batch := batchIngestRequest{
		Transactions: []domain.IngestRequest{validIngestRequest(), validIngestRequest(), validIngestRequest()},
	}
	body, _ := json.Marshal(batch)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/transactions/ingest/batch", bytes.NewReader(body))
	rr := httptest.NewRecorder()

	BatchIngestHandler(ing).ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, 1, ing.batchCalls)
	assert.Equal(t, 0, ing.singleCalls)
}

func TestDecodeJSONBody_RejectsTrailingTokens(t *testing.T) {
	validBody, err := json.Marshal(validIngestRequest())
	require.NoError(t, err)

	t.Run("trailing second JSON object rejected", func(t *testing.T) {
		h := IngestHandler(&mockIngester{result: domain.IngestResult{TransactionID: "tx-1", Status: domain.IngestStatusCreated}})
		body := string(validBody) + `{"extra":true}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/transactions/ingest", strings.NewReader(body))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusBadRequest, rr.Code)
	})

	t.Run("trailing garbage bytes rejected", func(t *testing.T) {
		h := IngestHandler(&mockIngester{result: domain.IngestResult{TransactionID: "tx-1", Status: domain.IngestStatusCreated}})
		body := string(validBody) + ` trailing`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/transactions/ingest", strings.NewReader(body))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusBadRequest, rr.Code)
	})

	t.Run("trailing whitespace accepted", func(t *testing.T) {
		h := IngestHandler(&mockIngester{result: domain.IngestResult{TransactionID: "tx-1", Status: domain.IngestStatusCreated}})
		body := string(validBody) + " \n\t  "
		req := httptest.NewRequest(http.MethodPost, "/api/v1/transactions/ingest", strings.NewReader(body))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusCreated, rr.Code)
	})
}

type boundedMockAdapter struct {
	mockAdapter
	calledWithLimit int
	limitErr        error
}

func (b *boundedMockAdapter) ParseFileWithLimit(_ context.Context, _ []byte, _ string, maxRecords int) (*adapter.FetchResult, error) {
	b.calledWithLimit = maxRecords
	if b.limitErr != nil {
		return nil, b.limitErr
	}
	return b.result, b.err
}

func TestUploadHandler_BoundedParserTooManyRecordsReturns413(t *testing.T) {
	adp := &boundedMockAdapter{limitErr: fmt.Errorf("%w (%d)", adapter.ErrTooManyRecords, maxUploadRecords)}
	h := UploadHandler(&mockIngester{}, map[string]adapter.SourceAdapter{"bankfile": adp})

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("source_id", "src-1")
	fw, _ := mw.CreateFormFile("file", "many.mt940")
	_, _ = fw.Write([]byte("statement data"))
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/files/upload", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	assert.Equal(t, maxUploadRecords, adp.calledWithLimit)
	assert.Equal(t, http.StatusRequestEntityTooLarge, rr.Code)
}
