package rag

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"

	"github.com/amrylil/mcp-omni-gateway/internal/config"
)

// OCRPage represents one extracted page returned by an OCR service.
type OCRPage struct {
	Page int    `json:"page"`
	Text string `json:"text"`
}

// OCRResponse represents the JSON payload returned by POST /ocr.
type OCRResponse struct {
	Filename string    `json:"filename"`
	Pages    []OCRPage `json:"pages"`
}

// OCRExtractor abstracts document text extraction (PDF & images).
type OCRExtractor interface {
	IsConfigured() bool
	Health(ctx context.Context) error
	Extract(ctx context.Context, filename string, data []byte) (*OCRResponse, error)
}

// PaddleOCRClient calls a PaddleOCR-compatible extraction microservice (POST /ocr, GET /health).
type PaddleOCRClient struct {
	client        *http.Client
	baseURL       string
	apiKey        string
	timeout       time.Duration
	pdfBatchPages int
}

// NewPaddleOCRClient constructs a PaddleOCRClient.
func NewPaddleOCRClient(httpClient *http.Client, cfg config.OCRConfig) *PaddleOCRClient {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 95 * time.Second
	}
	batchPages := cfg.PDFBatchPages
	if batchPages <= 0 {
		batchPages = 8
	}
	return &PaddleOCRClient{
		client:        httpClient,
		baseURL:       strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		apiKey:        strings.TrimSpace(cfg.APIKey),
		timeout:       timeout,
		pdfBatchPages: batchPages,
	}
}

// IsConfigured reports whether OCR_BASE_URL is set.
func (c *PaddleOCRClient) IsConfigured() bool {
	return c != nil && c.baseURL != ""
}

// Health calls GET {OCR_BASE_URL}/health.
func (c *PaddleOCRClient) Health(ctx context.Context) error {
	if !c.IsConfigured() {
		return nil
	}
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.baseURL+"/health", nil)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to ping OCR service: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("OCR service health status HTTP %d", resp.StatusCode)
	}
	return nil
}

// Extract sends a PDF or image to the OCR service, splitting large PDFs into page batches
// to stay under gateway/tunnel timeouts while preserving original page numbers.
func (c *PaddleOCRClient) Extract(ctx context.Context, filename string, data []byte) (*OCRResponse, error) {
	if !c.IsConfigured() {
		return nil, fmt.Errorf("OCR service is not configured (set OCR_BASE_URL)")
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("empty file cannot be processed by OCR")
	}

	if strings.EqualFold(filepath.Ext(strings.TrimSpace(filename)), ".pdf") && c.pdfBatchPages > 0 {
		if pageCount, err := api.PageCount(ctx, bytes.NewReader(data), nil); err == nil && pageCount > c.pdfBatchPages {
			return c.extractPDFInBatches(ctx, filename, data, pageCount)
		}
	}

	return c.extractSingle(ctx, filename, data)
}

func (c *PaddleOCRClient) extractPDFInBatches(ctx context.Context, filename string, data []byte, pageCount int) (*OCRResponse, error) {
	tmpDir, err := os.MkdirTemp("", "omni-ocr-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create temp dir for PDF splitting: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	srcPath := filepath.Join(tmpDir, "source.pdf")
	if err := os.WriteFile(srcPath, data, 0o600); err != nil {
		return nil, fmt.Errorf("failed to write temp PDF: %w", err)
	}

	baseName := strings.TrimSuffix(filepath.Base(filename), filepath.Ext(filename))
	combined := &OCRResponse{Filename: filepath.Base(filename)}

	for start := 1; start <= pageCount; start += c.pdfBatchPages {
		end := start + c.pdfBatchPages - 1
		if end > pageCount {
			end = pageCount
		}

		batchName := fmt.Sprintf("%s_p%d-%d.pdf", baseName, start, end)
		batchPath := filepath.Join(tmpDir, batchName)
		pageRange := fmt.Sprintf("%d-%d", start, end)

		if err := api.CollectFile(ctx, srcPath, batchPath, []string{pageRange}, nil); err != nil {
			return nil, fmt.Errorf("failed to split PDF pages %s: %w", pageRange, err)
		}

		batchBytes, err := os.ReadFile(batchPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read PDF batch %s: %w", pageRange, err)
		}

		batchResp, err := c.extractSingle(ctx, batchName, batchBytes)
		if err != nil {
			return nil, fmt.Errorf("OCR failed on pages %s: %w", pageRange, err)
		}

		for _, p := range batchResp.Pages {
			p.Page += start - 1
			combined.Pages = append(combined.Pages, p)
		}
	}

	return combined, nil
}

func (c *PaddleOCRClient) extractSingle(ctx context.Context, filename string, data []byte) (*OCRResponse, error) {
	if !c.IsConfigured() {
		return nil, fmt.Errorf("OCR service is not configured (set OCR_BASE_URL)")
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filepath.Base(filename))
	if err != nil {
		return nil, fmt.Errorf("failed to create OCR multipart form: %w", err)
	}
	if _, err := part.Write(data); err != nil {
		return nil, fmt.Errorf("failed to write OCR file field: %w", err)
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("failed to close OCR multipart writer: %w", err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.baseURL+"/ocr", &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if c.apiKey != "" {
		req.Header.Set("X-API-Key", c.apiKey)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("OCR request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("failed to read OCR response: %w", err)
	}

	switch resp.StatusCode {
	case http.StatusOK:
		var parsed OCRResponse
		if err := json.Unmarshal(respBytes, &parsed); err != nil {
			return nil, fmt.Errorf("failed to decode OCR JSON: %w", err)
		}
		return &parsed, nil
	case http.StatusUnauthorized:
		return nil, fmt.Errorf("OCR authentication failed (HTTP 401): check OCR_API_KEY")
	case http.StatusUnprocessableEntity:
		return nil, fmt.Errorf("OCR rejected file or multipart format (HTTP 422): %s", strings.TrimSpace(string(respBytes)))
	case 524:
		return nil, fmt.Errorf("OCR upstream timeout (HTTP 524); reduce OCR_PDF_BATCH_PAGES")
	default:
		msg := strings.TrimSpace(string(respBytes))
		if len(msg) > 512 {
			msg = msg[:512] + "..."
		}
		return nil, fmt.Errorf("OCR service error (HTTP %d): %s", resp.StatusCode, msg)
	}
}
