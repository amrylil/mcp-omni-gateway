package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/amrylil/mcp-omni-gateway/internal/middleware"
	"github.com/amrylil/mcp-omni-gateway/internal/security"
	"github.com/amrylil/mcp-omni-gateway/internal/store"
	"github.com/amrylil/mcp-omni-gateway/internal/tools"
)

func buildTestRegistry(t *testing.T, baseURL string) (*tools.Registry, *tools.Executor) {
	t.Helper()
	yamlPath := filepath.Join(t.TempDir(), "tools.yaml")
	content := `
services:
  demo:
    base_url: "` + baseURL + `"
    timeout_seconds: 5
tools:
  - name: store_check_order
    description: Check order status
    service: demo
    method: GET
    path: /orders/{{order_id}}
    idempotent_read: true
    allowed_roles: ["public", "member", "admin"]
    parameters:
      order_id: { type: string, required: true }
  - name: store_create_payment_qr
    description: Generate payment QR code
    service: demo
    method: POST
    path: /payments/qr
    requires_confirmation: true
    qr_payload_field: "data.qr_string"
    allowed_roles: ["public", "member", "admin"]
    parameters:
      order_id: { type: string, required: true }
  - name: store_create_refund
    description: Issue order refund (member/admin only)
    service: demo
    method: POST
    path: /refunds
    write: true
    requires_confirmation: true
    allowed_roles: ["member", "admin"]
    parameters:
      order_id: { type: string, required: true }
`
	if err := os.WriteFile(yamlPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := tools.LoadRegistry(yamlPath, []string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	exec := tools.NewExecutor(tools.NewBaseHTTPClient(), reg, []string{"127.0.0.1"})
	return reg, exec
}

func callMCPJSONRPC(t *testing.T, h http.Handler, phone string, body map[string]any) (int, string) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(middleware.HeaderSenderPhone, phone)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestNewServer_ReadOnlyOmitsWriteTools(t *testing.T) {
	reg, exec := buildTestRegistry(t, "http://127.0.0.1:9999")
	st := store.NewMemoryStore(time.Minute)
	defer st.Close()

	srv := NewServer(Dependencies{
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		ReadOnly:   true,
		RoleGuard:  security.NewRoleGuard(nil, nil),
		ConfirmMgr: security.NewConfirmationManager(st, time.Minute),
		Registry:   reg,
		Executor:   exec,
	})
	h := middleware.ContextExtractor(security.NewRoleGuard(nil, nil))(
		sdkmcp.NewStreamableHTTPHandler(func(_ *http.Request) *sdkmcp.Server { return srv }, &sdkmcp.StreamableHTTPOptions{
			Stateless:                  true,
			JSONResponse:               true,
			DisableLocalhostProtection: true,
		}),
	)

	code, out := callMCPJSONRPC(t, h, "628123456789", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
	})
	if code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", code, out)
	}
	if !strings.Contains(out, "store_check_order") {
		t.Fatalf("expected read tool registered, got: %s", out)
	}
	if strings.Contains(out, "store_create_payment_qr") || strings.Contains(out, "store_create_refund") {
		t.Fatalf("expected write/payment tools omitted when ReadOnly=true, got: %s", out)
	}
}

func TestNewServer_RBACAndTwoStepConfirmation(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/payments/qr" {
			_, _ = w.Write([]byte(`{"data":{"order_id":"ORD-77","qr_string":"000201010212TESTQR77"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"refunded"}`))
	}))
	defer upstream.Close()

	reg, exec := buildTestRegistry(t, upstream.URL)
	st := store.NewMemoryStore(time.Minute)
	defer st.Close()
	guard := security.NewRoleGuard([]string{"6281100001"}, []string{"6281200002"})

	srv := NewServer(Dependencies{
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		ReadOnly:   false,
		RoleGuard:  guard,
		ConfirmMgr: security.NewConfirmationManager(st, time.Minute),
		Registry:   reg,
		Executor:   exec,
	})
	h := middleware.ContextExtractor(guard)(
		sdkmcp.NewStreamableHTTPHandler(func(_ *http.Request) *sdkmcp.Server { return srv }, &sdkmcp.StreamableHTTPOptions{
			Stateless:                  true,
			JSONResponse:               true,
			DisableLocalhostProtection: true,
		}),
	)

	// 1. Public user calling member/admin-only tool is denied by RoleGuard.
	code, out := callMCPJSONRPC(t, h, "6289900009", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "store_create_refund",
			"arguments": map[string]any{"order_id": "ORD-77", "confirmed": false},
		},
	})
	if code != http.StatusOK || !strings.Contains(out, "Access denied") {
		t.Fatalf("expected RBAC access denied, got %d: %s", code, out)
	}

	// 2. Step 1 (confirmed=false) returns preview + confirmation_token without executing upstream.
	code, previewOut := callMCPJSONRPC(t, h, "6289900009", map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "store_create_payment_qr",
			"arguments": map[string]any{"order_id": "ORD-77", "confirmed": false},
		},
	})
	if code != http.StatusOK || !strings.Contains(previewOut, "CONFIRMATION REQUIRED") {
		t.Fatalf("expected confirmation preview, got %d: %s", code, previewOut)
	}

	tokenRe := regexp.MustCompile("confirmation_token: `([a-f0-9]+)`")
	match := tokenRe.FindStringSubmatch(previewOut)
	if len(match) < 2 {
		t.Fatalf("expected confirmation_token in preview, got: %s", previewOut)
	}
	token := match[1]

	// 3. Step 2 (confirmed=true + exact token) executes upstream and formats QR Payload.
	code, execOut := callMCPJSONRPC(t, h, "6289900009", map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "store_create_payment_qr",
			"arguments": map[string]any{"order_id": "ORD-77", "confirmed": true, "confirmation_token": token},
		},
	})
	if code != http.StatusOK || !strings.Contains(execOut, "000201010212TESTQR77") {
		t.Fatalf("expected upstream QR result, got %d: %s", code, execOut)
	}
	_ = context.Background()
}
