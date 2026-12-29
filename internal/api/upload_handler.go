package api

import (
	"errors"
	"io"
	"net/http"

	"github.com/kingsleyonoh/transaction-reconciliation-engine/internal/adapter"
	"github.com/kingsleyonoh/transaction-reconciliation-engine/internal/domain"
)

const (
	maxUploadMemoryBytes = 4 << 20 // 4 MiB in-memory multipart buffer
	maxUploadRecords     = 10000   // hard cap on parsed transactions per uploaded file
)

// FileUploadIngester handles both file parsing and transaction ingestion.
type FileUploadIngester interface {
	TransactionIngester
}

// FileAdapter parses uploaded bank files.
type FileAdapter interface {
	ParseFile(r *http.Request) ([]domain.IngestRequest, string, error)
}

// ---------------------------------------------------------------------------
// Response type
// ---------------------------------------------------------------------------

type uploadResponse struct {
	IngestionLogID string `json:"ingestion_log_id,omitempty"`
	FileName       string `json:"file_name"`
	RecordsTotal   int    `json:"records_total"`
	RecordsCreated int    `json:"records_created"`
	RecordsSkipped int    `json:"records_skipped"`
	RecordsErrors  int    `json:"records_errors"`
}

// ---------------------------------------------------------------------------
// Handler
// ---------------------------------------------------------------------------

// UploadHandler returns an http.HandlerFunc that accepts bounded multipart file uploads,
// delegates to the appropriate adapter for parsing, then ingests all transactions.
func UploadHandler(ingester TransactionIngester, adapters map[string]adapter.SourceAdapter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Enforce hard upper bound on the entire multipart request body before parsing
		// so attackers cannot exhaust disk or memory via oversized uploads.
		r.Body = http.MaxBytesReader(w, r.Body, maxUploadBodyBytes)

		if err := r.ParseMultipartForm(maxUploadMemoryBytes); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				RespondError(w, http.StatusRequestEntityTooLarge, NewPayloadTooLargeError("uploaded file exceeds maximum allowed size of 10MB"))
				return
			}
			RespondError(w, http.StatusBadRequest, NewValidationError("invalid multipart form", nil))
			return
		}
		if r.MultipartForm != nil {
			defer func() { _ = r.MultipartForm.RemoveAll() }()
		}

		sourceID := r.FormValue("source_id")
		if sourceID == "" {
			RespondError(w, http.StatusBadRequest, NewValidationError("source_id is required", nil))
			return
		}

		file, header, err := r.FormFile("file")
		if err != nil {
			RespondError(w, http.StatusBadRequest, NewValidationError("file is required", nil))
			return
		}
		defer file.Close()

		data, err := io.ReadAll(io.LimitReader(file, maxUploadBodyBytes+1))
		if err != nil {
			RespondError(w, http.StatusInternalServerError, NewInternalError("failed to read uploaded file"))
			return
		}
		if int64(len(data)) > maxUploadBodyBytes {
			RespondError(w, http.StatusRequestEntityTooLarge, NewPayloadTooLargeError("uploaded file exceeds maximum allowed size of 10MB"))
			return
		}

		// Try each adapter until one succeeds, enforcing maxUploadRecords during parsing
		// when the adapter supports bounded streaming.
		var txns []domain.IngestRequest
		var parsed bool
		for _, a := range adapters {
			var (
				result *adapter.FetchResult
				err    error
			)
			if bounded, ok := a.(adapter.BoundedFileParser); ok {
				result, err = bounded.ParseFileWithLimit(r.Context(), data, sourceID, maxUploadRecords)
			} else {
				result, err = a.ParseFile(r.Context(), data, sourceID)
			}
			if err != nil {
				if errors.Is(err, adapter.ErrTooManyRecords) {
					RespondError(w, http.StatusRequestEntityTooLarge, NewPayloadTooLargeError("uploaded file exceeds maximum allowed transaction count"))
					return
				}
				continue // adapter doesn't support this format
			}
			txns = result.Transactions
			parsed = true
			break
		}

		if !parsed {
			RespondError(w, http.StatusBadRequest, NewValidationError("unsupported file format", nil))
			return
		}

		if len(txns) > maxUploadRecords {
			RespondError(w, http.StatusRequestEntityTooLarge, NewPayloadTooLargeError("uploaded file exceeds maximum allowed transaction count"))
			return
		}

		// Ingest all parsed transactions (bulk when supported to avoid N+1 DB calls)
		resp := uploadResponse{
			FileName:     header.Filename,
			RecordsTotal: len(txns),
		}

		ctx := r.Context()
		if batchIngester, ok := ingester.(BatchTransactionIngester); ok {
			results := batchIngester.IngestBatch(ctx, txns)
			for _, result := range results {
				switch result.Status {
				case domain.IngestStatusCreated:
					resp.RecordsCreated++
				case domain.IngestStatusDuplicate:
					resp.RecordsSkipped++
				default:
					resp.RecordsErrors++
				}
			}
			RespondJSON(w, http.StatusOK, resp)
			return
		}

		for _, txReq := range txns {
			result, err := ingester.Ingest(ctx, txReq)
			if err != nil {
				resp.RecordsErrors++
				continue
			}
			switch result.Status {
			case domain.IngestStatusCreated:
				resp.RecordsCreated++
			case domain.IngestStatusDuplicate:
				resp.RecordsSkipped++
			default:
				resp.RecordsErrors++
			}
		}

		RespondJSON(w, http.StatusOK, resp)
	}
}
