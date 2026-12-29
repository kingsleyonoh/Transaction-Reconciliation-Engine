package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/kingsleyonoh/transaction-reconciliation-engine/internal/domain"
)

const (
	defaultRedisPoolSize     = 20
	defaultRedisMinIdleConns = 2
	defaultRedisDialTimeout  = 5 * time.Second
	defaultRedisReadTimeout  = 3 * time.Second
	defaultRedisWriteTimeout = 3 * time.Second
	defaultRedisPoolTimeout  = 4 * time.Second
	defaultRedisPingTimeout  = 5 * time.Second
)

// NewRedisClient creates a bounded Redis client from a URL and verifies connectivity.
func NewRedisClient(redisURL string) (*redis.Client, error) {
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("parsing redis URL: %s", domain.RedactSecrets(err.Error()))
	}

	if opts.PoolSize <= 0 {
		opts.PoolSize = defaultRedisPoolSize
	}
	if opts.MinIdleConns <= 0 {
		opts.MinIdleConns = defaultRedisMinIdleConns
	}
	if opts.DialTimeout <= 0 {
		opts.DialTimeout = defaultRedisDialTimeout
	}
	if opts.ReadTimeout <= 0 {
		opts.ReadTimeout = defaultRedisReadTimeout
	}
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = defaultRedisWriteTimeout
	}
	if opts.PoolTimeout <= 0 {
		opts.PoolTimeout = defaultRedisPoolTimeout
	}

	client := redis.NewClient(opts)

	ctx, cancel := context.WithTimeout(context.Background(), defaultRedisPingTimeout)
	defer cancel()

	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("pinging redis: %s", domain.RedactSecrets(err.Error()))
	}

	return client, nil
}
