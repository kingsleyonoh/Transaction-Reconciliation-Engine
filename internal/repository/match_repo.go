package repository

import (
	"context"
	"fmt"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/kingsleyonoh/transaction-reconciliation-engine/internal/domain"
)

const matchInsertChunkSize = 500 // 500 * 9 params = 4,500 << 65,535 PostgreSQL limit

// MatchRepository defines data access operations for matches.
type MatchRepository interface {
	Insert(ctx context.Context, m *domain.Match) error
	InsertBatch(ctx context.Context, matches []domain.Match) error
	FindByRunID(ctx context.Context, runID string) ([]domain.Match, error)
	CountByRunID(ctx context.Context, runID string) (int, error)
}

type matchRepo struct {
	db *sqlx.DB
}

// NewMatchRepo creates a new MatchRepository backed by PostgreSQL.
func NewMatchRepo(db *sqlx.DB) MatchRepository {
	return &matchRepo{db: db}
}

func (r *matchRepo) Insert(ctx context.Context, m *domain.Match) error {
	query := `
		INSERT INTO matches (id, gateway_tx_id, ledger_tx_id, match_type, confidence,
			matched_by, match_rule, run_id, notes)
		VALUES (:id, :gateway_tx_id, :ledger_tx_id, :match_type, :confidence,
			:matched_by, :match_rule, :run_id, :notes)`

	_, err := r.db.NamedExecContext(ctx, query, m)
	if err != nil {
		return fmt.Errorf("inserting match: %w", err)
	}
	return nil
}

func (r *matchRepo) InsertBatch(ctx context.Context, matches []domain.Match) error {
	if len(matches) == 0 {
		return nil
	}

	dbTx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting match batch insert: %w", err)
	}
	defer func() { _ = dbTx.Rollback() }()

	for start := 0; start < len(matches); start += matchInsertChunkSize {
		end := start + matchInsertChunkSize
		if end > len(matches) {
			end = len(matches)
		}
		chunk := matches[start:end]

		var sb strings.Builder
		sb.WriteString(`INSERT INTO matches (id, gateway_tx_id, ledger_tx_id, match_type, confidence,
			matched_by, match_rule, run_id, notes) VALUES `)

		args := make([]interface{}, 0, len(chunk)*9)
		for i, m := range chunk {
			if i > 0 {
				sb.WriteString(", ")
			}
			base := i*9 + 1
			fmt.Fprintf(&sb, "($%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d)",
				base, base+1, base+2, base+3, base+4, base+5, base+6, base+7, base+8)
			args = append(args,
				m.ID, m.GatewayTxID, m.LedgerTxID, m.MatchType, m.Confidence,
				m.MatchedBy, m.MatchRule, m.RunID, m.Notes,
			)
		}
		sb.WriteString(" ON CONFLICT (gateway_tx_id, ledger_tx_id) DO NOTHING")

		if _, err := dbTx.ExecContext(ctx, sb.String(), args...); err != nil {
			return fmt.Errorf("batch inserting matches: %w", err)
		}
	}

	if err := dbTx.Commit(); err != nil {
		return fmt.Errorf("committing match batch insert: %w", err)
	}
	return nil
}

func (r *matchRepo) FindByRunID(ctx context.Context, runID string) ([]domain.Match, error) {
	var matches []domain.Match
	err := r.db.SelectContext(ctx, &matches,
		"SELECT * FROM matches WHERE run_id = $1 ORDER BY created_at", runID)
	if err != nil {
		return nil, fmt.Errorf("finding matches by run ID: %w", err)
	}
	return matches, nil
}

func (r *matchRepo) CountByRunID(ctx context.Context, runID string) (int, error) {
	var count int
	err := r.db.GetContext(ctx, &count, "SELECT COUNT(*) FROM matches WHERE run_id = $1", runID)
	if err != nil {
		return 0, fmt.Errorf("counting matches by run ID: %w", err)
	}
	return count, nil
}
