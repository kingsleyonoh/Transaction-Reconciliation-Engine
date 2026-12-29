package engine

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/kingsleyonoh/transaction-reconciliation-engine/internal/domain"
)

// ---------------------------------------------------------------------------
// Dependency interfaces (slim, testable)
// ---------------------------------------------------------------------------

// TransactionFetcher retrieves unmatched transactions from a data source.
type TransactionFetcher interface {
	FindUnmatched(ctx context.Context, sourceID string, from, to time.Time) ([]domain.Transaction, error)
}

// MatchStore persists confirmed matches.
type MatchStore interface {
	Insert(ctx context.Context, match *domain.Match) error
}

// BatchMatchStore is an optional extension of MatchStore for N+1-free bulk inserts.
type BatchMatchStore interface {
	InsertBatch(ctx context.Context, matches []domain.Match) error
}

// DiscrepancyStore persists discrepancy records.
type DiscrepancyStore interface {
	Insert(ctx context.Context, d *domain.Discrepancy) error
}

// BatchDiscrepancyStore is an optional extension of DiscrepancyStore for N+1-free bulk inserts.
type BatchDiscrepancyStore interface {
	InsertBatch(ctx context.Context, discs []domain.Discrepancy) error
}

// RunStore manages reconciliation run records.
type RunStore interface {
	Create(ctx context.Context, run *domain.ReconciliationRun) error
	Update(ctx context.Context, run *domain.ReconciliationRun) error
}

// DistributedLocker provides mutual exclusion across processes.
type DistributedLocker interface {
	Lock(ctx context.Context, key string, ttl time.Duration) (bool, error)
	Unlock(ctx context.Context, key string) error
}

// ---------------------------------------------------------------------------
// Reconciler
// ---------------------------------------------------------------------------

// Reconciler orchestrates the 4-pass matching cascade.
type Reconciler struct {
	scorer            *Scorer
	gwFetcher         TransactionFetcher
	lgFetcher         TransactionFetcher
	matchStore        MatchStore
	discStore         DiscrepancyStore
	runStore          RunStore
	locker            DistributedLocker
	highThreshold     int64
	criticalThreshold int64
	localMu           sync.Mutex // guards same-process concurrent runs and nil-locker mode
}

// NewReconciler creates a Reconciler with all its dependencies.
func NewReconciler(
	scorer *Scorer,
	gwFetcher TransactionFetcher,
	lgFetcher TransactionFetcher,
	matchStore MatchStore,
	discStore DiscrepancyStore,
	runStore RunStore,
	locker DistributedLocker,
	highThreshold int64,
	criticalThreshold int64,
) *Reconciler {
	return &Reconciler{
		scorer:            scorer,
		gwFetcher:         gwFetcher,
		lgFetcher:         lgFetcher,
		matchStore:        matchStore,
		discStore:         discStore,
		runStore:          runStore,
		locker:            locker,
		highThreshold:     highThreshold,
		criticalThreshold: criticalThreshold,
	}
}

// Reconcile runs the indexed matching cascade for the given request.
func (r *Reconciler) Reconcile(ctx context.Context, req domain.ReconcileRequest) (domain.ReconcileResult, error) {
	start := time.Now()

	// 1. Acquire local in-process lock first (protects nil-locker mode and prevents
	// same-owner RedisLock unlock races across goroutines in the same process).
	if !r.localMu.TryLock() {
		return domain.ReconcileResult{}, domain.ErrReconciliationLocked
	}
	defer r.localMu.Unlock()

	// 2. Acquire distributed lock if configured, failing closed when already held.
	if r.locker != nil {
		acquired, err := r.locker.Lock(ctx, "reconcile:lock", 5*time.Minute)
		if err != nil {
			return domain.ReconcileResult{}, fmt.Errorf("failed to acquire lock: %w", err)
		}
		if !acquired {
			return domain.ReconcileResult{}, domain.ErrReconciliationLocked
		}
		defer func() {
			unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = r.locker.Unlock(unlockCtx, "reconcile:lock")
		}()
	}

	// 3. Create run record
	runID := uuid.New().String()
	run := &domain.ReconciliationRun{
		ID:             runID,
		StartedAt:      start,
		Status:         domain.RunStatusRunning,
		ConfigSnapshot: []byte("{}"),
		CreatedAt:      start,
		UpdatedAt:      start,
	}
	if err := r.runStore.Create(ctx, run); err != nil {
		return domain.ReconcileResult{}, fmt.Errorf("failed to create run: %w", err)
	}

	// 4. Fetch unmatched transactions
	gwSourceID := ""
	lgSourceID := ""
	if len(req.SourceIDs) >= 1 {
		gwSourceID = req.SourceIDs[0]
	}
	if len(req.SourceIDs) >= 2 {
		lgSourceID = req.SourceIDs[1]
	}

	gwTxns, err := r.gwFetcher.FindUnmatched(ctx, gwSourceID, req.DateFrom, req.DateTo)
	if err != nil {
		r.failRun(ctx, run, err)
		return domain.ReconcileResult{}, fmt.Errorf("failed to fetch gateway txns: %w", err)
	}

	lgTxns, err := r.lgFetcher.FindUnmatched(ctx, lgSourceID, req.DateFrom, req.DateTo)
	if err != nil {
		r.failRun(ctx, run, err)
		return domain.ReconcileResult{}, fmt.Errorf("failed to fetch ledger txns: %w", err)
	}

	run.TotalGateway = len(gwTxns)
	run.TotalLedger = len(lgTxns)

	// 5. Run indexed matching cascade — avoids O(N*M) scans & slice copying
	index := newLedgerIndex(lgTxns, r.scorer)
	matchedGW := make([]bool, len(gwTxns))
	matches := make([]domain.Match, 0, min(len(gwTxns), len(lgTxns)))

	for gwIdx, gw := range gwTxns {
		best, lgIdx, ok := index.FindBest(gw)
		if !ok {
			continue
		}

		now := time.Now()
		matches = append(matches, domain.Match{
			ID:          uuid.New().String(),
			GatewayTxID: best.GatewayTxID,
			LedgerTxID:  best.LedgerTxID,
			MatchType:   best.MatchType,
			Confidence:  best.Confidence,
			MatchedBy:   best.MatchedBy,
			MatchRule:   best.MatchRule,
			RunID:       runID,
			CreatedAt:   now,
			UpdatedAt:   now,
		})

		matchedGW[gwIdx] = true
		index.MarkMatched(lgIdx)
	}

	// Persist all matches in bulk when supported (eliminates N+1 inserts).
	if err := r.persistMatches(ctx, matches); err != nil {
		r.failRun(ctx, run, err)
		return domain.ReconcileResult{}, fmt.Errorf("failed to insert match: %w", err)
	}

	// 6. Collect discrepancies for unmatched transactions
	discrepancies := make([]domain.Discrepancy, 0, (len(gwTxns)-len(matches))+(len(lgTxns)-len(matches)))
	unmatchedGW := 0
	for gwIdx, gw := range gwTxns {
		if matchedGW[gwIdx] {
			continue
		}
		unmatchedGW++
		now := time.Now()
		discrepancies = append(discrepancies, domain.Discrepancy{
			ID:              uuid.New().String(),
			TransactionID:   gw.ID,
			DiscrepancyType: domain.DiscrepancyUnmatchedGateway,
			Severity:        r.classifySeverity(gw.Amount),
			Status:          domain.StatusOpen,
			RunID:           runID,
			CreatedAt:       now,
			UpdatedAt:       now,
		})
	}

	unmatchedLG := 0
	for lgIdx, lg := range lgTxns {
		if index.IsMatched(lgIdx) {
			continue
		}
		unmatchedLG++
		now := time.Now()
		discrepancies = append(discrepancies, domain.Discrepancy{
			ID:              uuid.New().String(),
			TransactionID:   lg.ID,
			DiscrepancyType: domain.DiscrepancyUnmatchedLedger,
			Severity:        r.classifySeverity(lg.Amount),
			Status:          domain.StatusOpen,
			RunID:           runID,
			CreatedAt:       now,
			UpdatedAt:       now,
		})
	}

	// Persist all discrepancies in bulk when supported (eliminates N+1 inserts).
	if err := r.persistDiscrepancies(ctx, discrepancies); err != nil {
		r.failRun(ctx, run, err)
		return domain.ReconcileResult{}, fmt.Errorf("failed to insert discrepancy: %w", err)
	}

	// 7. Update run record
	matchedCount := len(matches)
	durationMs := int(time.Since(start).Milliseconds())
	now := time.Now()
	run.CompletedAt = &now
	run.Status = domain.RunStatusCompleted
	run.MatchedCount = matchedCount
	run.DiscrepancyCount = unmatchedGW + unmatchedLG
	run.DurationMs = durationMs
	if run.TotalGateway > 0 {
		run.MatchRate = float64(matchedCount) / float64(run.TotalGateway)
	}
	run.UpdatedAt = now

	if err := r.runStore.Update(ctx, run); err != nil {
		return domain.ReconcileResult{}, fmt.Errorf("failed to update run: %w", err)
	}

	return domain.ReconcileResult{
		RunID:            runID,
		Matched:          matchedCount,
		UnmatchedGateway: unmatchedGW,
		UnmatchedLedger:  unmatchedLG,
		DurationMs:       durationMs,
	}, nil
}

func (r *Reconciler) persistMatches(ctx context.Context, matches []domain.Match) error {
	if len(matches) == 0 {
		return nil
	}
	if batchStore, ok := r.matchStore.(BatchMatchStore); ok {
		return batchStore.InsertBatch(ctx, matches)
	}
	for i := range matches {
		if err := r.matchStore.Insert(ctx, &matches[i]); err != nil {
			return err
		}
	}
	return nil
}

func (r *Reconciler) persistDiscrepancies(ctx context.Context, discs []domain.Discrepancy) error {
	if len(discs) == 0 {
		return nil
	}
	if batchStore, ok := r.discStore.(BatchDiscrepancyStore); ok {
		return batchStore.InsertBatch(ctx, discs)
	}
	for i := range discs {
		if err := r.discStore.Insert(ctx, &discs[i]); err != nil {
			return err
		}
	}
	return nil
}

// classifySeverity maps an absolute amount to a severity level.
func (r *Reconciler) classifySeverity(amountCents int64) string {
	abs := amountCents
	if abs < 0 {
		abs = -abs
	}
	if abs >= r.criticalThreshold {
		return domain.SeverityCritical
	}
	if abs >= r.highThreshold {
		return domain.SeverityHigh
	}
	return domain.SeverityMedium
}

// failRun marks a run as failed with a secret-sanitized error message.
func (r *Reconciler) failRun(ctx context.Context, run *domain.ReconciliationRun, originalErr error) {
	now := time.Now()
	run.Status = domain.RunStatusFailed
	run.ErrorMessage = domain.SanitizeAndTruncate(originalErr.Error(), 512)
	run.CompletedAt = &now
	run.UpdatedAt = now
	_ = r.runStore.Update(ctx, run) // best-effort
}
