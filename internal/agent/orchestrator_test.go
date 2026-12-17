package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/amrylil/mcp-omni-gateway/internal/llm"
	mcpserver "github.com/amrylil/mcp-omni-gateway/internal/mcp"
	"github.com/amrylil/mcp-omni-gateway/internal/middleware"
	"github.com/amrylil/mcp-omni-gateway/internal/security"
	"github.com/amrylil/mcp-omni-gateway/internal/session"
	"github.com/amrylil/mcp-omni-gateway/internal/store"
	"github.com/amrylil/mcp-omni-gateway/internal/tools"
)

type stubLLMProvider struct {
	step int
}

func (s *stubLLMProvider) Name() string { return "stub-llm" }

func (s *stubLLMProvider) Chat(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	s.step++
	if s.step == 1 {
		return llm.ChatResponse{
			Model: "stub-v1",
			ToolCalls: []llm.ToolCall{{
				ID:        "call_1",
				Name:      "store_check_order",
				Arguments: json.RawMessage(`{"order_id":"ORD-55"}`),
			}},
		}, nil
	}
	var lastTool string
	for _, m := range req.Messages {
		if m.Role == llm.RoleTool {
			lastTool = m.Content
		}
	}
	return llm.ChatResponse{
		Model:   "stub-v1",
		Content: "Order lookup result: " + lastTool,
	}, nil
}

func (s *stubLLMProvider) ChatStream(ctx context.Context, req llm.ChatRequest, onDelta func(llm.StreamDelta) error) (llm.ChatResponse, error) {
	resp, err := s.Chat(ctx, req)
	if err == nil && resp.Content != "" && onDelta != nil {
		_ = onDelta(llm.StreamDelta{Text: resp.Content})
	}
	return resp, err
}

func TestOrchestrator_EndToEndWithDynamicYAMLAndSession(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"order_id":"ORD-55","status":"SHIPPED"}}`))
	}))
	defer api.Close()

	yamlPath := filepath.Join(t.TempDir(), "tools.yaml")
	if err := os.WriteFile(yamlPath, []byte(`
services:
  shop:
    base_url: "`+api.URL+`"
    timeout_seconds: 5
tools:
  - name: store_check_order
    description: Check order status
    service: shop
    method: GET
    path: /orders/{{order_id}}
    idempotent_read: true
    progress_message: "Looking up your order..."
    parameters:
      order_id: { type: string, required: true }
`), 0o600); err != nil {
		t.Fatal(err)
	}

	reg, err := tools.LoadRegistry(yamlPath, []string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	exec := tools.NewExecutor(tools.NewBaseHTTPClient(), reg, []string{"127.0.0.1"})
	st := store.NewMemoryStore(time.Minute)
	defer st.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	guard := security.NewRoleGuard(nil, nil)
	mcpSrv := mcpserver.NewServer(mcpserver.Dependencies{
		Logger:     logger,
		ReadOnly:   false,
		RoleGuard:  guard,
		ConfirmMgr: security.NewConfirmationManager(st, time.Minute),
		Registry:   reg,
		Executor:   exec,
	})
	inProcess := middleware.ContextExtractor(guard)(sdkmcp.NewStreamableHTTPHandler(func(_ *http.Request) *sdkmcp.Server {
		return mcpSrv
	}, &sdkmcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, DisableLocalhostProtection: true}))

	orch := NewOrchestrator(&stubLLMProvider{}, NewToolRouter(inProcess, nil), session.NewManager(st, 10, time.Minute), false, 4, logger).
		WithToolRegistry(reg).
		WithSupportPhone("628110000999")

	var statusAlerts []string
	res, err := orch.Run(context.Background(), RunInput{
		SessionID:   "sess-1",
		SenderPhone: "628123456789",
		Channel:     "web",
		Message:     "check order ORD-55",
		OnStatus: func(e Event) {
			if e.NotifyUser {
				statusAlerts = append(statusAlerts, e.Message)
			}
		},
	}, nil)
	if err != nil {
		t.Fatalf("Orchestrator.Run failed: %v", err)
	}
	if !strings.Contains(res.Reply, "SHIPPED") {
		t.Fatalf("expected SHIPPED in reply, got: %s", res.Reply)
	}
	if len(statusAlerts) != 1 || statusAlerts[0] != "Looking up your order..." {
		t.Fatalf("expected dynamic progress alert, got: %v", statusAlerts)
	}
}

func TestExtractQRFromToolOutput(t *testing.T) {
	raw := "*STORE CREATE PAYMENT QR*\n{\n  \"order_id\": \"ORD-123\",\n  \"amount\": 50000,\n  \"status\": \"PENDING\"\n}\n- QR Payload: `000201010212DEMO_QR_PAYLOAD_12345`"
	media, sanitized := extractQRFromToolOutput(raw)
	if media == nil || media.Type != "image" || media.MimeType != "image/png" {
		t.Fatalf("expected PNG media attachment, got %+v", media)
	}
	decoded, err := base64.StdEncoding.DecodeString(media.DataBase64)
	if err != nil || len(decoded) < 8 || string(decoded[:8]) != "\x89PNG\r\n\x1a\n" {
		t.Fatalf("decoded data is not valid PNG: err=%v", err)
	}
	if strings.Contains(sanitized, "DEMO_QR_PAYLOAD_12345") {
		t.Fatalf("expected raw QR payload stripped from LLM context, got: %s", sanitized)
	}
}

func TestLoadPromptSpec_AndBuildSystemPrompt(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agent.yaml")
	if err := os.WriteFile(p, []byte(`
assistant_name: ShopBot
persona: You are ShopBot.
services_menu:
  - Order tracking
  - QR Payments
`), 0o600); err != nil {
		t.Fatal(err)
	}
	spec, err := LoadPromptSpec(p)
	if err != nil {
		t.Fatalf("LoadPromptSpec failed: %v", err)
	}
	webPrompt := BuildSystemPrompt(spec, "web", true, "628110000999")
	if !strings.Contains(webPrompt, "ShopBot") || !strings.Contains(webPrompt, "https://wa.me/628110000999") || !strings.Contains(webPrompt, ragToolName) {
		t.Fatalf("unexpected web prompt: %s", webPrompt)
	}
	waPrompt := BuildSystemPrompt(spec, "whatsapp", false, "628110000999")
	if !strings.Contains(waPrompt, "talk to human") || strings.Contains(waPrompt, "https://wa.me/") {
		t.Fatalf("unexpected whatsapp prompt: %s", waPrompt)
	}
}
