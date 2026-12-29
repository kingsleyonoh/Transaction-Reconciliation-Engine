package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kingsleyonoh/transaction-reconciliation-engine/internal/domain"
)

type countingTxRepo struct {
	byKey                map[string]domain.Transaction
	insertCalls          int
	insertBatchCalls     int
	findByDedupKeyCalls  int
	findByDedupKeysCalls int
	err                  error
}

func newCountingTxRepo() *countingTxRepo {
	return &countingTxRepo{byKey: make(map[string]domain.Transaction)}
}

func (r *countingTxRepo) Insert(_ context.Context, tx *domain.Transaction) (bool, error) {
	r.insertCalls++
	if r.err != nil {
		return false, r.err
	}
	if _, exists := r.byKey[tx.DedupKey]; exists {
		return false, nil
	}
	r.byKey[tx.DedupKey] = *tx
	return true, nil
}

func (r *countingTxRepo) InsertBatch(_ context.Context, txs []domain.Transaction) (int, error) {
	r.insertBatchCalls++
	if r.err != nil {
		return 0, r.err
	}
	inserted := 0
	for _, tx := range txs {
		if _, exists := r.byKey[tx.DedupKey]; exists {
			continue
		}
		r.byKey[tx.DedupKey] = tx
		inserted++
	}
	return inserted, nil
}

func (r *countingTxRepo) FindByDedupKey(_ context.Context, dedupKey string) (*domain.Transaction, error) {
	r.findByDedupKeyCalls++
	if r.err != nil {
		return nil, r.err
	}
	tx, ok := r.byKey[dedupKey]
	if !ok {
		return nil, nil
	}
	return &tx, nil
}

func (r *countingTxRepo) FindByDedupKeys(_ context.Context, dedupKeys []string) (map[string]string, error) {
	r.findByDedupKeysCalls++
	if r.err != nil {
		return nil, r.err
	}
	res := make(map[string]string)
	for _, k := range dedupKeys {
		if tx, ok := r.byKey[k]; ok {
			res[k] = tx.ID
		}
	}
	return res, nil
}

func (r *countingTxRepo) FindUnmatched(_ context.Context, _ string, _, _ time.Time) ([]domain.Transaction, error) {
	return nil, nil
}

func TestIngester_IngestBatch_EliminatesNPlusOneAndDeduplicates(t *testing.T) {
	repo := newCountingTxRepo()
	ing := NewIngester(repo, nil, zerolog.Nop())

	now := time.Now().Add(-1 * time.Hour)
	reqs := make([]domain.IngestRequest, 0, 502)
	for i := 0; i < 500; i++ {
		reqs = append(reqs, domain.IngestRequest{
			SourceID:   "src-1",
			ExternalID: fmt.Sprintf("ext-%04d", i),
			Amount:     int64(1000 + i),
			Currency:   "USD",
			Direction:  domain.DirectionCredit,
			OccurredAt: now,
		})
	}
	// Intra-batch duplicate of item 0
	reqs = append(reqs, reqs[0])
	// Invalid item
	reqs = append(reqs, domain.IngestRequest{SourceID: "", ExternalID: "bad"})

	results := ing.IngestBatch(context.Background(), reqs)
	require.Len(t, results, 502)

	assert.Equal(t, 1, repo.findByDedupKeysCalls, "expected 1 bulk dedup query instead of 500")
	assert.Equal(t, 1, repo.insertBatchCalls, "expected 1 bulk insert instead of 500")
	assert.Equal(t, 0, repo.findByDedupKeyCalls)
	assert.Equal(t, 0, repo.insertCalls)

	assert.Equal(t, domain.IngestStatusCreated, results[0].Status)
	assert.Equal(t, domain.IngestStatusDuplicate, results[500].Status)
	assert.Equal(t, results[0].TransactionID, results[500].TransactionID)
	assert.Equal(t, domain.IngestStatusError, results[501].Status)

	// Re-run the same 500 items — all detected as duplicates in 1 DB query and 0 inserts
	results2 := ing.IngestBatch(context.Background(), reqs[:500])
	require.Len(t, results2, 500)
	for i, res := range results2 {
		assert.Equal(t, domain.IngestStatusDuplicate, res.Status, "item %d should be duplicate", i)
		assert.Equal(t, results[i].TransactionID, res.TransactionID)
	}
	assert.Equal(t, 2, repo.findByDedupKeysCalls)
	assert.Equal(t, 1, repo.insertBatchCalls, "no inserts should run on full-duplicate batch")
}

func TestIngester_DBError_ClassifiedAsInternalError(t *testing.T) {
	repo := newCountingTxRepo()
	repo.err = errors.New("pq: password authentication failed for postgres://u:secret@db/recon")
	ing := NewIngester(repo, nil, zerolog.Nop())

	_, err := ing.Ingest(context.Background(), domain.IngestRequest{
		SourceID:   "src-1",
		ExternalID: "ext-1",
		Amount:     5000,
		Currency:   "USD",
		Direction:  domain.DirectionCredit,
		OccurredAt: time.Now().Add(-1 * time.Hour),
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, domain.ErrInternal)
	assert.NotContains(t, err.Error(), "secret")
}

func TestIngester_ZeroOccurredAt_RejectedAsValidation(t *testing.T) {
	repo := newCountingTxRepo()
	ing := NewIngester(repo, nil, zerolog.Nop())

	_, err := ing.Ingest(context.Background(), domain.IngestRequest{
		SourceID:   "src-1",
		ExternalID: "ext-zero",
		Amount:     5000,
		Currency:   "USD",
		Direction:  domain.DirectionCredit,
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, domain.ErrValidation)
}

func BenchmarkIngestBatch_1000(b *testing.B) {
	now := time.Now().Add(-1 * time.Hour)
	reqs := make([]domain.IngestRequest, 1000)
	for i := range reqs {
		reqs[i] = domain.IngestRequest{
			SourceID:   "src-bench",
			ExternalID: fmt.Sprintf("bench-%05d", i),
			Amount:     int64(1000 + i),
			Currency:   "USD",
			Direction:  domain.DirectionCredit,
			OccurredAt: now,
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		repo := newCountingTxRepo()
		ing := NewIngester(repo, nil, zerolog.Nop())
		ing.IngestBatch(context.Background(), reqs)
	}
}
