package rag

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/amrylil/mcp-omni-gateway/internal/config"
)

const (
	TaskRetrievalDocument = "RETRIEVAL_DOCUMENT"
	TaskRetrievalQuery    = "RETRIEVAL_QUERY"
)

// Embedder turns text strings into dense vector embeddings.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
	Dim() int
}

// TaskAwareEmbedder is optionally implemented by embedders (like Gemini)
// that optimize vectors based on task type (document vs query) and optional title.
type TaskAwareEmbedder interface {
	Embedder
	EmbedForTask(ctx context.Context, taskType, title string, texts []string) ([][]float32, error)
}

// BuildEmbedder initializes an Embedder for gemini, openai_compat, or ollama.
// Returns nil if EMBEDDING_MODEL is empty.
func BuildEmbedder(httpClient *http.Client, cfg config.EmbeddingConfig) (Embedder, error) {
	if strings.TrimSpace(cfg.Model) == "" {
		return nil, nil
	}
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	switch cfg.Provider {
	case "", "openai_compat", "openai", "openrouter", "vllm":
		baseURL := strings.TrimRight(cfg.BaseURL, "/")
		if baseURL == "" {
			baseURL = "https://api.openai.com/v1"
		}
		return &openAIEmbedder{
			client:  httpClient,
			baseURL: baseURL,
			apiKey:  cfg.APIKey,
			model:   cfg.Model,
			dim:     cfg.Dim,
			timeout: cfg.Timeout,
		}, nil
	case "ollama":
		baseURL := strings.TrimRight(cfg.BaseURL, "/")
		if baseURL == "" {
			baseURL = "http://localhost:11434"
		}
		return &ollamaEmbedder{
			client:  httpClient,
			baseURL: baseURL,
			model:   cfg.Model,
			dim:     cfg.Dim,
			timeout: cfg.Timeout,
		}, nil
	case "gemini":
		baseURL := strings.TrimRight(cfg.BaseURL, "/")
		if baseURL == "" {
			baseURL = "https://generativelanguage.googleapis.com"
		}
		model := strings.TrimPrefix(strings.TrimSpace(cfg.Model), "models/")
		return &geminiEmbedder{
			client:  httpClient,
			baseURL: baseURL,
			apiKey:  strings.TrimSpace(cfg.APIKey),
			model:   model,
			dim:     cfg.Dim,
			timeout: cfg.Timeout,
		}, nil
	default:
		return nil, fmt.Errorf("unknown EMBEDDING_PROVIDER %q (use gemini, openai_compat, or ollama)", cfg.Provider)
	}
}

type openAIEmbedder struct {
	client  *http.Client
	baseURL string
	apiKey  string
	model   string
	dim     int
	timeout time.Duration
}

func (e *openAIEmbedder) Dim() int { return e.dim }

func (e *openAIEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	reqCtx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()

	payload, err := json.Marshal(map[string]any{
		"model": e.model,
		"input": texts,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, e.baseURL+"/embeddings", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.apiKey)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("embedding openai_compat HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, err
	}
	out := make([][]float32, len(texts))
	for _, d := range parsed.Data {
		if d.Index >= 0 && d.Index < len(out) {
			out[d.Index] = d.Embedding
		}
	}
	return out, nil
}

type ollamaEmbedder struct {
	client  *http.Client
	baseURL string
	model   string
	dim     int
	timeout time.Duration
}

func (e *ollamaEmbedder) Dim() int { return e.dim }

func (e *ollamaEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	reqCtx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()

	payload, err := json.Marshal(map[string]any{
		"model": e.model,
		"input": texts,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, e.baseURL+"/api/embed", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("embedding ollama HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed struct {
		Embeddings [][]float32 `json:"embeddings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, err
	}
	return parsed.Embeddings, nil
}

type geminiEmbedder struct {
	client  *http.Client
	baseURL string
	apiKey  string
	model   string
	dim     int
	timeout time.Duration
}

func (e *geminiEmbedder) Dim() int { return e.dim }

func (e *geminiEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return e.EmbedForTask(ctx, TaskRetrievalDocument, "", texts)
}

func (e *geminiEmbedder) EmbedForTask(ctx context.Context, taskType, title string, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	if strings.TrimSpace(e.apiKey) == "" {
		return nil, fmt.Errorf("EMBEDDING_API_KEY (or GEMINI_API_KEY) is required for Gemini Embedding")
	}

	if len(texts) == 1 {
		vec, err := e.embedSingle(ctx, taskType, title, texts[0])
		if err != nil {
			return nil, err
		}
		return [][]float32{vec}, nil
	}
	return e.embedBatch(ctx, taskType, title, texts)
}

func (e *geminiEmbedder) buildItemMap(taskType, title, text string, includeModel bool) map[string]any {
	item := map[string]any{
		"content": map[string]any{
			"parts": []map[string]string{{"text": text}},
		},
	}
	if includeModel {
		item["model"] = "models/" + e.model
	}
	if taskType != "" {
		item["taskType"] = taskType
	}
	if taskType == TaskRetrievalDocument && strings.TrimSpace(title) != "" {
		item["title"] = strings.TrimSpace(title)
	}
	if e.dim > 0 {
		item["outputDimensionality"] = e.dim
	}
	return item
}

func (e *geminiEmbedder) embedSingle(ctx context.Context, taskType, title, text string) ([]float32, error) {
	endpoint := fmt.Sprintf("%s/v1beta/models/%s:embedContent", e.baseURL, url.PathEscape(e.model))
	payload, err := json.Marshal(e.buildItemMap(taskType, title, text, false))
	if err != nil {
		return nil, err
	}

	respBody, err := e.doRequest(ctx, endpoint, payload)
	if err != nil {
		return nil, err
	}

	var parsed struct {
		Embedding struct {
			Values []float32 `json:"values"`
		} `json:"embedding"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("failed to decode gemini embedContent response: %w", err)
	}
	return e.maybeNormalize(parsed.Embedding.Values), nil
}

func (e *geminiEmbedder) embedBatch(ctx context.Context, taskType, title string, texts []string) ([][]float32, error) {
	endpoint := fmt.Sprintf("%s/v1beta/models/%s:batchEmbedContents", e.baseURL, url.PathEscape(e.model))
	reqs := make([]map[string]any, 0, len(texts))
	for _, t := range texts {
		reqs = append(reqs, e.buildItemMap(taskType, title, t, true))
	}

	payload, err := json.Marshal(map[string]any{"requests": reqs})
	if err != nil {
		return nil, err
	}

	respBody, err := e.doRequest(ctx, endpoint, payload)
	if err != nil {
		return nil, err
	}

	var parsed struct {
		Embeddings []struct {
			Values []float32 `json:"values"`
		} `json:"embeddings"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("failed to decode gemini batchEmbedContents response: %w", err)
	}

	out := make([][]float32, 0, len(parsed.Embeddings))
	for _, item := range parsed.Embeddings {
		out = append(out, e.maybeNormalize(item.Values))
	}
	return out, nil
}

func (e *geminiEmbedder) doRequest(ctx context.Context, endpoint string, payload []byte) ([]byte, error) {
	timeout := e.timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", e.apiKey)

	resp, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		retryAfter := strings.TrimSpace(resp.Header.Get("Retry-After"))
		if retryAfter != "" {
			return nil, fmt.Errorf("gemini embedding rate limited (HTTP 429, Retry-After: %s): %s", retryAfter, strings.TrimSpace(string(body)))
		}
		return nil, fmt.Errorf("gemini embedding rate limited (HTTP 429): %s", strings.TrimSpace(string(body)))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("gemini embedding HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}

func (e *geminiEmbedder) maybeNormalize(vec []float32) []float32 {
	if e.dim > 0 && e.dim < 3072 {
		return normalizeL2(vec)
	}
	return vec
}

func normalizeL2(vec []float32) []float32 {
	if len(vec) == 0 {
		return vec
	}
	var sum float64
	for _, v := range vec {
		sum += float64(v) * float64(v)
	}
	norm := math.Sqrt(sum)
	if norm == 0 {
		return vec
	}
	out := make([]float32, len(vec))
	inv := float32(1.0 / norm)
	for i, v := range vec {
		out[i] = v * inv
	}
	return out
}
