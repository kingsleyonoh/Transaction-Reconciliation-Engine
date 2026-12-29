package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq" // PostgreSQL driver

	"github.com/kingsleyonoh/transaction-reconciliation-engine/internal/domain"
)

const (
	defaultDBMaxOpenConns    = 25
	maxAllowedDBOpenConns    = 100
	defaultDBMaxIdleConns    = 5
	defaultDBConnMaxLifetime = 5 * time.Minute
	defaultDBConnMaxIdleTime = 2 * time.Minute
	defaultDBConnectTimeout  = 10 * time.Second
)

// DBPoolConfig controls PostgreSQL connection pool bounds.
type DBPoolConfig struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
}

// DefaultDBPoolConfig returns safe, bounded defaults for PostgreSQL pooling.
func DefaultDBPoolConfig() DBPoolConfig {
	return DBPoolConfig{
		MaxOpenConns:    defaultDBMaxOpenConns,
		MaxIdleConns:    defaultDBMaxIdleConns,
		ConnMaxLifetime: defaultDBConnMaxLifetime,
		ConnMaxIdleTime: defaultDBConnMaxIdleTime,
	}
}

// Normalized returns a copy of the pool configuration clamped to safe bounds.
func (c DBPoolConfig) Normalized() DBPoolConfig {
	out := c
	if out.MaxOpenConns <= 0 {
		out.MaxOpenConns = defaultDBMaxOpenConns
	}
	if out.MaxOpenConns > maxAllowedDBOpenConns {
		out.MaxOpenConns = maxAllowedDBOpenConns
	}
	if out.MaxIdleConns < 0 {
		out.MaxIdleConns = defaultDBMaxIdleConns
	}
	if out.MaxIdleConns > out.MaxOpenConns {
		out.MaxIdleConns = out.MaxOpenConns
	}
	if out.ConnMaxLifetime <= 0 {
		out.ConnMaxLifetime = defaultDBConnMaxLifetime
	}
	if out.ConnMaxIdleTime <= 0 {
		out.ConnMaxIdleTime = defaultDBConnMaxIdleTime
	}
	return out
}

// NewPostgresPool opens a bounded connection pool to PostgreSQL and verifies connectivity.
func NewPostgresPool(databaseURL string) (*sqlx.DB, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultDBConnectTimeout)
	defer cancel()
	return NewPostgresPoolWithConfig(ctx, databaseURL, DefaultDBPoolConfig())
}

// NewPostgresPoolWithConfig opens a bounded PostgreSQL connection pool using the supplied settings.
func NewPostgresPoolWithConfig(ctx context.Context, databaseURL string, cfg DBPoolConfig) (*sqlx.DB, error) {
	poolCfg := cfg.Normalized()

	db, err := sqlx.Open("postgres", databaseURL)
	if err != nil {
		return nil, fmt.Errorf("opening postgres connection: %s", domain.RedactSecrets(err.Error()))
	}

	db.SetMaxOpenConns(poolCfg.MaxOpenConns)
	db.SetMaxIdleConns(poolCfg.MaxIdleConns)
	db.SetConnMaxLifetime(poolCfg.ConnMaxLifetime)
	db.SetConnMaxIdleTime(poolCfg.ConnMaxIdleTime)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connecting to postgres: %s", domain.RedactSecrets(err.Error()))
	}

	return db, nil
}
