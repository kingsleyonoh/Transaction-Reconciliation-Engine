package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"

	"github.com/kingsleyonoh/transaction-reconciliation-engine/internal/domain"
	"github.com/kingsleyonoh/transaction-reconciliation-engine/internal/repository"
)

// redisDedupTTL is the cache duration for dedup keys in Redis.
const redisDedupTTL = 24 * time.Hour

// Ingester handles normalizing and storing transactions from any source.
type Ingester struct {
	repo   repository.TransactionRepository
	redis  *redis.Client // nil = Redis unavailable, fall back to PostgreSQL only
	logger zerolog.Logger
}

// NewIngester creates a new Ingester. The redis client may be nil.
func NewIngester(repo repository.TransactionRepository, redisClient *redis.Client, logger zerolog.Logger) *Ingester {
	return &Ingester{
		repo:   repo,
		redis:  redisClient,
		logger: logger,
	}
}

// Ingest validates, deduplicates, and stores a single transaction.
func (ing *Ingester) Ingest(ctx context.Context, req domain.IngestRequest) (domain.IngestResult, error) {
	// 1. Validate
	if err := validate(req); err != nil {
		return domain.IngestResult{Status: domain.IngestStatusError}, err
	}

	// 2. Generate dedup key
	key := DedupKey(req.SourceID, req.ExternalID)

	// 3. Redis dedup check
	if ing.redis != nil {
		cachedID, err := ing.redis.Get(ctx, "dedup:"+key).Result()
		if err == nil && cachedID != "" {
			return domain.IngestResult{
				TransactionID: cachedID,
				Status:        domain.IngestStatusDuplicate,
			}, nil
		}
		if err != nil && err != redis.Nil {
			ing.logger.Warn().Str("key", key).Err(err).Msg("redis GET dedup failed, falling through to PostgreSQL")
		}
	}

	// 4. PostgreSQL dedup fallback
	existing, err := ing.repo.FindByDedupKey(ctx, key)
	if err != nil {
		return domain.IngestResult{Status: domain.IngestStatusError}, domain.NewInternalError("checking dedup in DB", err)
	}
	if existing != nil {
		// Re-populate Redis cache if available
		if ing.redis != nil {
			if err := ing.redis.Set(ctx, "dedup:"+key, existing.ID, redisDedupTTL).Err(); err != nil {
				ing.logger.Warn().Str("key", key).Err(err).Msg("redis SET dedup failed")
			}
		}
		return domain.IngestResult{
			TransactionID: existing.ID,
			Status:        domain.IngestStatusDuplicate,
		}, nil
	}

	// 5. Build transaction
	tx := buildTransaction(req, key)

	// 6. Insert (ON CONFLICT DO NOTHING handles races)
	inserted, err := ing.repo.Insert(ctx, &tx)
	if err != nil {
		return domain.IngestResult{Status: domain.IngestStatusError}, domain.NewInternalError("inserting transaction", err)
	}

	// Race condition: another goroutine inserted between our check and insert
	if !inserted {
		return domain.IngestResult{
			TransactionID: tx.ID,
			Status:        domain.IngestStatusDuplicate,
		}, nil
	}

	// 7. Cache dedup key in Redis
	if ing.redis != nil {
		if err := ing.redis.Set(ctx, "dedup:"+key, tx.ID, redisDedupTTL).Err(); err != nil {
			ing.logger.Warn().Str("key", key).Err(err).Msg("redis SET dedup failed")
		}
	}

	// 8. Return result
	return domain.IngestResult{
		TransactionID: tx.ID,
		Status:        domain.IngestStatusCreated,
	}, nil
}

// IngestBatch validates, deduplicates, and stores a batch of transactions using bulk
// Redis MGET/pipeline and PostgreSQL FindByDedupKeys/InsertBatch to eliminate N+1 roundtrips.
func (ing *Ingester) IngestBatch(ctx context.Context, reqs []domain.IngestRequest) []domain.IngestResult {
	results := make([]domain.IngestResult, len(reqs))
	if len(reqs) == 0 {
		return results
	}

	type pendingItem struct {
		reqIdx int
		req    domain.IngestRequest
		key    string
	}

	seenIdxByKey := make(map[string]int, len(reqs))
	intraBatchDupOf := make(map[int]int)
	unique := make([]pendingItem, 0, len(reqs))

	// 1. Validate & deduplicate within the batch
	for i, req := range reqs {
		if err := validate(req); err != nil {
			results[i] = domain.IngestResult{Status: domain.IngestStatusError}
			continue
		}
		key := DedupKey(req.SourceID, req.ExternalID)
		if firstIdx, dup := seenIdxByKey[key]; dup {
			intraBatchDupOf[i] = firstIdx
			continue
		}
		seenIdxByKey[key] = i
		unique = append(unique, pendingItem{reqIdx: i, req: req, key: key})
	}

	if len(unique) == 0 {
		return results
	}

	// 2. Bulk Redis dedup check (1 roundtrip)
	remaining := unique
	if ing.redis != nil {
		redisKeys := make([]string, len(unique))
		for i, item := range unique {
			redisKeys[i] = "dedup:" + item.key
		}
		vals, err := ing.redis.MGet(ctx, redisKeys...).Result()
		if err != nil {
			ing.logger.Warn().Err(err).Msg("redis MGET dedup failed, falling through to PostgreSQL")
		} else if len(vals) == len(unique) {
			next := make([]pendingItem, 0, len(unique))
			for i, item := range unique {
				if cachedID, ok := vals[i].(string); ok && cachedID != "" {
					results[item.reqIdx] = domain.IngestResult{
						TransactionID: cachedID,
						Status:        domain.IngestStatusDuplicate,
					}
					continue
				}
				next = append(next, item)
			}
			remaining = next
		}
	}

	// 3. Bulk PostgreSQL dedup lookup (1 query instead of N)
	cacheToPopulate := make(map[string]string)
	toInsertItems := remaining
	if len(remaining) > 0 {
		lookupKeys := make([]string, len(remaining))
		for i, item := range remaining {
			lookupKeys[i] = item.key
		}
		existingMap, err := ing.repo.FindByDedupKeys(ctx, lookupKeys)
		if err != nil {
			ing.logger.Error().Err(err).Msg("batch dedup DB lookup failed")
			for _, item := range remaining {
				results[item.reqIdx] = domain.IngestResult{Status: domain.IngestStatusError}
			}
			toInsertItems = nil
		} else {
			next := make([]pendingItem, 0, len(remaining))
			for _, item := range remaining {
				if existingID, ok := existingMap[item.key]; ok {
					results[item.reqIdx] = domain.IngestResult{
						TransactionID: existingID,
						Status:        domain.IngestStatusDuplicate,
					}
					cacheToPopulate[item.key] = existingID
					continue
				}
				next = append(next, item)
			}
			toInsertItems = next
		}
	}

	// 4. Bulk PostgreSQL insert (chunked multi-row INSERT inside a transaction)
	if len(toInsertItems) > 0 {
		txs := make([]domain.Transaction, len(toInsertItems))
		newKeys := make([]string, len(toInsertItems))
		for i, item := range toInsertItems {
			txs[i] = buildTransaction(item.req, item.key)
			newKeys[i] = item.key
		}

		insertedCount, err := ing.repo.InsertBatch(ctx, txs)
		if err != nil {
			// Batch insert can fail if a single row violates a FK constraint (e.g., bad source_id);
			// fall back per item so valid rows still succeed and only failing rows return errors.
			for i, item := range toInsertItems {
				ok, itemErr := ing.repo.Insert(ctx, &txs[i])
				if itemErr != nil {
					results[item.reqIdx] = domain.IngestResult{Status: domain.IngestStatusError}
					continue
				}
				if !ok {
					results[item.reqIdx] = domain.IngestResult{
						TransactionID: txs[i].ID,
						Status:        domain.IngestStatusDuplicate,
					}
					continue
				}
				results[item.reqIdx] = domain.IngestResult{
					TransactionID: txs[i].ID,
					Status:        domain.IngestStatusCreated,
				}
				cacheToPopulate[item.key] = txs[i].ID
			}
		} else if insertedCount == len(txs) {
			for i, item := range toInsertItems {
				results[item.reqIdx] = domain.IngestResult{
					TransactionID: txs[i].ID,
					Status:        domain.IngestStatusCreated,
				}
				cacheToPopulate[item.key] = txs[i].ID
			}
		} else {
			// Concurrent race inserted some rows between FindByDedupKeys and InsertBatch.
			persisted, lookupErr := ing.repo.FindByDedupKeys(ctx, newKeys)
			if lookupErr != nil {
				ing.logger.Error().
					Err(domain.NewInternalError("post-insert batch dedup DB lookup", lookupErr)).
					Int("batch_size", len(toInsertItems)).
					Int("inserted_count", insertedCount).
					Msg("failed to reconcile post-insert batch dedup keys")
				for _, item := range toInsertItems {
					results[item.reqIdx] = domain.IngestResult{Status: domain.IngestStatusError}
				}
			} else {
				for i, item := range toInsertItems {
					persistedID, ok := persisted[item.key]
					if !ok || persistedID == "" {
						ing.logger.Error().
							Str("key", item.key).
							Str("source_id", item.req.SourceID).
							Str("external_id", item.req.ExternalID).
							Msg("transaction missing from DB after partial batch insert")
						results[item.reqIdx] = domain.IngestResult{Status: domain.IngestStatusError}
						continue
					}
					if persistedID != txs[i].ID {
						results[item.reqIdx] = domain.IngestResult{
							TransactionID: persistedID,
							Status:        domain.IngestStatusDuplicate,
						}
						cacheToPopulate[item.key] = persistedID
					} else {
						results[item.reqIdx] = domain.IngestResult{
							TransactionID: persistedID,
							Status:        domain.IngestStatusCreated,
						}
						cacheToPopulate[item.key] = persistedID
					}
				}
			}
		}
	}

	// 5. Populate Redis cache in a single pipelined roundtrip
	if ing.redis != nil && len(cacheToPopulate) > 0 {
		pipe := ing.redis.Pipeline()
		for k, id := range cacheToPopulate {
			pipe.Set(ctx, "dedup:"+k, id, redisDedupTTL)
		}
		if _, err := pipe.Exec(ctx); err != nil {
			ing.logger.Warn().Err(err).Msg("redis pipeline SET dedup failed")
		}
	}

	// 6. Resolve intra-batch duplicates using the first occurrence's TransactionID
	for dupIdx, firstIdx := range intraBatchDupOf {
		first := results[firstIdx]
		if first.Status == domain.IngestStatusError {
			results[dupIdx] = domain.IngestResult{Status: domain.IngestStatusError}
		} else {
			results[dupIdx] = domain.IngestResult{
				TransactionID: first.TransactionID,
				Status:        domain.IngestStatusDuplicate,
			}
		}
	}

	return results
}

func buildTransaction(req domain.IngestRequest, dedupKey string) domain.Transaction {
	rawData := req.RawData
	if len(rawData) == 0 {
		rawData = []byte("{}")
	}
	return domain.Transaction{
		ID:           uuid.New().String(),
		SourceID:     req.SourceID,
		ExternalID:   req.ExternalID,
		Amount:       req.Amount,
		Currency:     req.Currency,
		Direction:    req.Direction,
		Description:  req.Description,
		Counterparty: req.Counterparty,
		OccurredAt:   req.OccurredAt,
		RawData:      rawData,
		DedupKey:     dedupKey,
	}
}

// DedupKey computes the sha256 deduplication key for a source_id + external_id pair.
func DedupKey(sourceID, externalID string) string {
	h := sha256.Sum256([]byte(sourceID + externalID))
	return hex.EncodeToString(h[:])
}

// validate checks all required fields and business rules on an IngestRequest.
func validate(req domain.IngestRequest) error {
	if req.SourceID == "" {
		return domain.NewValidationError("source_id is required")
	}
	if req.ExternalID == "" {
		return domain.NewValidationError("external_id is required")
	}
	if !domain.ValidCurrency(req.Currency) {
		return domain.NewValidationError(fmt.Sprintf("invalid currency code: %q", req.Currency))
	}
	if req.Direction != domain.DirectionCredit && req.Direction != domain.DirectionDebit {
		return domain.NewValidationError(fmt.Sprintf("invalid direction: %q (must be %q or %q)", req.Direction, domain.DirectionCredit, domain.DirectionDebit))
	}
	if req.OccurredAt.IsZero() {
		return domain.NewValidationError("occurred_at is required")
	}
	if req.OccurredAt.After(time.Now()) {
		return domain.NewValidationError("occurred_at cannot be in the future")
	}
	return nil
}
