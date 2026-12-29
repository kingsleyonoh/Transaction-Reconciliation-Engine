package repository

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kingsleyonoh/transaction-reconciliation-engine/internal/domain"
)

func TestDBPoolConfig_Normalized_ClampsBounds(t *testing.T) {
	cfg := (DBPoolConfig{
		MaxOpenConns:    500,
		MaxIdleConns:    200,
		ConnMaxLifetime: -1,
		ConnMaxIdleTime: 0,
	}).Normalized()

	assert.Equal(t, maxAllowedDBOpenConns, cfg.MaxOpenConns)
	assert.Equal(t, maxAllowedDBOpenConns, cfg.MaxIdleConns)
	assert.Equal(t, defaultDBConnMaxLifetime, cfg.ConnMaxLifetime)
	assert.Equal(t, defaultDBConnMaxIdleTime, cfg.ConnMaxIdleTime)

	zero := (DBPoolConfig{}).Normalized()
	assert.Equal(t, defaultDBMaxOpenConns, zero.MaxOpenConns)
	assert.Equal(t, 0, zero.MaxIdleConns)
	assert.Equal(t, defaultDBConnMaxLifetime, zero.ConnMaxLifetime)
	assert.Equal(t, defaultDBConnMaxIdleTime, zero.ConnMaxIdleTime)
}

func TestNewPostgresPool_SanitizesCredentialsOnError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	_, err := NewPostgresPoolWithConfig(ctx, "postgres://recon:VerySecretPgPass@127.0.0.1:1/reconciliation?sslmode=disable", DefaultDBPoolConfig())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "VerySecretPgPass")
}

func TestNewRedisClient_SanitizesCredentialsOnError(t *testing.T) {
	_, err := NewRedisClient("redis://:VerySecretRedisPass@127.0.0.1:1/0")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "VerySecretRedisPass")
}

func TestPostgresRepositories_BatchAndFindUnmatched(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set; skipping live Postgres repository test")
	}

	ctx := context.Background()
	db, err := NewPostgresPoolWithConfig(ctx, dbURL, DefaultDBPoolConfig())
	if err != nil {
		t.Skipf("Postgres unavailable at DATABASE_URL: %v", err)
	}
	defer db.Close()

	// Verify pool bounds applied
	stats := db.Stats()
	assert.Equal(t, defaultDBMaxOpenConns, stats.MaxOpenConnections)

	gwSourceID := uuid.New().String()
	lgSourceID := uuid.New().String()
	runID := uuid.New().String()

	_, err = db.ExecContext(ctx, `INSERT INTO sources (id, name, source_type, config) VALUES ($1, $2, 'gateway', '{}'), ($3, $4, 'ledger', '{}')`,
		gwSourceID, "repo-test-gw-"+gwSourceID[:8], lgSourceID, "repo-test-lg-"+lgSourceID[:8])
	require.NoError(t, err)

	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM matches WHERE run_id = $1`, runID)
		_, _ = db.Exec(`DELETE FROM discrepancies WHERE run_id = $1`, runID)
		_, _ = db.Exec(`DELETE FROM reconciliation_runs WHERE id = $1`, runID)
		_, _ = db.Exec(`DELETE FROM transactions WHERE source_id IN ($1, $2)`, gwSourceID, lgSourceID)
		_, _ = db.Exec(`DELETE FROM sources WHERE id IN ($1, $2)`, gwSourceID, lgSourceID)
	})

	txRepo := NewTransactionRepo(db)
	matchRepo := NewMatchRepo(db)
	discRepo := NewDiscrepancyRepo(db)
	runRepo := NewRunRepo(db)

	now := time.Now().UTC().Truncate(time.Second)

	// Insert > 500 transactions to exercise chunked InsertBatch
	const total = 650
	gwTxs := make([]domain.Transaction, total)
	lgTxs := make([]domain.Transaction, total)
	keys := make([]string, total)
	for i := 0; i < total; i++ {
		gwKey := fmt.Sprintf("repo-gw-%s-%04d", gwSourceID[:8], i)
		lgKey := fmt.Sprintf("repo-lg-%s-%04d", lgSourceID[:8], i)
		keys[i] = gwKey
		gwTxs[i] = domain.Transaction{
			ID: uuid.New().String(), SourceID: gwSourceID, ExternalID: fmt.Sprintf("g-%d", i),
			Amount: int64(1000 + i), Currency: "USD", Direction: domain.DirectionCredit,
			OccurredAt: now, RawData: []byte("{}"), DedupKey: gwKey,
		}
		lgTxs[i] = domain.Transaction{
			ID: uuid.New().String(), SourceID: lgSourceID, ExternalID: fmt.Sprintf("l-%d", i),
			Amount: int64(1000 + i), Currency: "USD", Direction: domain.DirectionCredit,
			OccurredAt: now, RawData: []byte("{}"), DedupKey: lgKey,
		}
	}

	insertedGW, err := txRepo.InsertBatch(ctx, gwTxs)
	require.NoError(t, err)
	assert.Equal(t, total, insertedGW)

	insertedLG, err := txRepo.InsertBatch(ctx, lgTxs)
	require.NoError(t, err)
	assert.Equal(t, total, insertedLG)

	// Re-insert same batch -> 0 new rows (ON CONFLICT DO NOTHING)
	insertedDup, err := txRepo.InsertBatch(ctx, gwTxs)
	require.NoError(t, err)
	assert.Equal(t, 0, insertedDup)

	// FindByDedupKeys returns all 650
	foundKeys, err := txRepo.FindByDedupKeys(ctx, keys)
	require.NoError(t, err)
	assert.Len(t, foundKeys, total)

	// Create a run and batch-insert 600 matches + 50 discrepancies
	require.NoError(t, runRepo.Create(ctx, &domain.ReconciliationRun{
		ID: runID, StartedAt: now, Status: domain.RunStatusRunning, ConfigSnapshot: []byte("{}"),
	}))

	matches := make([]domain.Match, 600)
	for i := 0; i < 600; i++ {
		matches[i] = domain.Match{
			ID: uuid.New().String(), GatewayTxID: gwTxs[i].ID, LedgerTxID: lgTxs[i].ID,
			MatchType: domain.MatchTypeExact, Confidence: 1.0, MatchedBy: domain.MatchedByAutoExact,
			MatchRule: "exact_match", RunID: runID,
		}
	}
	require.NoError(t, matchRepo.InsertBatch(ctx, matches))

	count, err := matchRepo.CountByRunID(ctx, runID)
	require.NoError(t, err)
	assert.Equal(t, 600, count)

	// FindUnmatched (NOT EXISTS) should return exactly the 50 unmatched gateway rows
	unmatchedGW, err := txRepo.FindUnmatched(ctx, gwSourceID, now.Add(-time.Hour), now.Add(time.Hour))
	require.NoError(t, err)
	assert.Len(t, unmatchedGW, 50)

	discs := make([]domain.Discrepancy, 50)
	for i := 0; i < 50; i++ {
		discs[i] = domain.Discrepancy{
			ID: uuid.New().String(), TransactionID: gwTxs[600+i].ID,
			DiscrepancyType: domain.DiscrepancyUnmatchedGateway, Severity: domain.SeverityMedium,
			Status: domain.StatusOpen, RunID: runID,
		}
	}
	require.NoError(t, discRepo.InsertBatch(ctx, discs))

	// UpdateStatus missing ID returns ErrDiscrepancyNotFound
	err = discRepo.UpdateStatus(ctx, uuid.New().String(), domain.StatusResolved, "admin", "note")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrDiscrepancyNotFound)
}
