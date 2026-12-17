package db

import (
	"context"
	_ "embed"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/amrylil/mcp-omni-gateway/internal/config"
)

//go:embed migrations/001_init.sql
var initMigrationSQL string

// NewPool initializes a PostgreSQL pgxpool.Pool and verifies connectivity with Ping.
func NewPool(ctx context.Context, cfg config.DatabaseConfig) (*pgxpool.Pool, error) {
	poolCfg, err := pgxpool.ParseConfig(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse DATABASE_URL: %w", err)
	}
	if cfg.MaxConns > 0 {
		poolCfg.MaxConns = cfg.MaxConns
	} else {
		poolCfg.MaxConns = 10
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	pool, err := pgxpool.NewWithConfig(reqCtx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create PostgreSQL pool: %w", err)
	}
	if err := pool.Ping(reqCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("failed to ping PostgreSQL: %w", err)
	}
	return pool, nil
}

// Migrate runs idempotent schema migrations and creates the HNSW cosine index when embeddingDim <= 2000.
func Migrate(ctx context.Context, pool *pgxpool.Pool, embeddingDim int) error {
	if pool == nil {
		return nil
	}
	if embeddingDim <= 0 || embeddingDim > 4096 {
		embeddingDim = 768
	}

	sqlText := strings.ReplaceAll(initMigrationSQL, "{{EMBEDDING_DIM}}", strconv.Itoa(embeddingDim))
	if _, err := pool.Exec(ctx, sqlText); err != nil {
		return fmt.Errorf("failed to run PostgreSQL migration: %w", err)
	}

	// Standard pgvector vector HNSW index supports up to 2000 dimensions.
	if embeddingDim <= 2000 {
		const hnswSQL = `CREATE INDEX IF NOT EXISTS idx_rag_chunks_embedding_hnsw ON rag_chunks USING hnsw (embedding vector_cosine_ops);`
		if _, err := pool.Exec(ctx, hnswSQL); err != nil {
			return fmt.Errorf("failed to create HNSW pgvector index: %w", err)
		}
	}
	return nil
}
