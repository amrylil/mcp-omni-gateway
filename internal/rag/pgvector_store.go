package rag

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ChunkVector pairs a chunk's index, optional source page, and text with its embedding vector.
type ChunkVector struct {
	ChunkIdx   int
	PageNumber int
	Content    string
	Vector     []float32
}

// PointPayload holds indexed knowledge-base metadata stored in PostgreSQL + pgvector.
type PointPayload struct {
	DocID      string `json:"doc_id"`
	Title      string `json:"title"`
	Category   string `json:"category"`
	Source     string `json:"source,omitempty"`
	Section    string `json:"section,omitempty"`
	Year       int    `json:"year,omitempty"`
	IsActive   bool   `json:"is_active"`
	ChunkIdx   int    `json:"chunk_idx"`
	PageNumber int    `json:"page_number,omitempty"`
	Content    string `json:"content"`
}

// SearchHit represents a single matching chunk returned by hybrid vector + full-text search.
type SearchHit struct {
	ID      string       `json:"id"`
	Score   float64      `json:"score"`
	Payload PointPayload `json:"payload"`
}

// DocumentSummary describes an indexed document and its chunk count for Admin RAG management.
type DocumentSummary struct {
	DocID       string    `json:"doc_id"`
	Title       string    `json:"title"`
	Category    string    `json:"category"`
	Source      string    `json:"source,omitempty"`
	Section     string    `json:"section,omitempty"`
	Year        int       `json:"year,omitempty"`
	IsActive    bool      `json:"is_active"`
	ChunksCount int       `json:"chunks_count"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// VectorStore abstracts PostgreSQL + pgvector storage for RAG ingestion, listing, toggling, and hybrid search.
type VectorStore interface {
	IsConfigured() bool
	Ping(ctx context.Context) error
	UpsertDocument(ctx context.Context, doc DocumentInput, chunks []ChunkVector) error
	DeleteByDocID(ctx context.Context, docID string) error
	ListDocuments(ctx context.Context, category string) ([]DocumentSummary, error)
	SetDocumentActive(ctx context.Context, docID string, active bool) error
	Search(ctx context.Context, queryText string, vector []float32, category string, limit int, scoreThreshold float64) ([]SearchHit, error)
}

// PGVectorStore implements VectorStore using PostgreSQL + pgvector via pgxpool.
type PGVectorStore struct {
	pool    *pgxpool.Pool
	timeout time.Duration
}

// NewPGVectorStore initializes a PostgreSQL + pgvector VectorStore.
func NewPGVectorStore(pool *pgxpool.Pool, timeout time.Duration) *PGVectorStore {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &PGVectorStore{
		pool:    pool,
		timeout: timeout,
	}
}

// IsConfigured reports whether the PostgreSQL pool is initialized.
func (s *PGVectorStore) IsConfigured() bool {
	return s != nil && s.pool != nil
}

// Ping verifies PostgreSQL connectivity.
func (s *PGVectorStore) Ping(ctx context.Context) error {
	if !s.IsConfigured() {
		return nil
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	return s.pool.Ping(reqCtx)
}

// UpsertDocument stores or replaces a document and all of its chunk embeddings in a single ACID transaction.
func (s *PGVectorStore) UpsertDocument(ctx context.Context, doc DocumentInput, chunks []ChunkVector) error {
	if !s.IsConfigured() {
		return fmt.Errorf("PostgreSQL (DATABASE_URL) is not configured")
	}

	reqCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	tx, err := s.pool.Begin(reqCtx)
	if err != nil {
		return fmt.Errorf("failed to start PostgreSQL transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(reqCtx) }()

	const upsertDocSQL = `
INSERT INTO rag_documents (doc_id, title, category, source, section, year, is_active, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, TRUE, NOW())
ON CONFLICT (doc_id) DO UPDATE SET
    title = EXCLUDED.title,
    category = EXCLUDED.category,
    source = EXCLUDED.source,
    section = EXCLUDED.section,
    year = EXCLUDED.year,
    is_active = TRUE,
    updated_at = NOW()`

	if _, err := tx.Exec(reqCtx, upsertDocSQL, doc.DocID, doc.Title, doc.Category, doc.Source, doc.Section, doc.Year); err != nil {
		return fmt.Errorf("failed to save RAG document metadata: %w", err)
	}

	if _, err := tx.Exec(reqCtx, `DELETE FROM rag_chunks WHERE doc_id = $1`, doc.DocID); err != nil {
		return fmt.Errorf("failed to clear previous chunks: %w", err)
	}

	const insertChunkSQL = `
INSERT INTO rag_chunks (doc_id, chunk_idx, page_number, content, embedding)
VALUES ($1, $2, $3, $4, $5::vector)`

	for _, ch := range chunks {
		vecLit := formatPGVector(ch.Vector)
		if _, err := tx.Exec(reqCtx, insertChunkSQL, doc.DocID, ch.ChunkIdx, ch.PageNumber, ch.Content, vecLit); err != nil {
			return fmt.Errorf("failed to insert chunk #%d into pgvector: %w", ch.ChunkIdx, err)
		}
	}

	if err := tx.Commit(reqCtx); err != nil {
		return fmt.Errorf("failed to commit RAG document transaction: %w", err)
	}
	return nil
}

// DeleteByDocID deletes the document (and cascades to rag_chunks).
func (s *PGVectorStore) DeleteByDocID(ctx context.Context, docID string) error {
	if !s.IsConfigured() {
		return fmt.Errorf("PostgreSQL (DATABASE_URL) is not configured")
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	if _, err := s.pool.Exec(reqCtx, `DELETE FROM rag_documents WHERE doc_id = $1`, docID); err != nil {
		return fmt.Errorf("failed to delete RAG document: %w", err)
	}
	return nil
}

// ListDocuments returns indexed documents with chunk counts, optionally filtered by category.
func (s *PGVectorStore) ListDocuments(ctx context.Context, category string) ([]DocumentSummary, error) {
	if !s.IsConfigured() {
		return nil, fmt.Errorf("PostgreSQL (DATABASE_URL) is not configured")
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	cat := strings.ToLower(strings.TrimSpace(category))
	const listSQL = `
SELECT
    d.doc_id,
    d.title,
    d.category,
    d.source,
    d.section,
    d.year,
    d.is_active,
    COUNT(c.id)::int AS chunks_count,
    d.updated_at
FROM rag_documents d
LEFT JOIN rag_chunks c ON c.doc_id = d.doc_id
WHERE ($1::text = '' OR d.category = $1::text)
GROUP BY d.doc_id
ORDER BY d.updated_at DESC`

	rows, err := s.pool.Query(reqCtx, listSQL, cat)
	if err != nil {
		return nil, fmt.Errorf("failed to list RAG documents: %w", err)
	}
	defer rows.Close()

	var docs []DocumentSummary
	for rows.Next() {
		var d DocumentSummary
		if err := rows.Scan(&d.DocID, &d.Title, &d.Category, &d.Source, &d.Section, &d.Year, &d.IsActive, &d.ChunksCount, &d.UpdatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan RAG document row: %w", err)
		}
		docs = append(docs, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return docs, nil
}

// SetDocumentActive toggles is_active on a document without deleting its vectors.
func (s *PGVectorStore) SetDocumentActive(ctx context.Context, docID string, active bool) error {
	if !s.IsConfigured() {
		return fmt.Errorf("PostgreSQL (DATABASE_URL) is not configured")
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	tag, err := s.pool.Exec(reqCtx, `UPDATE rag_documents SET is_active = $2, updated_at = NOW() WHERE doc_id = $1`, docID, active)
	if err != nil {
		return fmt.Errorf("failed to toggle RAG document active status: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("document %q not found", docID)
	}
	return nil
}

// Search performs hybrid pgvector cosine similarity + PostgreSQL full-text search on active documents.
func (s *PGVectorStore) Search(ctx context.Context, queryText string, vector []float32, category string, limit int, scoreThreshold float64) ([]SearchHit, error) {
	if !s.IsConfigured() {
		return nil, fmt.Errorf("PostgreSQL (DATABASE_URL) is not configured")
	}
	if limit <= 0 {
		limit = 5
	}

	reqCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	vecLit := formatPGVector(vector)
	cat := strings.ToLower(strings.TrimSpace(category))
	qText := strings.TrimSpace(queryText)

	const searchSQL = `
SELECT
    c.id::text,
    d.doc_id,
    d.title,
    d.category,
    d.source,
    d.section,
    d.year,
    d.is_active,
    c.chunk_idx,
    c.page_number,
    c.content,
    (
        (1 - (c.embedding <=> $1::vector)) +
        CASE WHEN $2::text <> '' THEN LEAST(0.15, COALESCE(ts_rank_cd(c.tsv, plainto_tsquery('simple', $2::text)), 0) * 0.15) ELSE 0 END
    )::float8 AS score
FROM rag_chunks c
JOIN rag_documents d ON d.doc_id = c.doc_id
WHERE d.is_active = TRUE
  AND ($4::text = '' OR d.category = $4::text)
  AND ($3::float8 <= 0 OR (1 - (c.embedding <=> $1::vector)) >= $3::float8)
ORDER BY score DESC
LIMIT $5::int`

	rows, err := s.pool.Query(reqCtx, searchSQL, vecLit, qText, scoreThreshold, cat, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to run hybrid pgvector search: %w", err)
	}
	defer rows.Close()

	var hits []SearchHit
	for rows.Next() {
		var h SearchHit
		if err := rows.Scan(
			&h.ID,
			&h.Payload.DocID,
			&h.Payload.Title,
			&h.Payload.Category,
			&h.Payload.Source,
			&h.Payload.Section,
			&h.Payload.Year,
			&h.Payload.IsActive,
			&h.Payload.ChunkIdx,
			&h.Payload.PageNumber,
			&h.Payload.Content,
			&h.Score,
		); err != nil {
			return nil, fmt.Errorf("failed to scan search result: %w", err)
		}
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return hits, nil
}

func formatPGVector(vec []float32) string {
	if len(vec) == 0 {
		return "[]"
	}
	var b strings.Builder
	b.Grow(len(vec) * 10)
	b.WriteByte('[')
	for i, v := range vec {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(v), 'f', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}
