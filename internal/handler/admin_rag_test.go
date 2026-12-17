package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amrylil/mcp-omni-gateway/internal/rag"
)

type fakeVectorStore struct {
	mu   sync.Mutex
	docs map[string]rag.DocumentSummary
}

func newFakeVectorStore() *fakeVectorStore {
	return &fakeVectorStore{docs: make(map[string]rag.DocumentSummary)}
}

func (f *fakeVectorStore) IsConfigured() bool { return true }
func (f *fakeVectorStore) Ping(context.Context) error {
	return nil
}

func (f *fakeVectorStore) UpsertDocument(_ context.Context, doc rag.DocumentInput, chunks []rag.ChunkVector) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.docs[doc.DocID] = rag.DocumentSummary{
		DocID:       doc.DocID,
		Title:       doc.Title,
		Category:    doc.Category,
		Source:      doc.Source,
		Section:     doc.Section,
		Year:        doc.Year,
		IsActive:    true,
		ChunksCount: len(chunks),
		UpdatedAt:   time.Now().UTC(),
	}
	return nil
}

func (f *fakeVectorStore) DeleteByDocID(_ context.Context, docID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.docs[docID]; !ok {
		return fmt.Errorf("document %q not found", docID)
	}
	delete(f.docs, docID)
	return nil
}

func (f *fakeVectorStore) ListDocuments(_ context.Context, category string) ([]rag.DocumentSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []rag.DocumentSummary
	for _, d := range f.docs {
		if category == "" || d.Category == category {
			out = append(out, d)
		}
	}
	return out, nil
}

func (f *fakeVectorStore) SetDocumentActive(_ context.Context, docID string, active bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.docs[docID]
	if !ok {
		return fmt.Errorf("document %q not found", docID)
	}
	d.IsActive = active
	f.docs[docID] = d
	return nil
}

func (f *fakeVectorStore) Search(context.Context, string, []float32, string, int, float64) ([]rag.SearchHit, error) {
	return nil, nil
}

type fakeEmbedder struct{}

func (fakeEmbedder) Dim() int { return 4 }
func (fakeEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{0.1, 0.2, 0.3, 0.4}
	}
	return out, nil
}

func newTestAdminHandler() *AdminRAGHandler {
	svc := rag.NewService(newFakeVectorStore(), fakeEmbedder{}, 5, 0.35)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewAdminRAGHandler(svc, "super-secret-admin", 5, logger)
}

func TestAdminRAGAuth(t *testing.T) {
	h := newTestAdminHandler()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/admin/rag/documents", h.RequireAdminAuth(h.ListDocuments))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/rag/documents", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without key, got %d", rec.Code)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/admin/rag/documents", nil)
	req2.Header.Set("Authorization", "Bearer super-secret-admin")
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 with bearer admin key, got %d (%s)", rec2.Code, rec2.Body.String())
	}
}

func TestAdminRAGLifecycle(t *testing.T) {
	h := newTestAdminHandler()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/admin/rag/documents", h.RequireAdminAuth(h.ListDocuments))
	mux.HandleFunc("POST /api/v1/admin/rag/documents", h.RequireAdminAuth(h.IngestDocument))
	mux.HandleFunc("POST /api/v1/admin/rag/upload", h.RequireAdminAuth(h.UploadDocument))
	mux.HandleFunc("PATCH /api/v1/admin/rag/documents/{docID}", h.RequireAdminAuth(h.SetDocumentActive))
	mux.HandleFunc("DELETE /api/v1/admin/rag/documents/{docID}", h.RequireAdminAuth(h.DeleteDocument))

	// 1. JSON Ingest
	body := `{"doc_id":"refund-policy","title":"Refund Policy","category":"policy","year":2026,"content":"Refunds are processed within 5 business days for eligible orders."}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/rag/documents", strings.NewReader(body))
	req.Header.Set("X-Admin-API-Key", "super-secret-admin")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 on ingest, got %d (%s)", rec.Code, rec.Body.String())
	}

	// 2. Multipart .md upload
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("doc_id", "shipping-guide")
	_ = mw.WriteField("title", "Shipping Guide")
	_ = mw.WriteField("category", "guide")
	_ = mw.WriteField("year", "2026")
	fw, _ := mw.CreateFormFile("file", "shipping.md")
	_, _ = fw.Write([]byte("# Express Shipping\nOrders placed before 15:00 ship same day."))
	_ = mw.Close()

	reqUp := httptest.NewRequest(http.MethodPost, "/api/v1/admin/rag/upload", &buf)
	reqUp.Header.Set("X-Admin-API-Key", "super-secret-admin")
	reqUp.Header.Set("Content-Type", mw.FormDataContentType())
	recUp := httptest.NewRecorder()
	mux.ServeHTTP(recUp, reqUp)
	if recUp.Code != http.StatusCreated {
		t.Fatalf("expected 201 on markdown upload, got %d (%s)", recUp.Code, recUp.Body.String())
	}

	// 3. List filtered by category=policy
	reqList := httptest.NewRequest(http.MethodGet, "/api/v1/admin/rag/documents?category=policy", nil)
	reqList.Header.Set("X-Admin-API-Key", "super-secret-admin")
	recList := httptest.NewRecorder()
	mux.ServeHTTP(recList, reqList)
	if recList.Code != http.StatusOK {
		t.Fatalf("expected 200 on list, got %d", recList.Code)
	}
	var listResp struct {
		Count int `json:"count"`
	}
	_ = json.Unmarshal(recList.Body.Bytes(), &listResp)
	if listResp.Count != 1 {
		t.Fatalf("expected 1 policy document, got %d", listResp.Count)
	}

	// 4. Patch is_active=false
	reqPatch := httptest.NewRequest(http.MethodPatch, "/api/v1/admin/rag/documents/refund-policy", strings.NewReader(`{"is_active":false}`))
	reqPatch.Header.Set("X-Admin-API-Key", "super-secret-admin")
	recPatch := httptest.NewRecorder()
	mux.ServeHTTP(recPatch, reqPatch)
	if recPatch.Code != http.StatusOK {
		t.Fatalf("expected 200 on patch, got %d (%s)", recPatch.Code, recPatch.Body.String())
	}

	// 5. Delete
	reqDel := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/rag/documents/refund-policy", nil)
	reqDel.Header.Set("X-Admin-API-Key", "super-secret-admin")
	recDel := httptest.NewRecorder()
	mux.ServeHTTP(recDel, reqDel)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 on delete, got %d (%s)", recDel.Code, recDel.Body.String())
	}
}
