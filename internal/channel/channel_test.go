package channel

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/amrylil/mcp-omni-gateway/internal/agent"
	"github.com/amrylil/mcp-omni-gateway/internal/config"
	"github.com/amrylil/mcp-omni-gateway/internal/llm"
	"github.com/amrylil/mcp-omni-gateway/internal/middleware"
	"github.com/amrylil/mcp-omni-gateway/internal/security"
	"github.com/amrylil/mcp-omni-gateway/internal/store"
	"github.com/amrylil/mcp-omni-gateway/internal/tools"
)

type echoProvider struct {
	mu    sync.Mutex
	calls int
}

func (e *echoProvider) Name() string { return "echo" }
func (e *echoProvider) Chat(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	e.mu.Lock()
	e.calls++
	e.mu.Unlock()
	last := req.Messages[len(req.Messages)-1].Content
	return llm.ChatResponse{Model: "echo-1", Content: "Echo: " + last}, nil
}
func (e *echoProvider) ChatStream(_ context.Context, req llm.ChatRequest, onDelta func(llm.StreamDelta) error) (llm.ChatResponse, error) {
	e.mu.Lock()
	e.calls++
	e.mu.Unlock()
	last := req.Messages[len(req.Messages)-1].Content
	reply := "Echo: " + last
	if onDelta != nil {
		_ = onDelta(llm.StreamDelta{Text: reply})
	}
	return llm.ChatResponse{Model: "echo-1", Content: reply}, nil
}

func (e *echoProvider) CallCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

func postWAWebhook(t *testing.T, h *WhatsAppHandler, body, secret string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/webhook/whatsapp", bytes.NewBufferString(body))
	if secret != "" {
		req.Header.Set("X-Webhook-Secret", secret)
	}
	rec := httptest.NewRecorder()
	h.Webhook(rec, req)
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid json response (%d): %v | raw=%s", rec.Code, err, rec.Body.String())
	}
	return rec.Code, resp
}

func signOpenWABody(body, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestWebHandler_ChatStreamSSE(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	orch := agent.NewOrchestrator(&echoProvider{}, nil, nil, false, 3, logger)
	h := NewWebHandler(orch)

	body := bytes.NewBufferString(`{"session_id":"web-1","phone":"08123456789","message":"check order"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", body)
	rec := httptest.NewRecorder()

	h.ChatStream(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream, got %q", ct)
	}
	out := rec.Body.String()
	if !strings.Contains(out, "event: delta") || !strings.Contains(out, "Echo: check order") || !strings.Contains(out, "event: done") {
		t.Fatalf("unexpected SSE output: %s", out)
	}
}

func TestWhatsAppHandler_GenericWebhook(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	orch := agent.NewOrchestrator(&echoProvider{}, nil, nil, false, 3, logger)
	st := store.NewMemoryStore(time.Minute)
	defer st.Close()

	h := NewWhatsAppHandler(orch, st, config.WhatsAppConfig{
		WebhookSecret: "wa-secret",
		SyncReply:     true,
	}, nil, logger)

	code, resp := postWAWebhook(t, h, `{"phone":"0812-3456-7890","message":"hello gateway"}`, "wa-secret")
	if code != http.StatusOK || resp["phone"] != "6281234567890" || resp["reply"] != "Echo: hello gateway" {
		t.Fatalf("unexpected whatsapp response: code=%d resp=%+v", code, resp)
	}
}

func TestWhatsAppHandler_OpenWAHMACAndLIDHandover(t *testing.T) {
	var (
		mu       sync.Mutex
		sentBody map[string]any
	)
	openwaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/sessions/shop-bot/contacts/46587610960011@lid/phone" {
			_, _ = w.Write([]byte(`{"contactId":"46587610960011@lid","phone":"6282378398419"}`))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/sessions/shop-bot/messages/send-text" {
			mu.Lock()
			_ = json.NewDecoder(r.Body).Decode(&sentBody)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"data":{"id":"OPENWA_MSG_1"}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer openwaSrv.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	provider := &echoProvider{}
	orch := agent.NewOrchestrator(provider, nil, nil, false, 3, logger)
	st := store.NewMemoryStore(time.Minute)
	defer st.Close()

	guard := security.NewRoleGuard([]string{"6281188887777"}, nil)
	secret := "openwa-hmac-secret-123"
	h := NewWhatsAppHandler(orch, st, config.WhatsAppConfig{
		Provider:         "openwa",
		WebhookSecret:    secret,
		APIBaseURL:       openwaSrv.URL,
		APIToken:         "openwa-api-key",
		SessionID:        "shop-bot",
		AdminNotifyPhone: "6281199998888",
		HandoverTTL:      30 * time.Minute,
		SyncReply:        true,
		Timeout:          5 * time.Second,
	}, openwaSrv.Client(), logger).WithRoleGuard(guard)

	payload := `{"event":"message.received","sessionId":"shop-bot","data":{"id":"L1","chatId":"46587610960011@lid","from":"46587610960011@lid","to":"6288991354365@c.us","fromMe":false,"body":"hello"}}`

	// 1. Bad HMAC returns 401.
	reqBad := httptest.NewRequest(http.MethodPost, "/webhook/whatsapp", bytes.NewBufferString(payload))
	reqBad.Header.Set("X-OpenWA-Signature", "sha256=deadbeef")
	recBad := httptest.NewRecorder()
	h.Webhook(recBad, reqBad)
	if recBad.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad OpenWA HMAC, got %d", recBad.Code)
	}

	// 2. Valid HMAC resolves @lid -> 6282378398419 and sends outbound to 46587610960011@lid.
	reqOK := httptest.NewRequest(http.MethodPost, "/webhook/whatsapp", bytes.NewBufferString(payload))
	reqOK.Header.Set("X-OpenWA-Signature", signOpenWABody(payload, secret))
	recOK := httptest.NewRecorder()
	h.Webhook(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", recOK.Code, recOK.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(recOK.Body.Bytes(), &resp)
	if resp["phone"] != "6282378398419" {
		t.Fatalf("expected resolved phone 6282378398419, got %v", resp["phone"])
	}
	mu.Lock()
	gotChatID := sentBody["chatId"]
	mu.Unlock()
	if gotChatID != "46587610960011@lid" {
		t.Fatalf("expected outbound chatId to remain @lid, got %v", gotChatID)
	}

	// 3. Bot message.sent echo does not trigger handover.
	echoPayload := `{"event":"message.sent","sessionId":"shop-bot","data":{"id":"OPENWA_MSG_1","chatId":"46587610960011@lid","to":"46587610960011@lid","fromMe":true,"body":"Echo: hello"}}`
	reqEcho := httptest.NewRequest(http.MethodPost, "/webhook/whatsapp", bytes.NewBufferString(echoPayload))
	reqEcho.Header.Set("X-OpenWA-Signature", signOpenWABody(echoPayload, secret))
	recEcho := httptest.NewRecorder()
	h.Webhook(recEcho, reqEcho)
	if !strings.Contains(recEcho.Body.String(), `"bot_echo_ignored"`) {
		t.Fatalf("expected bot_echo_ignored, got %s", recEcho.Body.String())
	}

	// 4. Remote admin /pause 082378398419 pauses AI for the @lid user, /bot resumes it.
	pausePayload := `{"event":"message.received","sessionId":"shop-bot","data":{"id":"A1","chatId":"6281188887777@c.us","from":"6281188887777@c.us","fromMe":false,"body":"/pause 082378398419"}}`
	reqPause := httptest.NewRequest(http.MethodPost, "/webhook/whatsapp", bytes.NewBufferString(pausePayload))
	reqPause.Header.Set("X-OpenWA-Signature", signOpenWABody(pausePayload, secret))
	recPause := httptest.NewRecorder()
	h.Webhook(recPause, reqPause)
	if !strings.Contains(recPause.Body.String(), `"admin_handover_paused"`) {
		t.Fatalf("expected admin_handover_paused, got %s", recPause.Body.String())
	}

	reqCust := httptest.NewRequest(http.MethodPost, "/webhook/whatsapp", bytes.NewBufferString(payload))
	reqCust.Header.Set("X-OpenWA-Signature", signOpenWABody(payload, secret))
	recCust := httptest.NewRecorder()
	h.Webhook(recCust, reqCust)
	if !strings.Contains(recCust.Body.String(), `"handover_active"`) || provider.CallCount() != 1 {
		t.Fatalf("expected handover_active with 1 LLM call, got %s calls=%d", recCust.Body.String(), provider.CallCount())
	}

	resumePayload := `{"event":"message.received","sessionId":"shop-bot","data":{"id":"A2","chatId":"6281199998888@c.us","from":"6281199998888@c.us","fromMe":false,"body":"/bot 082378398419"}}`
	reqRes := httptest.NewRequest(http.MethodPost, "/webhook/whatsapp", bytes.NewBufferString(resumePayload))
	reqRes.Header.Set("X-OpenWA-Signature", signOpenWABody(resumePayload, secret))
	recRes := httptest.NewRecorder()
	h.Webhook(recRes, reqRes)
	if !strings.Contains(recRes.Body.String(), `"admin_handover_resumed"`) {
		t.Fatalf("expected admin_handover_resumed, got %s", recRes.Body.String())
	}
}

type qrFlowStubProvider struct {
	step int
}

func (q *qrFlowStubProvider) Name() string { return "qr-flow-stub" }
func (q *qrFlowStubProvider) Chat(_ context.Context, _ llm.ChatRequest) (llm.ChatResponse, error) {
	q.step++
	if q.step == 1 {
		return llm.ChatResponse{
			Model: "qr-flow-stub",
			ToolCalls: []llm.ToolCall{{
				ID:        "call_qr_1",
				Name:      "store_create_payment_qr",
				Arguments: json.RawMessage(`{"order_id":"ORD-99","confirmed":true}`),
			}},
		}, nil
	}
	return llm.ChatResponse{
		Model:   "qr-flow-stub",
		Content: "Your payment QR for ORD-99 is attached.",
	}, nil
}
func (q *qrFlowStubProvider) ChatStream(ctx context.Context, req llm.ChatRequest, onDelta func(llm.StreamDelta) error) (llm.ChatResponse, error) {
	return q.Chat(ctx, req)
}

func TestWhatsAppHandler_OpenWASendsQRProgressAndImage(t *testing.T) {
	yamlPath := filepath.Join(t.TempDir(), "tools.yaml")
	if err := os.WriteFile(yamlPath, []byte(`
services:
  shop:
    base_url: "http://127.0.0.1:9999"
tools:
  - name: store_create_payment_qr
    description: Generate QR payment
    service: shop
    method: POST
    path: /payments/qr
    requires_confirmation: true
    progress_message: "Generating your QR code now, please hold on..."
`), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := tools.LoadRegistry(yamlPath, []string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}

	mcpSrv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test-qr", Version: "1.0.0"}, nil)
	sdkmcp.AddTool(mcpSrv, &sdkmcp.Tool{
		Name:        "store_create_payment_qr",
		Description: "Mock QR generator",
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, _ struct {
		OrderID   string `json:"order_id"`
		Confirmed bool   `json:"confirmed"`
	}) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{
			Content: []sdkmcp.Content{&sdkmcp.TextContent{
				Text: "*PAYMENT QR*\n- order_id: ORD-99\n- amount: 100000\n- QR Payload: `000201010212DEMO_QR_99`",
			}},
		}, nil, nil
	})
	guard := security.NewRoleGuard(nil, nil)
	inProcess := middleware.ContextExtractor(guard)(sdkmcp.NewStreamableHTTPHandler(func(_ *http.Request) *sdkmcp.Server {
		return mcpSrv
	}, &sdkmcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, DisableLocalhostProtection: true}))

	var (
		mu      sync.Mutex
		paths   []string
		texts   []string
		imgBody map[string]any
	)
	openwaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/api/sessions/shop/messages/send-text":
			if txt, ok := body["text"].(string); ok {
				texts = append(texts, txt)
			}
		case "/api/sessions/shop/messages/send-image":
			imgBody = body
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"id":"OUT_QR_1"}}`))
	}))
	defer openwaSrv.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	orch := agent.NewOrchestrator(&qrFlowStubProvider{}, agent.NewToolRouter(inProcess, nil), nil, false, 4, logger).
		WithToolRegistry(reg)
	st := store.NewMemoryStore(time.Minute)
	defer st.Close()

	h := NewWhatsAppHandler(orch, st, config.WhatsAppConfig{
		Provider:   "openwa",
		APIBaseURL: openwaSrv.URL,
		SessionID:  "shop",
		SyncReply:  true,
		Timeout:    5 * time.Second,
	}, openwaSrv.Client(), logger)

	code, resp := postWAWebhook(t, h, `{"event":"message.received","sessionId":"shop","data":{"id":"M_QR","chatId":"6281234567890@c.us","from":"6281234567890@c.us","fromMe":false,"body":"YES"}}`, "")
	if code != http.StatusOK || resp["status"] != "success" {
		t.Fatalf("expected 200 success, got %d %+v", code, resp)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 3 ||
		paths[0] != "/api/sessions/shop/messages/send-text" ||
		paths[1] != "/api/sessions/shop/messages/send-text" ||
		paths[2] != "/api/sessions/shop/messages/send-image" {
		t.Fatalf("expected progress text -> final text -> image, got paths=%v", paths)
	}
	if len(texts) != 2 || !strings.Contains(texts[0], "Generating your QR code now") {
		t.Fatalf("expected progress alert first, got texts=%v", texts)
	}
	if imgBody["mimetype"] != "image/png" || imgBody["base64"] == "" {
		t.Fatalf("expected PNG image payload, got %+v", imgBody)
	}
}

func TestWhatsAppHandler_MetaCloudEchoHandover(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	provider := &echoProvider{}
	orch := agent.NewOrchestrator(provider, nil, nil, false, 3, logger)
	st := store.NewMemoryStore(time.Minute)
	defer st.Close()

	h := NewWhatsAppHandler(orch, st, config.WhatsAppConfig{
		Provider:    "meta_cloud",
		HandoverTTL: 30 * time.Minute,
		SyncReply:   true,
	}, nil, logger)

	metaEcho := `{"entry":[{"changes":[{"value":{"message_echoes":[{"id":"wamid.echo1","to":"6281234567890","type":"text","text":{"body":"Hi, agent taking over"}}]}}]}]}`
	code, resp := postWAWebhook(t, h, metaEcho, "")
	if code != http.StatusOK || resp["status"] != "handover_activated" {
		t.Fatalf("expected handover_activated, got %d %+v", code, resp)
	}

	metaCustomer := `{"entry":[{"changes":[{"value":{"messages":[{"id":"wamid.cust1","from":"6281234567890","type":"text","text":{"body":"thanks"}}]}}]}]}`
	code, resp = postWAWebhook(t, h, metaCustomer, "")
	if code != http.StatusOK || resp["status"] != "handover_active" || provider.CallCount() != 0 {
		t.Fatalf("expected handover_active with 0 LLM calls, got %d %+v calls=%d", code, resp, provider.CallCount())
	}
}
