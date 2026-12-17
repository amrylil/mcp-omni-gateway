package rag

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amrylil/mcp-omni-gateway/internal/config"
)

type stubVectorStore struct {
	lastDoc    DocumentInput
	lastChunks []ChunkVector
}

func (s *stubVectorStore) IsConfigured() bool        { return true }
func (s *stubVectorStore) Ping(context.Context) error { return nil }
func (s *stubVectorStore) UpsertDocument(_ context.Context, doc DocumentInput, chunks []ChunkVector) error {
	s.lastDoc = doc
	s.lastChunks = chunks
	return nil
}
func (s *stubVectorStore) DeleteByDocID(context.Context, string) error { return nil }
func (s *stubVectorStore) ListDocuments(context.Context, string) ([]DocumentSummary, error) {
	return nil, nil
}
func (s *stubVectorStore) SetDocumentActive(context.Context, string, bool) error { return nil }
func (s *stubVectorStore) Search(_ context.Context, _ string, _ []float32, _ string, _ int, _ float64) ([]SearchHit, error) {
	var hits []SearchHit
	for _, c := range s.lastChunks {
		hits = append(hits, SearchHit{
			Score: 0.9,
			Payload: PointPayload{
				DocID:      s.lastDoc.DocID,
				Title:      s.lastDoc.Title,
				PageNumber: c.PageNumber,
				Content:    c.Content,
			},
		})
	}
	return hits, nil
}

type stubEmbedder struct{}

func (stubEmbedder) Dim() int { return 3 }
func (stubEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{0.1, 0.2, 0.3}
	}
	return out, nil
}

type stubOCR struct {
	called bool
	resp   *OCRResponse
}

func (o *stubOCR) IsConfigured() bool         { return true }
func (o *stubOCR) Health(context.Context) error { return nil }
func (o *stubOCR) Extract(_ context.Context, _ string, _ []byte) (*OCRResponse, error) {
	o.called = true
	return o.resp, nil
}

func vectorNorm(v []float32) float64 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	return math.Sqrt(sum)
}

func TestGeminiEmbedder_SingleQueryAndBatchDocuments(t *testing.T) {
	var singleCalls, batchCalls atomic.Int32
	var gotKey string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("x-goog-api-key")
		switch {
		case strings.HasSuffix(r.URL.Path, ":embedContent"):
			singleCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"embedding": map[string]any{"values": []float32{3, 4}},
			})
		case strings.HasSuffix(r.URL.Path, ":batchEmbedContents"):
			batchCalls.Add(1)
			var req struct {
				Requests []map[string]any `json:"requests"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			embs := make([]map[string]any, len(req.Requests))
			for i := range embs {
				embs[i] = map[string]any{"values": []float32{6, 8}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": embs})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	emb, err := BuildEmbedder(srv.Client(), config.EmbeddingConfig{
		Provider: "gemini",
		BaseURL:  srv.URL,
		APIKey:   "gem-secret",
		Model:    "models/gemini-embedding-001",
		Dim:      768,
		Timeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("BuildEmbedder failed: %v", err)
	}
	ta := emb.(TaskAwareEmbedder)

	qVecs, err := ta.EmbedForTask(context.Background(), TaskRetrievalQuery, "", []string{"refund window?"})
	if err != nil {
		t.Fatalf("EmbedForTask query failed: %v", err)
	}
	if singleCalls.Load() != 1 || gotKey != "gem-secret" || math.Abs(vectorNorm(qVecs[0])-1.0) > 1e-5 {
		t.Fatalf("unexpected query embedding result: calls=%d norm=%f", singleCalls.Load(), vectorNorm(qVecs[0]))
	}

	dVecs, err := ta.EmbedForTask(context.Background(), TaskRetrievalDocument, "Store Policy", []string{"p1", "p2"})
	if err != nil || batchCalls.Load() != 1 || len(dVecs) != 2 {
		t.Fatalf("unexpected batch embedding result: err=%v calls=%d len=%d", err, batchCalls.Load(), len(dVecs))
	}
}

func TestPaddleOCRAndIngestFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/ocr":
			_ = json.NewEncoder(w).Encode(OCRResponse{
				Filename: "policy.png",
				Pages:    []OCRPage{{Page: 1, Text: "Returns accepted within 14 days."}},
			})
		}
	}))
	defer srv.Close()

	c := NewPaddleOCRClient(srv.Client(), config.OCRConfig{BaseURL: srv.URL, Timeout: 5 * time.Second})
	if err := c.Health(context.Background()); err != nil {
		t.Fatalf("Health failed: %v", err)
	}
	resp, err := c.Extract(context.Background(), "policy.png", []byte("png"))
	if err != nil || len(resp.Pages) != 1 {
		t.Fatalf("Extract failed: %v %+v", err, resp)
	}

	st := &stubVectorStore{}
	ocr := &stubOCR{resp: &OCRResponse{
		Filename: "guide.pdf",
		Pages: []OCRPage{
			{Page: 1, Text: "Page one return instructions."},
			{Page: 2, Text: "Page two warranty details."},
		},
	}}
	svc := NewService(st, stubEmbedder{}, 5, 0.5).WithOCR(ocr)

	res, err := svc.IngestFile(context.Background(), DocumentInput{DocID: "doc-1", Title: "Guide", Category: "policy", Year: 2026}, "guide.pdf", []byte("%PDF"))
	if err != nil || !ocr.called || res.PagesCount != 2 {
		t.Fatalf("IngestFile(.pdf) failed: err=%v res=%+v", err, res)
	}
	hits, _ := svc.Search(context.Background(), "warranty", "policy", 5)
	if !strings.Contains(FormatHits(hits), "p. 1") {
		t.Fatalf("expected page citation in FormatHits")
	}

	ocr.called = false
	if _, err := svc.IngestFile(context.Background(), DocumentInput{DocID: "faq", Title: "FAQ"}, "faq.md", []byte("# FAQ\n\nAnswer.")); err != nil || ocr.called {
		t.Fatalf("expected markdown to bypass OCR, err=%v called=%v", err, ocr.called)
	}
}

func TestFormatPGVector(t *testing.T) {
	if got := formatPGVector([]float32{0.5, -0.25}); got != "[0.5,-0.25]" {
		t.Fatalf("unexpected formatPGVector: %q", got)
	}
}
