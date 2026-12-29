package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/kingsleyonoh/transaction-reconciliation-engine/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Batch-capable mocks for N+1 regression tests & benchmarks
// ---------------------------------------------------------------------------

type batchMockMatchStore struct {
	singleCalls int
	batchCalls  int
	inserted    []domain.Match
}

func (m *batchMockMatchStore) Insert(_ context.Context, match *domain.Match) error {
	m.singleCalls++
	m.inserted = append(m.inserted, *match)
	return nil
}

func (m *batchMockMatchStore) InsertBatch(_ context.Context, matches []domain.Match) error {
	m.batchCalls++
	m.inserted = append(m.inserted, matches...)
	return nil
}

type batchMockDiscrepancyStore struct {
	singleCalls int
	batchCalls  int
	inserted    []domain.Discrepancy
}

func (m *batchMockDiscrepancyStore) Insert(_ context.Context, d *domain.Discrepancy) error {
	m.singleCalls++
	m.inserted = append(m.inserted, *d)
	return nil
}

func (m *batchMockDiscrepancyStore) InsertBatch(_ context.Context, discs []domain.Discrepancy) error {
	m.batchCalls++
	m.inserted = append(m.inserted, discs...)
	return nil
}

type busyLocker struct {
	acquired   bool
	unlocked   bool
	lockCalls  int
	unlockCall int
}

func (l *busyLocker) Lock(_ context.Context, _ string, _ time.Duration) (bool, error) {
	l.lockCalls++
	return l.acquired, nil
}

func (l *busyLocker) Unlock(_ context.Context, _ string) error {
	l.unlockCall++
	l.unlocked = true
	return nil
}

// ---------------------------------------------------------------------------
// Regression tests
// ---------------------------------------------------------------------------

func TestReconcile_NilLocker_DoesNotPanic(t *testing.T) {
	d := defaultDate()
	gw := &mockTransactionFetcher{txns: []domain.Transaction{reconcilerTx("gw-1", 5000, "USD", d, "ACME")}}
	lg := &mockTransactionFetcher{txns: []domain.Transaction{reconcilerTx("lg-1", 5000, "USD", d, "ACME")}}
	ms := &mockMatchStore{}
	ds := &mockDiscrepancyStore{}
	rs := &mockRunStore{}

	rules := []MatchRule{
		NewExactMatchRule(),
		NewAmountDateMatchRule(2),
		NewFuzzyAmountMatchRule(0.005, 3),
		NewReferenceMatchRule(),
	}
	rec := NewReconciler(NewScorer(rules, 0.70), gw, lg, ms, ds, rs, nil, 100_00, 1000_00)

	res, err := rec.Reconcile(context.Background(), defaultReq())
	require.NoError(t, err)
	assert.Equal(t, 1, res.Matched)
}

func TestReconcile_LockNotAcquired_ReturnsLockedAndDoesNotUnlock(t *testing.T) {
	lk := &busyLocker{acquired: false}
	rules := []MatchRule{NewExactMatchRule()}
	rec := NewReconciler(
		NewScorer(rules, 0.70),
		&mockTransactionFetcher{},
		&mockTransactionFetcher{},
		&mockMatchStore{},
		&mockDiscrepancyStore{},
		&mockRunStore{},
		lk,
		100_00,
		1000_00,
	)

	_, err := rec.Reconcile(context.Background(), defaultReq())
	require.Error(t, err)
	assert.ErrorIs(t, err, domain.ErrReconciliationLocked)
	assert.Equal(t, 1, lk.lockCalls)
	assert.Equal(t, 0, lk.unlockCall, "must not unlock a lock held by another owner")
}

func TestReconcile_ConcurrentInProcessCall_FailsClosed(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})

	blockingFetcher := &blockingTxnFetcher{
		started: started,
		release: release,
	}

	rules := []MatchRule{NewExactMatchRule()}
	rec := NewReconciler(
		NewScorer(rules, 0.70),
		blockingFetcher,
		&mockTransactionFetcher{},
		&mockMatchStore{},
		&mockDiscrepancyStore{},
		&mockRunStore{},
		nil,
		100_00,
		1000_00,
	)

	var wg sync.WaitGroup
	wg.Add(1)
	var firstErr error
	go func() {
		defer wg.Done()
		_, firstErr = rec.Reconcile(context.Background(), defaultReq())
	}()

	<-started
	_, secondErr := rec.Reconcile(context.Background(), defaultReq())
	close(release)
	wg.Wait()

	require.NoError(t, firstErr)
	require.ErrorIs(t, secondErr, domain.ErrReconciliationLocked)
}

type blockingTxnFetcher struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (f *blockingTxnFetcher) FindUnmatched(_ context.Context, _ string, _, _ time.Time) ([]domain.Transaction, error) {
	f.once.Do(func() { close(f.started) })
	<-f.release
	return nil, nil
}

func TestReconcile_UsesBatchStores_EliminatesNPlusOne(t *testing.T) {
	gwTxns, lgTxns := buildMixedDataset(200, 42)
	ms := &batchMockMatchStore{}
	ds := &batchMockDiscrepancyStore{}
	rs := &mockRunStore{}

	rules := []MatchRule{
		NewExactMatchRule(),
		NewAmountDateMatchRule(2),
		NewFuzzyAmountMatchRule(0.005, 3),
		NewReferenceMatchRule(),
	}
	rec := NewReconciler(
		NewScorer(rules, 0.70),
		&mockTransactionFetcher{txns: gwTxns},
		&mockTransactionFetcher{txns: lgTxns},
		ms, ds, rs, nil, 100_00, 1000_00,
	)

	res, err := rec.Reconcile(context.Background(), defaultReq())
	require.NoError(t, err)
	assert.Greater(t, res.Matched, 100)
	assert.Equal(t, 0, ms.singleCalls, "should not perform N+1 single match inserts")
	assert.Equal(t, 1, ms.batchCalls, "should persist all matches in one batch call")
	assert.Equal(t, 0, ds.singleCalls, "should not perform N+1 single discrepancy inserts")
	assert.Equal(t, 1, ds.batchCalls, "should persist all discrepancies in one batch call")
}

func TestReconcile_FailRun_SanitizesSecretsInErrorMessage(t *testing.T) {
	rs := &mockRunStore{}
	secretErr := errors.New("dial postgres://recon:SuperSecret99@db:5432/recon failed with Bearer tok_secret_123")
	rec := NewReconciler(
		NewScorer([]MatchRule{NewExactMatchRule()}, 0.70),
		&mockTransactionFetcher{err: secretErr},
		&mockTransactionFetcher{},
		&mockMatchStore{},
		&mockDiscrepancyStore{},
		rs,
		nil,
		100_00,
		1000_00,
	)

	_, err := rec.Reconcile(context.Background(), defaultReq())
	require.Error(t, err)
	require.NotNil(t, rs.updated)
	assert.Equal(t, domain.RunStatusFailed, rs.updated.Status)
	assert.NotContains(t, rs.updated.ErrorMessage, "SuperSecret99")
	assert.NotContains(t, rs.updated.ErrorMessage, "tok_secret_123")
	assert.Contains(t, rs.updated.ErrorMessage, "[REDACTED]")
}

// TestLedgerIndex_EquivalentToBruteForce verifies that the indexed matcher
// produces the exact same match count, confidences, and rule types as a
// brute-force O(N*M) ScoreAll scan across all 4 built-in rule types.
func TestLedgerIndex_EquivalentToBruteForce(t *testing.T) {
	gwTxns, lgTxns := buildMixedDataset(300, 123)
	// Also inject reverse-direction reference matches & short IDs (<3 chars)
	d := defaultDate()
	gwTxns = append(gwTxns,
		domain.Transaction{
			ID: "gw-revref", ExternalID: "GW-ZZ", Amount: 11111, Currency: "USD",
			Description: "Settlement for LG-REV-9988", OccurredAt: d,
		},
		domain.Transaction{
			ID: "gw-short", ExternalID: "AB", Amount: 22222, Currency: "USD",
			Description: "Short ext test", OccurredAt: d,
		},
		domain.Transaction{
			ID: "gw-short-rev", ExternalID: "GW-LONG", Amount: 33333, Currency: "USD",
			Description: "Contains XY marker", OccurredAt: d,
		},
	)
	lgTxns = append(lgTxns,
		domain.Transaction{
			ID: "lg-revref", ExternalID: "LG-REV-9988", Amount: 99999, Currency: "EUR",
			Description: "Unrelated desc", OccurredAt: d,
		},
		domain.Transaction{
			ID: "lg-short", ExternalID: "LG-SHORT-1", Amount: 88888, Currency: "EUR",
			Description: "Receipt AB confirmed", OccurredAt: d,
		},
		domain.Transaction{
			ID: "lg-short-rev", ExternalID: "XY", Amount: 77777, Currency: "EUR",
			Description: "Unrelated", OccurredAt: d,
		},
	)

	rules := []MatchRule{
		NewExactMatchRule(),
		NewAmountDateMatchRule(2),
		NewFuzzyAmountMatchRule(0.005, 3),
		NewReferenceMatchRule(),
	}
	scorer := NewScorer(rules, 0.70)

	// Brute-force reference matching (deterministic lowest-index tie-breaker)
	bruteMatchedLG := make([]bool, len(lgTxns))
	var bruteResults []ScoredMatch
	for _, gw := range gwTxns {
		var best ScoredMatch
		bestIdx := -1
		for i, lg := range lgTxns {
			if bruteMatchedLG[i] {
				continue
			}
			sm, ok := scorer.Score(gw, lg)
			if !ok {
				continue
			}
			if bestIdx == -1 || sm.Confidence > best.Confidence {
				best = sm
				bestIdx = i
			}
		}
		if bestIdx != -1 {
			bruteMatchedLG[bestIdx] = true
			bruteResults = append(bruteResults, best)
		}
	}

	// Indexed matching
	index := newLedgerIndex(lgTxns, scorer)
	var indexedResults []ScoredMatch
	for _, gw := range gwTxns {
		sm, lgIdx, ok := index.FindBest(gw)
		if ok {
			index.MarkMatched(lgIdx)
			indexedResults = append(indexedResults, sm)
		}
	}

	require.Equal(t, len(bruteResults), len(indexedResults), "match counts must be identical")
	for i := range bruteResults {
		assert.Equal(t, bruteResults[i], indexedResults[i], "mismatch at match %d", i)
	}
}

func TestLedgerIndex_FuzzyAmount_MaxInt64DoesNotOverflow(t *testing.T) {
	d := defaultDate()
	gw := domain.Transaction{
		ID: "gw-max", ExternalID: "GW-MAX", Amount: math.MaxInt64, Currency: "USD",
		Direction: domain.DirectionCredit, OccurredAt: d,
	}
	lgTxns := []domain.Transaction{
		{
			ID: "lg-max", ExternalID: "LG-MAX", Amount: math.MaxInt64 - 1000, Currency: "USD",
			Direction: domain.DirectionCredit, OccurredAt: d.AddDate(0, 0, 1),
		},
	}

	scorer := NewScorer([]MatchRule{NewFuzzyAmountMatchRule(0.005, 3)}, 0.70)
	index := newLedgerIndex(lgTxns, scorer)

	sm, pos, ok := index.FindBest(gw)
	require.True(t, ok, "MaxInt64 fuzzy match must not wrap high bound to MinInt64")
	assert.Equal(t, 0, pos)
	assert.Equal(t, "lg-max", sm.LedgerTxID)
	assert.Equal(t, domain.MatchTypeFuzzyAmount, sm.MatchType)

	// Also verify zero-tolerance fuzzy rule at exact MaxInt64 doesn't wrap low bound.
	exactLG := []domain.Transaction{
		{
			ID: "lg-max-exact", ExternalID: "LG-MAX-EX", Amount: math.MaxInt64, Currency: "USD",
			Direction: domain.DirectionCredit, OccurredAt: d,
		},
	}
	zeroTolScorer := NewScorer([]MatchRule{NewFuzzyAmountMatchRule(0.0, 0)}, 0.70)
	zeroIdx := newLedgerIndex(exactLG, zeroTolScorer)
	sm2, pos2, ok2 := zeroIdx.FindBest(gw)
	require.True(t, ok2)
	assert.Equal(t, 0, pos2)
	assert.Equal(t, "lg-max-exact", sm2.LedgerTxID)
}

// ---------------------------------------------------------------------------
// Benchmarks — Indexed O((N+M) log M) vs Linear O(N*M)
// ---------------------------------------------------------------------------

func buildMixedDataset(n int, seed int64) ([]domain.Transaction, []domain.Transaction) {
	rng := rand.New(rand.NewSource(seed))
	baseDate := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	counterparties := []string{"Acme Corp", "GlobalTech", "PayRight", "ShopNow", "DataFlow"}
	currencies := []string{"USD", "EUR", "GBP"}

	gw := make([]domain.Transaction, 0, n)
	lg := make([]domain.Transaction, 0, n)

	nExact := (n * 75) / 100
	nFuzzyDate := (n * 8) / 100
	nFuzzyAmt := (n * 6) / 100
	nRef := (n * 4) / 100
	nUnmatched := n - nExact - nFuzzyDate - nFuzzyAmt - nRef

	for i := 0; i < nExact; i++ {
		amt := int64(rng.Intn(500000)) + 1000
		cur := currencies[i%len(currencies)]
		cp := counterparties[i%len(counterparties)]
		dt := baseDate.AddDate(0, 0, rng.Intn(20))
		gw = append(gw, domain.Transaction{
			ID: fmt.Sprintf("gw-ex-%d", i), ExternalID: fmt.Sprintf("EXG%06d", i),
			Amount: amt, Currency: cur, Direction: domain.DirectionCredit,
			Counterparty: cp, Description: "Charge", OccurredAt: dt,
		})
		lg = append(lg, domain.Transaction{
			ID: fmt.Sprintf("lg-ex-%d", i), ExternalID: fmt.Sprintf("EXL%06d", i),
			Amount: amt, Currency: cur, Direction: domain.DirectionCredit,
			Counterparty: cp, Description: "Deposit", OccurredAt: dt,
		})
	}

	for i := 0; i < nFuzzyDate; i++ {
		amt := int64(rng.Intn(400000)) + 600000
		cur := currencies[i%len(currencies)]
		dt := baseDate.AddDate(0, 0, rng.Intn(15))
		gw = append(gw, domain.Transaction{
			ID: fmt.Sprintf("gw-fd-%d", i), ExternalID: fmt.Sprintf("FDG%06d", i),
			Amount: amt, Currency: cur, Direction: domain.DirectionCredit,
			Counterparty: "CP-A", Description: "Charge", OccurredAt: dt,
		})
		lg = append(lg, domain.Transaction{
			ID: fmt.Sprintf("lg-fd-%d", i), ExternalID: fmt.Sprintf("FDL%06d", i),
			Amount: amt, Currency: cur, Direction: domain.DirectionCredit,
			Counterparty: "CP-B", Description: "Deposit", OccurredAt: dt.AddDate(0, 0, 2),
		})
	}

	for i := 0; i < nFuzzyAmt; i++ {
		amt := int64(rng.Intn(400000)) + 1100000
		cur := currencies[i%len(currencies)]
		dt := baseDate.AddDate(0, 0, rng.Intn(15))
		gw = append(gw, domain.Transaction{
			ID: fmt.Sprintf("gw-fa-%d", i), ExternalID: fmt.Sprintf("FAG%06d", i),
			Amount: amt, Currency: cur, Direction: domain.DirectionCredit,
			Description: "Charge", OccurredAt: dt,
		})
		lg = append(lg, domain.Transaction{
			ID: fmt.Sprintf("lg-fa-%d", i), ExternalID: fmt.Sprintf("FAL%06d", i),
			Amount: amt + int64(float64(amt)*0.003), Currency: cur, Direction: domain.DirectionCredit,
			Description: "Deposit", OccurredAt: dt.AddDate(0, 0, 1),
		})
	}

	for i := 0; i < nRef; i++ {
		ext := fmt.Sprintf("REFTOKEN%06d", i)
		dt := baseDate.AddDate(0, 0, rng.Intn(15))
		gw = append(gw, domain.Transaction{
			ID: fmt.Sprintf("gw-rf-%d", i), ExternalID: ext,
			Amount: int64(2000000 + i*100), Currency: "USD", Direction: domain.DirectionCredit,
			Description: "Gateway", OccurredAt: dt,
		})
		lg = append(lg, domain.Transaction{
			ID: fmt.Sprintf("lg-rf-%d", i), ExternalID: fmt.Sprintf("RFL%06d", i),
			Amount: int64(3000000 + i*100), Currency: "EUR", Direction: domain.DirectionCredit,
			Description: "Bank credit for " + ext + " settled", OccurredAt: dt,
		})
	}

	for i := 0; i < nUnmatched; i++ {
		dt := baseDate.AddDate(0, 0, rng.Intn(20))
		gw = append(gw, domain.Transaction{
			ID: fmt.Sprintf("gw-um-%d", i), ExternalID: fmt.Sprintf("UMG%06d", i),
			Amount: int64(4000000 + i*137), Currency: "USD", Direction: domain.DirectionCredit,
			Description: "Unmatched gw", OccurredAt: dt,
		})
		lg = append(lg, domain.Transaction{
			ID: fmt.Sprintf("lg-um-%d", i), ExternalID: fmt.Sprintf("UML%06d", i),
			Amount: int64(5000000 + i*191), Currency: "JPY", Direction: domain.DirectionCredit,
			Description: "Unmatched lg", OccurredAt: dt,
		})
	}

	return gw, lg
}

func benchmarkReconcileIndexed(b *testing.B, n int) {
	gwTxns, lgTxns := buildMixedDataset(n, 7)
	rules := []MatchRule{
		NewExactMatchRule(),
		NewAmountDateMatchRule(2),
		NewFuzzyAmountMatchRule(0.005, 3),
		NewReferenceMatchRule(),
	}
	scorer := NewScorer(rules, 0.70)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ms := &batchMockMatchStore{}
		ds := &batchMockDiscrepancyStore{}
		rs := &mockRunStore{}
		rec := NewReconciler(
			scorer,
			&mockTransactionFetcher{txns: gwTxns},
			&mockTransactionFetcher{txns: lgTxns},
			ms, ds, rs, nil, 100_00, 1000_00,
		)
		if _, err := rec.Reconcile(context.Background(), defaultReq()); err != nil {
			b.Fatal(err)
		}
	}
}

func benchmarkLegacyLinearScoreAll(b *testing.B, n int) {
	gwTxns, lgTxns := buildMixedDataset(n, 7)
	rules := []MatchRule{
		NewExactMatchRule(),
		NewAmountDateMatchRule(2),
		NewFuzzyAmountMatchRule(0.005, 3),
		NewReferenceMatchRule(),
	}
	scorer := NewScorer(rules, 0.70)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		matchedLG := make(map[string]bool, len(lgTxns))
		for _, gw := range gwTxns {
			var candidates []domain.Transaction
			for _, lg := range lgTxns {
				if !matchedLG[lg.ID] {
					candidates = append(candidates, lg)
				}
			}
			scored := scorer.ScoreAll(gw, candidates)
			if len(scored) > 0 {
				matchedLG[scored[0].LedgerTxID] = true
			}
		}
	}
}

func BenchmarkReconcile_Indexed_500(b *testing.B)        { benchmarkReconcileIndexed(b, 500) }
func BenchmarkReconcile_LinearBaseline_500(b *testing.B) { benchmarkLegacyLinearScoreAll(b, 500) }
func BenchmarkReconcile_Indexed_2000(b *testing.B)       { benchmarkReconcileIndexed(b, 2000) }
func BenchmarkReconcile_LinearBaseline_2000(b *testing.B) {
	benchmarkLegacyLinearScoreAll(b, 2000)
}
func BenchmarkReconcile_Indexed_5000(b *testing.B) { benchmarkReconcileIndexed(b, 5000) }
