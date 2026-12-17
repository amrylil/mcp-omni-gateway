package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// Pinger verifies backing dependency health.
type Pinger interface {
	Ping(ctx context.Context) error
}

// HealthStatus summarizes runtime readiness and enabled subsystems.
type HealthStatus struct {
	ServiceMode string
	ReadOnly    bool
	ToolsLoaded int
	DB          Pinger
	LLMReady    bool
	RAGEnabled  bool
	OCREnabled  bool
}

// HealthHandler exposes liveness (/healthz) and readiness (/readyz) HTTP probes.
type HealthHandler struct {
	status HealthStatus
}

// NewHealthHandler constructs a HealthHandler.
func NewHealthHandler(status HealthStatus) *HealthHandler {
	return &HealthHandler{status: status}
}

// Healthz returns HTTP 200 OK while the HTTP server process is alive.
func (h *HealthHandler) Healthz(w http.ResponseWriter, _ *http.Request) {
	writeHandlerJSON(w, http.StatusOK, map[string]any{
		"status":       "ok",
		"service_mode": h.status.ServiceMode,
		"read_only":    h.status.ReadOnly,
		"tools_loaded": h.status.ToolsLoaded,
		"timestamp":    time.Now().UTC().Format(time.RFC3339),
	})
}

// Readyz verifies database connectivity (when configured) and reports active subsystems.
func (h *HealthHandler) Readyz(w http.ResponseWriter, r *http.Request) {
	checks := map[string]string{
		"gateway": "ok",
	}
	httpCode := http.StatusOK

	if h.status.DB != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := h.status.DB.Ping(ctx); err != nil {
			checks["database"] = "error: " + err.Error()
			httpCode = http.StatusServiceUnavailable
		} else {
			checks["database"] = "ok"
		}
	} else {
		checks["database"] = "disabled"
	}

	if h.status.ServiceMode == "all" || h.status.ServiceMode == "orchestrator" {
		if h.status.LLMReady {
			checks["llm"] = "ok"
		} else {
			checks["llm"] = "not_configured"
		}
	}

	if h.status.RAGEnabled {
		checks["rag"] = "ok"
	} else {
		checks["rag"] = "disabled"
	}

	if h.status.OCREnabled {
		checks["ocr"] = "ok"
	} else {
		checks["ocr"] = "disabled"
	}

	status := "ready"
	if httpCode != http.StatusOK {
		status = "not_ready"
	}

	writeHandlerJSON(w, httpCode, map[string]any{
		"status":       status,
		"service_mode": h.status.ServiceMode,
		"read_only":    h.status.ReadOnly,
		"tools_loaded": h.status.ToolsLoaded,
		"checks":       checks,
		"timestamp":    time.Now().UTC().Format(time.RFC3339),
	})
}

func writeHandlerJSON(w http.ResponseWriter, code int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(payload)
}
