package rag

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

const embedBatchSize = 32

// DocumentInput describes a knowledge-base document submitted for PostgreSQL + pgvector indexing.
type DocumentInput struct {
	DocID    string `json:"doc_id"`
	Title    string `json:"title"`
	Category string `json:"category"` // policy | faq | guide | catalog | general
	Source   string `json:"source,omitempty"`
	Section  string `json:"section,omitempty"`
	Year     int    `json:"year,omitempty"`
	Content  string `json:"content"`
}

// IngestResult summarizes an indexing operation.
type IngestResult struct {
	DocID       string `json:"doc_id"`
	ChunksCount int    `json:"chunks_count"`
	PagesCount  int    `json:"pages_count,omitempty"`
}

// Service bundles PostgreSQL + pgvector storage, embedding generation, optional OCR, ingestion, and hybrid retrieval.
type Service struct {
	store          VectorStore
	embedder       Embedder
	ocr            OCRExtractor
	defaultTopK    int
	scoreThreshold float64
}

// NewService creates a RAG Service (IsEnabled() checks readiness).
func NewService(st VectorStore, emb Embedder, topK int, scoreThreshold float64) *Service {
	if topK <= 0 {
		topK = 5
	}
	return &Service{
		store:          st,
		embedder:       emb,
		defaultTopK:    topK,
		scoreThreshold: scoreThreshold,
	}
}

// WithOCR attaches an optional OCRExtractor (such as PaddleOCR) to the RAG Service.
func (s *Service) WithOCR(ocr OCRExtractor) *Service {
	if s == nil {
		return nil
	}
	s.ocr = ocr
	return s
}

// IsEnabled reports whether both PostgreSQL VectorStore and an Embedder are configured.
func (s *Service) IsEnabled() bool {
	return s != nil && s.store != nil && s.store.IsConfigured() && s.embedder != nil
}

// OCREnabled reports whether an OCR extractor is attached and configured.
func (s *Service) OCREnabled() bool {
	return s != nil && s.ocr != nil && s.ocr.IsConfigured()
}

// Ping verifies PostgreSQL availability when enabled.
func (s *Service) Ping(ctx context.Context) error {
	if !s.IsEnabled() {
		return nil
	}
	return s.store.Ping(ctx)
}

// Ingest chunks, embeds, and transactionally replaces/upserts the document into PostgreSQL + pgvector.
func (s *Service) Ingest(ctx context.Context, doc DocumentInput) (*IngestResult, error) {
	if !s.IsEnabled() {
		return nil, fmt.Errorf("PostgreSQL RAG service is not configured (check DATABASE_URL and EMBEDDING_MODEL)")
	}
	doc = normalizeDocumentInput(doc)
	if doc.DocID == "" || doc.Title == "" || strings.TrimSpace(doc.Content) == "" {
		return nil, fmt.Errorf("doc_id, title, and content are required")
	}

	chunks := ChunkText(doc.Content, 1000, 150)
	if len(chunks) == 0 {
		return nil, fmt.Errorf("document content is empty after chunking")
	}

	vectors, err := s.embedInBatches(ctx, TaskRetrievalDocument, doc.Title, chunks, embedBatchSize)
	if err != nil {
		return nil, err
	}

	chunkVecs := make([]ChunkVector, 0, len(chunks))
	for i, ch := range chunks {
		chunkVecs = append(chunkVecs, ChunkVector{
			ChunkIdx: i,
			Content:  ch,
			Vector:   vectors[i],
		})
	}

	if err := s.store.UpsertDocument(ctx, doc, chunkVecs); err != nil {
		return nil, err
	}
	return &IngestResult{
		DocID:       doc.DocID,
		ChunksCount: len(chunkVecs),
	}, nil
}

// IngestPages chunks each extracted OCR page independently while preserving page_number citations.
func (s *Service) IngestPages(ctx context.Context, doc DocumentInput, pages []OCRPage) (*IngestResult, error) {
	if !s.IsEnabled() {
		return nil, fmt.Errorf("PostgreSQL RAG service is not configured (check DATABASE_URL and EMBEDDING_MODEL)")
	}
	doc = normalizeDocumentInput(doc)
	if doc.DocID == "" || doc.Title == "" {
		return nil, fmt.Errorf("doc_id and title are required")
	}
	if len(pages) == 0 {
		return nil, fmt.Errorf("no pages extracted from document")
	}

	type pendingChunk struct {
		chunkIdx   int
		pageNumber int
		content    string
	}
	var pending []pendingChunk
	var texts []string

	globalIdx := 0
	for _, p := range pages {
		for _, ch := range ChunkText(p.Text, 1000, 150) {
			pending = append(pending, pendingChunk{
				chunkIdx:   globalIdx,
				pageNumber: p.Page,
				content:    ch,
			})
			texts = append(texts, ch)
			globalIdx++
		}
	}
	if len(pending) == 0 {
		return nil, fmt.Errorf("no readable text extracted from document")
	}

	vectors, err := s.embedInBatches(ctx, TaskRetrievalDocument, doc.Title, texts, embedBatchSize)
	if err != nil {
		return nil, err
	}

	chunkVecs := make([]ChunkVector, 0, len(pending))
	for i, pc := range pending {
		chunkVecs = append(chunkVecs, ChunkVector{
			ChunkIdx:   pc.chunkIdx,
			PageNumber: pc.pageNumber,
			Content:    pc.content,
			Vector:     vectors[i],
		})
	}

	if err := s.store.UpsertDocument(ctx, doc, chunkVecs); err != nil {
		return nil, err
	}
	return &IngestResult{
		DocID:       doc.DocID,
		ChunksCount: len(chunkVecs),
		PagesCount:  len(pages),
	}, nil
}

// IngestFile ingests an uploaded text/markdown or PDF/image file (via OCR) into PostgreSQL + pgvector.
func (s *Service) IngestFile(ctx context.Context, doc DocumentInput, filename string, fileBytes []byte) (*IngestResult, error) {
	if !s.IsEnabled() {
		return nil, fmt.Errorf("PostgreSQL RAG service is not configured (check DATABASE_URL and EMBEDDING_MODEL)")
	}
	if len(fileBytes) == 0 {
		return nil, fmt.Errorf("uploaded file must not be empty")
	}

	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(filename)))
	switch ext {
	case ".txt", ".md":
		doc.Content = string(fileBytes)
		return s.Ingest(ctx, doc)
	case ".pdf", ".jpg", ".jpeg", ".png", ".webp":
		if !s.OCREnabled() {
			return nil, fmt.Errorf("OCR service is not configured (set OCR_BASE_URL) to process %s files", ext)
		}
		ocrResp, err := s.ocr.Extract(ctx, filename, fileBytes)
		if err != nil {
			return nil, err
		}
		return s.IngestPages(ctx, doc, ocrResp.Pages)
	default:
		return nil, fmt.Errorf("unsupported file format %q (use .pdf, .jpg, .jpeg, .png, .webp, .md, or .txt)", ext)
	}
}

func (s *Service) embedInBatches(ctx context.Context, taskType, title string, texts []string, batchSize int) ([][]float32, error) {
	if batchSize <= 0 {
		batchSize = embedBatchSize
	}
	allVecs := make([][]float32, 0, len(texts))
	ta, isTaskAware := s.embedder.(TaskAwareEmbedder)
	for start := 0; start < len(texts); start += batchSize {
		end := start + batchSize
		if end > len(texts) {
			end = len(texts)
		}
		var (
			vecs [][]float32
			err  error
		)
		if isTaskAware {
			vecs, err = ta.EmbedForTask(ctx, taskType, title, texts[start:end])
		} else {
			vecs, err = s.embedder.Embed(ctx, texts[start:end])
		}
		if err != nil {
			return nil, fmt.Errorf("failed to embed document chunks: %w", err)
		}
		if len(vecs) != (end - start) {
			return nil, fmt.Errorf("embedding count mismatch (%d != %d)", len(vecs), end-start)
		}
		for _, v := range vecs {
			if len(v) == 0 {
				return nil, fmt.Errorf("empty embedding vector returned")
			}
			allVecs = append(allVecs, v)
		}
	}
	return allVecs, nil
}

func normalizeDocumentInput(doc DocumentInput) DocumentInput {
	doc.DocID = strings.TrimSpace(doc.DocID)
	doc.Title = strings.TrimSpace(doc.Title)
	doc.Category = strings.ToLower(strings.TrimSpace(doc.Category))
	if doc.Category == "" {
		doc.Category = "general"
	}
	doc.Source = strings.TrimSpace(doc.Source)
	doc.Section = strings.TrimSpace(doc.Section)
	return doc
}

// Delete removes the document and all indexed chunks for docID.
func (s *Service) Delete(ctx context.Context, docID string) error {
	if !s.IsEnabled() {
		return fmt.Errorf("PostgreSQL RAG service is not configured")
	}
	return s.store.DeleteByDocID(ctx, strings.TrimSpace(docID))
}

// ListDocuments lists indexed documents from PostgreSQL, optionally filtered by category.
func (s *Service) ListDocuments(ctx context.Context, category string) ([]DocumentSummary, error) {
	if s == nil || s.store == nil || !s.store.IsConfigured() {
		return nil, fmt.Errorf("PostgreSQL (DATABASE_URL) is not configured")
	}
	return s.store.ListDocuments(ctx, category)
}

// SetDocumentActive enables or disables a document in PostgreSQL without deleting its chunks.
func (s *Service) SetDocumentActive(ctx context.Context, docID string, active bool) error {
	if s == nil || s.store == nil || !s.store.IsConfigured() {
		return fmt.Errorf("PostgreSQL (DATABASE_URL) is not configured")
	}
	return s.store.SetDocumentActive(ctx, strings.TrimSpace(docID), active)
}

// Search retrieves top-K knowledge-base snippets via PostgreSQL hybrid cosine + full-text search.
func (s *Service) Search(ctx context.Context, query, category string, topK int) ([]SearchHit, error) {
	if !s.IsEnabled() {
		return nil, fmt.Errorf("PostgreSQL RAG service is not configured")
	}
	if topK <= 0 || topK > 10 {
		topK = s.defaultTopK
	}
	trimmedQuery := strings.TrimSpace(query)
	var (
		vecs [][]float32
		err  error
	)
	if ta, ok := s.embedder.(TaskAwareEmbedder); ok {
		vecs, err = ta.EmbedForTask(ctx, TaskRetrievalQuery, "", []string{trimmedQuery})
	} else {
		vecs, err = s.embedder.Embed(ctx, []string{trimmedQuery})
	}
	if err != nil {
		return nil, fmt.Errorf("failed to embed search query: %w", err)
	}
	if len(vecs) == 0 || len(vecs[0]) == 0 {
		return nil, fmt.Errorf("empty query embedding vector")
	}
	return s.store.Search(ctx, trimmedQuery, vecs[0], category, topK, s.scoreThreshold)
}

// FormatHits formats pgvector search hits into a concise, citation-friendly text block.
func FormatHits(hits []SearchHit) string {
	if len(hits) == 0 {
		return "No relevant policy or knowledge-base documents were found."
	}
	var b strings.Builder
	b.WriteString("*KNOWLEDGE BASE REFERENCES*\n")
	for i, h := range hits {
		title := h.Payload.Title
		if title == "" {
			title = h.Payload.Source
		}
		fmt.Fprintf(&b, "\n%d. *%s*", i+1, title)
		if h.Payload.PageNumber > 0 {
			fmt.Fprintf(&b, " — p. %d", h.Payload.PageNumber)
		}
		if h.Payload.Section != "" {
			fmt.Fprintf(&b, " — %s", h.Payload.Section)
		}
		if h.Payload.Year > 0 {
			fmt.Fprintf(&b, " (%d)", h.Payload.Year)
		}
		snippet := strings.TrimSpace(h.Payload.Content)
		if len(snippet) > 500 {
			snippet = snippet[:500] + "..."
		}
		fmt.Fprintf(&b, "\n%s\n", snippet)
	}
	return strings.TrimSpace(b.String())
}
