package handler

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/amrylil/mcp-omni-gateway/internal/rag"
)

const defaultMaxUploadMB = 20

// AdminRAGHandler provides admin REST endpoints for knowledge-base ingestion and management.
type AdminRAGHandler struct {
	ragService  *rag.Service
	adminAPIKey string
	maxUploadMB int64
	logger      *slog.Logger
}

// NewAdminRAGHandler constructs an AdminRAGHandler.
func NewAdminRAGHandler(ragSvc *rag.Service, adminAPIKey string, maxUploadMB int64, logger *slog.Logger) *AdminRAGHandler {
	if maxUploadMB <= 0 {
		maxUploadMB = defaultMaxUploadMB
	}
	return &AdminRAGHandler{
		ragService:  ragSvc,
		adminAPIKey: strings.TrimSpace(adminAPIKey),
		maxUploadMB: maxUploadMB,
		logger:      logger,
	}
}

// RequireAdminAuth enforces constant-time X-Admin-API-Key or Authorization Bearer verification.
func (h *AdminRAGHandler) RequireAdminAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.adminAPIKey == "" {
			writeHandlerJSON(w, http.StatusServiceUnavailable, map[string]any{
				"status":  "error",
				"code":    "admin_not_configured",
				"message": "ADMIN_API_KEY is not configured",
			})
			return
		}

		provided := strings.TrimSpace(r.Header.Get("X-Admin-API-Key"))
		if provided == "" {
			authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
			if strings.HasPrefix(authHeader, "Bearer ") {
				provided = strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
			}
		}

		if subtle.ConstantTimeCompare([]byte(provided), []byte(h.adminAPIKey)) != 1 {
			writeHandlerJSON(w, http.StatusUnauthorized, map[string]any{
				"status":  "error",
				"code":    "unauthorized",
				"message": "Valid X-Admin-API-Key is required",
			})
			return
		}
		next(w, r)
	}
}

// ListDocuments handles GET /api/v1/admin/rag/documents?category=...
func (h *AdminRAGHandler) ListDocuments(w http.ResponseWriter, r *http.Request) {
	category := strings.TrimSpace(r.URL.Query().Get("category"))
	docs, err := h.ragService.ListDocuments(r.Context(), category)
	if err != nil {
		writeHandlerJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status":  "error",
			"code":    "rag_unavailable",
			"message": err.Error(),
		})
		return
	}
	writeHandlerJSON(w, http.StatusOK, map[string]any{
		"status":    "ok",
		"count":     len(docs),
		"documents": docs,
	})
}

// IngestDocument handles POST /api/v1/admin/rag/documents (raw JSON text/markdown content).
func (h *AdminRAGHandler) IngestDocument(w http.ResponseWriter, r *http.Request) {
	var doc rag.DocumentInput
	dec := json.NewDecoder(io.LimitReader(r.Body, 4*1024*1024))
	if err := dec.Decode(&doc); err != nil {
		writeHandlerJSON(w, http.StatusBadRequest, map[string]any{
			"status":  "error",
			"code":    "invalid_json",
			"message": "Invalid JSON request body",
		})
		return
	}

	if strings.TrimSpace(doc.DocID) == "" || strings.TrimSpace(doc.Title) == "" || strings.TrimSpace(doc.Content) == "" {
		writeHandlerJSON(w, http.StatusBadRequest, map[string]any{
			"status":  "error",
			"code":    "validation_error",
			"message": "doc_id, title, and content are required",
		})
		return
	}

	res, err := h.ragService.Ingest(r.Context(), doc)
	if err != nil {
		writeHandlerJSON(w, http.StatusBadGateway, map[string]any{
			"status":  "error",
			"code":    "ingest_failed",
			"message": err.Error(),
		})
		return
	}

	writeHandlerJSON(w, http.StatusCreated, map[string]any{
		"status": "ok",
		"result": res,
	})
}

// UploadDocument handles POST /api/v1/admin/rag/upload (multipart .pdf, .jpg, .png, .webp, .md, .txt).
func (h *AdminRAGHandler) UploadDocument(w http.ResponseWriter, r *http.Request) {
	if h.ragService == nil || !h.ragService.IsEnabled() {
		writeHandlerJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status":  "error",
			"code":    "rag_unavailable",
			"message": "PostgreSQL RAG service is not configured (check DATABASE_URL and EMBEDDING_MODEL)",
		})
		return
	}

	maxBytes := h.maxUploadMB * 1024 * 1024
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+1024*1024)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeHandlerJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
				"status":  "error",
				"code":    "file_too_large",
				"message": "Uploaded file exceeds OCR_MAX_UPLOAD_MB limit",
			})
			return
		}
		writeHandlerJSON(w, http.StatusBadRequest, map[string]any{
			"status":  "error",
			"code":    "invalid_multipart",
			"message": "Request must be multipart/form-data",
		})
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}

	docID := strings.TrimSpace(r.FormValue("doc_id"))
	title := strings.TrimSpace(r.FormValue("title"))
	category := strings.TrimSpace(r.FormValue("category"))
	source := strings.TrimSpace(r.FormValue("source"))
	section := strings.TrimSpace(r.FormValue("section"))
	yearStr := strings.TrimSpace(r.FormValue("year"))
	asyncMode := strings.EqualFold(strings.TrimSpace(r.FormValue("async")), "true") ||
		strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("async")), "true")

	if docID == "" || title == "" {
		writeHandlerJSON(w, http.StatusBadRequest, map[string]any{
			"status":  "error",
			"code":    "validation_error",
			"message": "Form fields doc_id and title are required",
		})
		return
	}

	var year int
	if yearStr != "" {
		parsedYear, err := strconv.Atoi(yearStr)
		if err != nil || parsedYear < 1900 || parsedYear > 2100 {
			writeHandlerJSON(w, http.StatusBadRequest, map[string]any{
				"status":  "error",
				"code":    "validation_error",
				"message": "Invalid year field",
			})
			return
		}
		year = parsedYear
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		writeHandlerJSON(w, http.StatusBadRequest, map[string]any{
			"status":  "error",
			"code":    "missing_file",
			"message": "Multipart file field 'file' is required",
		})
		return
	}
	defer func() { _ = file.Close() }()

	fileBytes, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		writeHandlerJSON(w, http.StatusBadRequest, map[string]any{
			"status":  "error",
			"code":    "file_read_error",
			"message": "Failed to read uploaded file",
		})
		return
	}
	if int64(len(fileBytes)) > maxBytes {
		writeHandlerJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
			"status":  "error",
			"code":    "file_too_large",
			"message": "Uploaded file exceeds OCR_MAX_UPLOAD_MB limit",
		})
		return
	}

	doc := rag.DocumentInput{
		DocID:    docID,
		Title:    title,
		Category: category,
		Source:   source,
		Section:  section,
		Year:     year,
	}

	if asyncMode {
		go h.runAsyncIngest(doc, header.Filename, fileBytes)
		writeHandlerJSON(w, http.StatusAccepted, map[string]any{
			"status":   "accepted",
			"doc_id":   doc.DocID,
			"filename": header.Filename,
			"message":  "Document queued for background OCR extraction and vector indexing.",
		})
		return
	}

	res, err := h.ragService.IngestFile(r.Context(), doc, header.Filename, fileBytes)
	if err != nil {
		code := http.StatusBadGateway
		errCode := "upload_ingest_failed"
		if strings.Contains(err.Error(), "unsupported file format") || strings.Contains(err.Error(), "empty") {
			code = http.StatusBadRequest
			errCode = "validation_error"
		} else if strings.Contains(err.Error(), "OCR service is not configured") {
			code = http.StatusServiceUnavailable
			errCode = "ocr_unavailable"
		}
		writeHandlerJSON(w, code, map[string]any{
			"status":  "error",
			"code":    errCode,
			"message": err.Error(),
		})
		return
	}

	writeHandlerJSON(w, http.StatusCreated, map[string]any{
		"status": "ok",
		"result": res,
	})
}

func (h *AdminRAGHandler) runAsyncIngest(doc rag.DocumentInput, filename string, fileBytes []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	res, err := h.ragService.IngestFile(ctx, doc, filename, fileBytes)
	if err != nil {
		if h.logger != nil {
			h.logger.Error("rag_async_upload_failed", "doc_id", doc.DocID, "filename", filename, "error", err)
		}
		return
	}
	if h.logger != nil {
		h.logger.Info("rag_async_upload_done", "doc_id", res.DocID, "pages_count", res.PagesCount, "chunks_count", res.ChunksCount)
	}
}

// SetDocumentActive handles PATCH /api/v1/admin/rag/documents/{docID} with JSON body {"is_active": true|false}.
func (h *AdminRAGHandler) SetDocumentActive(w http.ResponseWriter, r *http.Request) {
	docID := strings.TrimSpace(r.PathValue("docID"))
	if docID == "" {
		writeHandlerJSON(w, http.StatusBadRequest, map[string]any{
			"status":  "error",
			"code":    "validation_error",
			"message": "docID path parameter is required",
		})
		return
	}

	var body struct {
		IsActive *bool `json:"is_active"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil || body.IsActive == nil {
		writeHandlerJSON(w, http.StatusBadRequest, map[string]any{
			"status":  "error",
			"code":    "validation_error",
			"message": "JSON body {\"is_active\": true|false} is required",
		})
		return
	}

	if err := h.ragService.SetDocumentActive(r.Context(), docID, *body.IsActive); err != nil {
		writeHandlerJSON(w, http.StatusNotFound, map[string]any{
			"status":  "error",
			"code":    "update_failed",
			"message": err.Error(),
		})
		return
	}

	writeHandlerJSON(w, http.StatusOK, map[string]any{
		"status":    "ok",
		"doc_id":    docID,
		"is_active": *body.IsActive,
	})
}

// DeleteDocument handles DELETE /api/v1/admin/rag/documents/{docID}.
func (h *AdminRAGHandler) DeleteDocument(w http.ResponseWriter, r *http.Request) {
	docID := strings.TrimSpace(r.PathValue("docID"))
	if docID == "" {
		writeHandlerJSON(w, http.StatusBadRequest, map[string]any{
			"status":  "error",
			"code":    "validation_error",
			"message": "docID path parameter is required",
		})
		return
	}

	if err := h.ragService.Delete(r.Context(), docID); err != nil {
		writeHandlerJSON(w, http.StatusNotFound, map[string]any{
			"status":  "error",
			"code":    "delete_failed",
			"message": err.Error(),
		})
		return
	}

	writeHandlerJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"deleted": docID,
	})
}
