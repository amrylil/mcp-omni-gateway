package channel

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/amrylil/mcp-omni-gateway/internal/agent"
	"github.com/amrylil/mcp-omni-gateway/internal/middleware"
	"github.com/amrylil/mcp-omni-gateway/internal/security"
)

// WebHandler exposes Web Chat over Server-Sent Events (POST /api/v1/chat/stream) and JSON (POST /api/v1/chat).
type WebHandler struct {
	orchestrator *agent.Orchestrator
}

// NewWebHandler builds a WebHandler.
func NewWebHandler(orch *agent.Orchestrator) *WebHandler {
	return &WebHandler{orchestrator: orch}
}

// ChatStream serves Server-Sent Events (text/event-stream) to Web UIs.
func (h *WebHandler) ChatStream(w http.ResponseWriter, r *http.Request) {
	req, err := parseWebChatRequest(r)
	if err != nil {
		writeChannelJSON(w, http.StatusBadRequest, map[string]any{"status": "error", "message": err.Error()})
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeChannelJSON(w, http.StatusInternalServerError, map[string]any{"status": "error", "message": "SSE streaming is not supported by server"})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	writeSSE := func(eventName string, payload any) error {
		b, mErr := json.Marshal(payload)
		if mErr != nil {
			return mErr
		}
		if _, wErr := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventName, b); wErr != nil {
			return wErr
		}
		flusher.Flush()
		return nil
	}

	result, runErr := h.orchestrator.Run(r.Context(), agent.RunInput{
		SessionID:   req.SessionID,
		SenderPhone: req.Phone,
		Channel:     "web",
		Message:     req.Message,
		Model:       req.Model,
		RequestID:   middleware.RequestIDFromContext(r.Context()),
	}, func(evt agent.Event) error {
		switch evt.Type {
		case agent.EventStatus:
			return writeSSE("status", map[string]any{
				"step":    evt.Step,
				"tool":    evt.Tool,
				"message": evt.Message,
			})
		case agent.EventDelta:
			return writeSSE("delta", map[string]any{"text": evt.Text})
		default:
			return nil
		}
	})

	if runErr != nil {
		_ = writeSSE("error", map[string]any{"message": runErr.Error()})
		return
	}

	donePayload := map[string]any{
		"session_id": result.SessionID,
		"reply":      result.Reply,
		"model":      result.Model,
		"tools_used": result.ToolsUsed,
		"usage":      result.Usage,
	}
	if len(result.Media) > 0 {
		donePayload["media"] = result.Media
	}
	_ = writeSSE("done", donePayload)
}

// ChatJSON serves a standard non-streaming JSON chat response.
func (h *WebHandler) ChatJSON(w http.ResponseWriter, r *http.Request) {
	req, err := parseWebChatRequest(r)
	if err != nil {
		writeChannelJSON(w, http.StatusBadRequest, map[string]any{"status": "error", "message": err.Error()})
		return
	}

	result, runErr := h.orchestrator.Run(r.Context(), agent.RunInput{
		SessionID:   req.SessionID,
		SenderPhone: req.Phone,
		Channel:     "web",
		Message:     req.Message,
		Model:       req.Model,
		RequestID:   middleware.RequestIDFromContext(r.Context()),
	}, nil)
	if runErr != nil {
		writeChannelJSON(w, http.StatusBadGateway, map[string]any{"status": "error", "message": runErr.Error()})
		return
	}

	writeChannelJSON(w, http.StatusOK, map[string]any{
		"status": "success",
		"data":   result,
	})
}

func parseWebChatRequest(r *http.Request) (WebChatRequest, error) {
	var req WebChatRequest
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20)).Decode(&req); err != nil {
		return req, fmt.Errorf("invalid JSON request body")
	}
	req.Message = strings.TrimSpace(req.Message)
	if req.Message == "" {
		return req, fmt.Errorf("message field is required")
	}

	rawPhone := strings.TrimSpace(req.Phone)
	if rawPhone == "" {
		rawPhone = strings.TrimSpace(r.Header.Get(middleware.HeaderSenderPhone))
	}
	req.Phone = security.NormalizePhone(rawPhone)
	if req.Phone == "" {
		req.Phone = "628000000000"
	}

	req.SessionID = strings.TrimSpace(req.SessionID)
	if req.SessionID == "" {
		req.SessionID = "web-" + randomHex(8)
	}
	return req, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func writeChannelJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
