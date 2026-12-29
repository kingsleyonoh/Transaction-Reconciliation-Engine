package engine

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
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

type partialInsertTxRepo struct {
	countingTxRepo
	insertBatchReturnCount int
	secondFindMap          map[string]string
	secondFindErr          error
	capturedTxs            []domain.Transaction
}

func (r *partialInsertTxRepo) InsertBatch(_ context.Context, txs []domain.Transaction) (int, error) {
	r.insertBatchCalls++
	r.capturedTxs = append([]domain.Transaction(nil), txs...)
	return r.insertBatchReturnCount, nil
}

func (r *partialInsertTxRepo) FindByDedupKeys(_ context.Context, dedupKeys []string) (map[string]string, error) {
	r.findByDedupKeysCalls++
	if r.findByDedupKeysCalls == 1 {
		return map[string]string{}, nil
	}
	if r.secondFindErr != nil {
		return nil, r.secondFindErr
	}
	return r.secondFindMap, nil
}

// startFakeRedisServer starts a minimal RESP server supporting MGET (returns all nils)
// and SET (records every key/value written) so unit tests can assert Redis cache hygiene
// without external dependencies.
func startFakeRedisServer(t *testing.T) (*redis.Client, func() map[string]string) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	var mu sync.Mutex
	setKeys := make(map[string]string)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimSpace(line)
					if !strings.HasPrefix(line, "*") {
						continue
					}
					argc, err := strconv.Atoi(line[1:])
					if err != nil || argc <= 0 {
						return
					}
					args := make([]string, 0, argc)
					for i := 0; i < argc; i++ {
						lenLine, err := r.ReadString('\n')
						if err != nil {
							return
						}
						n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(lenLine, "$")))
						if err != nil {
							return
						}
						buf := make([]byte, n+2)
						if _, err := r.Read(buf); err != nil {
							return
						}
						args = append(args, string(buf[:n]))
					}

					cmd := strings.ToUpper(args[0])
					switch cmd {
					case "HELLO":
						// Tell go-redis to fall back to RESP2
						_, _ = c.Write([]byte("-ERR unknown command 'HELLO'\r\n"))
					case "CLIENT", "PING":
						_, _ = c.Write([]byte("+OK\r\n"))
					case "MGET":
						keyCount := len(args) - 1
						var sb strings.Builder
						sb.WriteString(fmt.Sprintf("*%d\r\n", keyCount))
						for i := 0; i < keyCount; i++ {
							sb.WriteString("$-1\r\n")
						}
						_, _ = c.Write([]byte(sb.String()))
					case "SET":
						if len(args) >= 3 {
							mu.Lock()
							setKeys[args[1]] = args[2]
							mu.Unlock()
						}
						_, _ = c.Write([]byte("+OK\r\n"))
					default:
						_, _ = c.Write([]byte("+OK\r\n"))
					}
				}
			}(conn)
		}
	}()

	rdb := redis.NewClient(&redis.Options{
		Addr:     ln.Addr().String(),
		Protocol: 2,
	})
	t.Cleanup(func() {
		_ = rdb.Close()
		_ = ln.Close()
	})

	snapshot := func() map[string]string {
		mu.Lock()
		defer mu.Unlock()
		cp := make(map[string]string, len(setKeys))
		for k, v := range setKeys {
			cp[k] = v
		}
		return cp
	}
	return rdb, snapshot
}

func TestIngester_IngestBatch_PostInsertLookupErrorMarksErrorAndSkipsRedis(t *testing.T) {
	rdb, getCached := startFakeRedisServer(t)
	repo := &partialInsertTxRepo{
		countingTxRepo:         *newCountingTxRepo(),
		insertBatchReturnCount: 1, // partial insert (< 2) triggers post-insert FindByDedupKeys
		secondFindErr:          errors.New("pq: connection reset postgres://u:secret@db/recon"),
	}
	ing := NewIngester(repo, rdb, zerolog.Nop())

	now := time.Now().Add(-1 * time.Hour)
	reqs := []domain.IngestRequest{
		{SourceID: "src-1", ExternalID: "ext-1", Amount: 100, Currency: "USD", Direction: domain.DirectionCredit, OccurredAt: now},
		{SourceID: "src-1", ExternalID: "ext-2", Amount: 200, Currency: "USD", Direction: domain.DirectionCredit, OccurredAt: now},
		{SourceID: "src-1", ExternalID: "ext-1", Amount: 100, Currency: "USD", Direction: domain.DirectionCredit, OccurredAt: now}, // intra-batch dup
	}

	results := ing.IngestBatch(context.Background(), reqs)
	require.Len(t, results, 3)

	for i, res := range results {
		assert.Equal(t, domain.IngestStatusError, res.Status, "row %d must be marked error when post-insert lookup fails", i)
		assert.Empty(t, res.TransactionID, "row %d must not expose an unverified UUID", i)
	}
	assert.Empty(t, getCached(), "failed post-insert lookup must not populate Redis with phantom UUIDs")
}

func TestIngester_IngestBatch_MissingPersistedKeyMarksErrorAndSkipsRedis(t *testing.T) {
	rdb, getCached := startFakeRedisServer(t)

	k0 := DedupKey("src-1", "ext-dup-race")
	k1 := DedupKey("src-1", "ext-created")
	k2 := DedupKey("src-1", "ext-missing")

	var repo *partialInsertTxRepo
	repo = &partialInsertTxRepo{
		countingTxRepo:         *newCountingTxRepo(),
		insertBatchReturnCount: 1, // < 3 triggers reconciliation lookup
	}

	// Dynamic repo wrapper so key 1 returns the exact generated tx ID while key 2 is omitted.
	wrapped := &missingKeyTxRepo{
		partialInsertTxRepo: repo,
		dupKey:              k0,
		dupWinnerID:         "concurrent-winner-uuid",
		createdKey:          k1,
	}

	ing := NewIngester(wrapped, rdb, zerolog.Nop())

	now := time.Now().Add(-1 * time.Hour)
	reqs := []domain.IngestRequest{
		{SourceID: "src-1", ExternalID: "ext-dup-race", Amount: 100, Currency: "USD", Direction: domain.DirectionCredit, OccurredAt: now},
		{SourceID: "src-1", ExternalID: "ext-created", Amount: 200, Currency: "USD", Direction: domain.DirectionCredit, OccurredAt: now},
		{SourceID: "src-1", ExternalID: "ext-missing", Amount: 300, Currency: "USD", Direction: domain.DirectionCredit, OccurredAt: now},
	}

	results := ing.IngestBatch(context.Background(), reqs)
	require.Len(t, results, 3)

	assert.Equal(t, domain.IngestStatusDuplicate, results[0].Status)
	assert.Equal(t, "concurrent-winner-uuid", results[0].TransactionID)

	assert.Equal(t, domain.IngestStatusCreated, results[1].Status)
	assert.Equal(t, repo.capturedTxs[1].ID, results[1].TransactionID)

	assert.Equal(t, domain.IngestStatusError, results[2].Status)
	assert.Empty(t, results[2].TransactionID, "missing key must not report phantom UUID")

	cached := getCached()
	assert.Equal(t, "concurrent-winner-uuid", cached["dedup:"+k0])
	assert.Equal(t, repo.capturedTxs[1].ID, cached["dedup:"+k1])
	_, poisoned := cached["dedup:"+k2]
	assert.False(t, poisoned, "missing persisted key must never be cached in Redis")
}

type missingKeyTxRepo struct {
	*partialInsertTxRepo
	dupKey      string
	dupWinnerID string
	createdKey  string
}

func (r *missingKeyTxRepo) FindByDedupKeys(_ context.Context, _ []string) (map[string]string, error) {
	r.findByDedupKeysCalls++
	if r.findByDedupKeysCalls == 1 {
		return map[string]string{}, nil
	}
	res := map[string]string{
		r.dupKey: r.dupWinnerID,
	}
	for _, tx := range r.capturedTxs {
		if tx.DedupKey == r.createdKey {
			res[r.createdKey] = tx.ID
		}
	}
	// Intentionally omit the third key to simulate uninserted/missing row.
	return res, nil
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
