package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kingsleyonoh/transaction-reconciliation-engine/internal/domain"
	"github.com/kingsleyonoh/transaction-reconciliation-engine/internal/repository"
)

// ---------------------------------------------------------------------------
// Handler-level interfaces
// ---------------------------------------------------------------------------

// DiscrepancyLister queries discrepancies with filters.
type DiscrepancyLister interface {
	FindByFilters(ctx context.Context, filters repository.DiscrepancyFilters) ([]domain.Discrepancy, error)
}

// DiscrepancyUpdater updates discrepancy status.
type DiscrepancyUpdater interface {
	UpdateStatus(ctx context.Context, id, status, resolvedBy, resolutionNote string) error
}

// ---------------------------------------------------------------------------
// Request type & allowed enum values
// ---------------------------------------------------------------------------

type patchDiscrepancyRequest struct {
	Status         string `json:"status"`
	ResolvedBy     string `json:"resolved_by"`
	ResolutionNote string `json:"resolution_note"`
}

var validDiscrepancyStatuses = map[string]bool{
	domain.StatusOpen:          true,
	domain.StatusInvestigating: true,
	domain.StatusResolved:      true,
	domain.StatusIgnored:       true,
}

var validDiscrepancySeverities = map[string]bool{
	domain.SeverityLow:      true,
	domain.SeverityMedium:   true,
	domain.SeverityHigh:     true,
	domain.SeverityCritical: true,
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

// ListDiscrepanciesHandler returns an http.HandlerFunc that lists discrepancies with filters.
func ListDiscrepanciesHandler(lister DiscrepancyLister) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		page, perPage := parsePagination(r)
		offset := (page - 1) * perPage

		statusFilter := r.URL.Query().Get("status")
		if statusFilter != "" && !validDiscrepancyStatuses[statusFilter] {
			RespondError(w, http.StatusBadRequest, NewValidationError("invalid status filter", nil))
			return
		}

		severityFilter := r.URL.Query().Get("severity")
		if severityFilter != "" && !validDiscrepancySeverities[severityFilter] {
			RespondError(w, http.StatusBadRequest, NewValidationError("invalid severity filter", nil))
			return
		}

		filters := repository.DiscrepancyFilters{
			Status:   statusFilter,
			Severity: severityFilter,
			Limit:    perPage,
			Offset:   offset,
		}

		if v := r.URL.Query().Get("date_from"); v != "" {
			t, err := time.Parse("2006-01-02", v)
			if err != nil {
				RespondError(w, http.StatusBadRequest, NewValidationError("invalid date_from format (expected YYYY-MM-DD)", nil))
				return
			}
			filters.DateFrom = &t
		}
		if v := r.URL.Query().Get("date_to"); v != "" {
			t, err := time.Parse("2006-01-02", v)
			if err != nil {
				RespondError(w, http.StatusBadRequest, NewValidationError("invalid date_to format (expected YYYY-MM-DD)", nil))
				return
			}
			filters.DateTo = &t
		}
		if filters.DateFrom != nil && filters.DateTo != nil && filters.DateFrom.After(*filters.DateTo) {
			RespondError(w, http.StatusBadRequest, NewValidationError("date_from must not be after date_to", nil))
			return
		}

		discrepancies, err := lister.FindByFilters(r.Context(), filters)
		if err != nil {
			RespondError(w, http.StatusInternalServerError, NewInternalError("failed to list discrepancies"))
			return
		}

		RespondJSON(w, http.StatusOK, map[string]interface{}{
			"data":     discrepancies,
			"page":     page,
			"per_page": perPage,
		})
	}
}

// UpdateDiscrepancyHandler returns an http.HandlerFunc that updates a discrepancy's status.
func UpdateDiscrepancyHandler(updater DiscrepancyUpdater) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		if id == "" {
			RespondError(w, http.StatusBadRequest, NewValidationError("discrepancy id is required", nil))
			return
		}

		var req patchDiscrepancyRequest
		if status, apiErr := decodeJSONBody(w, r, maxSingleJSONBodyBytes, &req); apiErr != nil {
			RespondError(w, status, *apiErr)
			return
		}

		if req.Status == "" {
			RespondError(w, http.StatusBadRequest, NewValidationError("status is required", nil))
			return
		}

		if !validDiscrepancyStatuses[req.Status] {
			RespondError(w, http.StatusBadRequest, NewValidationError("invalid status value", nil))
			return
		}

		// Resolved requires a non-whitespace resolution_note
		if req.Status == domain.StatusResolved && strings.TrimSpace(req.ResolutionNote) == "" {
			RespondError(w, http.StatusBadRequest, NewValidationError("resolution_note is required when resolving", nil))
			return
		}

		err := updater.UpdateStatus(r.Context(), id, req.Status, req.ResolvedBy, strings.TrimSpace(req.ResolutionNote))
		if err != nil {
			if errors.Is(err, repository.ErrDiscrepancyNotFound) || err.Error() == "discrepancy "+id+" not found" {
				RespondError(w, http.StatusNotFound, NewNotFoundError("discrepancy not found"))
				return
			}
			RespondError(w, http.StatusInternalServerError, NewInternalError("failed to update discrepancy"))
			return
		}

		RespondJSON(w, http.StatusOK, map[string]string{
			"id":     id,
			"status": req.Status,
		})
	}
}
