package repository

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/kingsleyonoh/transaction-reconciliation-engine/internal/domain"
)

const (
	txInsertChunkSize   = 500  // 500 * 11 params = 5,500 << 65,535 PostgreSQL limit
	dedupLookupChunkLen = 1000 // bounded IN-clause chunk size
)

// TransactionRepository defines data access operations for transactions.
type TransactionRepository interface {
	// Insert inserts a transaction. Returns true if the row was inserted (not a duplicate).
	Insert(ctx context.Context, tx *domain.Transaction) (bool, error)
	// InsertBatch inserts multiple transactions at once. Returns the count of actually inserted rows.
	InsertBatch(ctx context.Context, txs []domain.Transaction) (int, error)
	// FindByDedupKey returns a transaction by its dedup_key, or nil if not found.
	FindByDedupKey(ctx context.Context, dedupKey string) (*domain.Transaction, error)
	// FindByDedupKeys returns a map of dedup_key -> transaction ID for all matching keys.
	FindByDedupKeys(ctx context.Context, dedupKeys []string) (map[string]string, error)
	// FindUnmatched returns transactions for a source that have no matching entry, within the date range.
	FindUnmatched(ctx context.Context, sourceID string, from, to time.Time) ([]domain.Transaction, error)
}

type transactionRepo struct {
	db *sqlx.DB
}

// NewTransactionRepo creates a new TransactionRepository backed by PostgreSQL.
func NewTransactionRepo(db *sqlx.DB) TransactionRepository {
	return &transactionRepo{db: db}
}

func (r *transactionRepo) Insert(ctx context.Context, tx *domain.Transaction) (bool, error) {
	query := `
		INSERT INTO transactions (id, source_id, external_id, amount, currency, direction,
			description, counterparty, occurred_at, raw_data, dedup_key)
		VALUES (:id, :source_id, :external_id, :amount, :currency, :direction,
			:description, :counterparty, :occurred_at, :raw_data, :dedup_key)
		ON CONFLICT (dedup_key) DO NOTHING`

	result, err := r.db.NamedExecContext(ctx, query, tx)
	if err != nil {
		return false, fmt.Errorf("inserting transaction: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("checking rows affected: %w", err)
	}

	return rows > 0, nil
}

func (r *transactionRepo) InsertBatch(ctx context.Context, txs []domain.Transaction) (int, error) {
	if len(txs) == 0 {
		return 0, nil
	}

	dbTx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("starting transaction batch insert: %w", err)
	}
	defer func() { _ = dbTx.Rollback() }()

	totalInserted := 0
	for start := 0; start < len(txs); start += txInsertChunkSize {
		end := start + txInsertChunkSize
		if end > len(txs) {
			end = len(txs)
		}
		chunk := txs[start:end]

		var sb strings.Builder
		sb.WriteString(`INSERT INTO transactions (id, source_id, external_id, amount, currency, direction,
			description, counterparty, occurred_at, raw_data, dedup_key) VALUES `)

		args := make([]interface{}, 0, len(chunk)*11)
		for i, tx := range chunk {
			if i > 0 {
				sb.WriteString(", ")
			}
			base := i*11 + 1
			fmt.Fprintf(&sb, "($%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d)",
				base, base+1, base+2, base+3, base+4, base+5,
				base+6, base+7, base+8, base+9, base+10)

			rawData := tx.RawData
			if len(rawData) == 0 {
				rawData = []byte("{}")
			}
			args = append(args,
				tx.ID, tx.SourceID, tx.ExternalID, tx.Amount, tx.Currency, tx.Direction,
				tx.Description, tx.Counterparty, tx.OccurredAt, rawData, tx.DedupKey,
			)
		}
		sb.WriteString(" ON CONFLICT (dedup_key) DO NOTHING")

		result, err := dbTx.ExecContext(ctx, sb.String(), args...)
		if err != nil {
			return 0, fmt.Errorf("batch inserting transactions: %w", err)
		}

		rows, err := result.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("checking rows affected: %w", err)
		}
		totalInserted += int(rows)
	}

	if err := dbTx.Commit(); err != nil {
		return 0, fmt.Errorf("committing transaction batch insert: %w", err)
	}

	return totalInserted, nil
}

func (r *transactionRepo) FindByDedupKey(ctx context.Context, dedupKey string) (*domain.Transaction, error) {
	var tx domain.Transaction
	err := r.db.GetContext(ctx, &tx, "SELECT * FROM transactions WHERE dedup_key = $1", dedupKey)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("finding transaction by dedup key: %w", err)
	}
	return &tx, nil
}

func (r *transactionRepo) FindByDedupKeys(ctx context.Context, dedupKeys []string) (map[string]string, error) {
	result := make(map[string]string, len(dedupKeys))
	if len(dedupKeys) == 0 {
		return result, nil
	}

	type dedupRow struct {
		ID       string `db:"id"`
		DedupKey string `db:"dedup_key"`
	}

	for start := 0; start < len(dedupKeys); start += dedupLookupChunkLen {
		end := start + dedupLookupChunkLen
		if end > len(dedupKeys) {
			end = len(dedupKeys)
		}
		chunk := dedupKeys[start:end]

		var sb strings.Builder
		sb.WriteString("SELECT id, dedup_key FROM transactions WHERE dedup_key IN (")
		args := make([]interface{}, len(chunk))
		for i, k := range chunk {
			if i > 0 {
				sb.WriteString(", ")
			}
			fmt.Fprintf(&sb, "$%d", i+1)
			args[i] = k
		}
		sb.WriteByte(')')

		var rows []dedupRow
		if err := r.db.SelectContext(ctx, &rows, sb.String(), args...); err != nil {
			return nil, fmt.Errorf("finding transactions by dedup keys: %w", err)
		}
		for _, row := range rows {
			result[row.DedupKey] = row.ID
		}
	}

	return result, nil
}

func (r *transactionRepo) FindUnmatched(ctx context.Context, sourceID string, from, to time.Time) ([]domain.Transaction, error) {
	var query string
	var args []interface{}

	// Use NOT EXISTS anti-joins so PostgreSQL can leverage idx_matches_gateway_tx_id
	// and idx_matches_ledger_tx_id instead of materializing a full UNION subquery.
	if sourceID != "" {
		query = `
		SELECT t.* FROM transactions t
		WHERE t.source_id = $1
		  AND t.occurred_at >= $2
		  AND t.occurred_at <= $3
		  AND NOT EXISTS (SELECT 1 FROM matches m WHERE m.gateway_tx_id = t.id)
		  AND NOT EXISTS (SELECT 1 FROM matches m WHERE m.ledger_tx_id = t.id)
		ORDER BY t.occurred_at`
		args = []interface{}{sourceID, from, to}
	} else {
		query = `
		SELECT t.* FROM transactions t
		WHERE t.occurred_at >= $1
		  AND t.occurred_at <= $2
		  AND NOT EXISTS (SELECT 1 FROM matches m WHERE m.gateway_tx_id = t.id)
		  AND NOT EXISTS (SELECT 1 FROM matches m WHERE m.ledger_tx_id = t.id)
		ORDER BY t.occurred_at`
		args = []interface{}{from, to}
	}

	var txs []domain.Transaction
	err := r.db.SelectContext(ctx, &txs, query, args...)
	if err != nil {
		return nil, fmt.Errorf("finding unmatched transactions: %w", err)
	}
	return txs, nil
}
