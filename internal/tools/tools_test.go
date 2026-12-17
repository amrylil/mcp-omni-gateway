package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/amrylil/mcp-omni-gateway/internal/security"
)

func TestLoadRegistry_EnvExpansionAndSSRF(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "tools.yaml")
	content := `
services:
  shop:
    base_url: "${TEST_SHOP_URL:-http://127.0.0.1:8090}"
    timeout_seconds: 10
    headers:
      X-API-KEY: "${TEST_SHOP_KEY:-secret-123}"
tools:
  - name: check_order
    description: Check order status
    service: shop
    method: GET
    path: /orders/{{order_id}}
    idempotent_read: true
    allowed_roles: ["public", "member", "admin"]
    parameters:
      order_id:
        type: string
        required: true
  - name: create_qr
    description: Create QR payment
    service: shop
    method: POST
    path: /payments/qr
    requires_confirmation: true
    progress_message: "Generating QR..."
    qr_payload_field: "data.qr_string"
    allowed_roles: ["public", "admin"]
    parameters:
      order_id:
        type: string
        required: true
`
	if err := os.WriteFile(yamlPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	// Without allowlist, 127.0.0.1 must be blocked by SSRF policy.
	if _, err := LoadRegistry(yamlPath, nil); err == nil {
		t.Fatalf("expected SSRF error when 127.0.0.1 is not allowlisted")
	}

	// With allowlist, loads cleanly and injects two-step schema fields.
	reg, err := LoadRegistry(yamlPath, []string{"127.0.0.1"})
	if err != nil {
		t.Fatalf("LoadRegistry failed: %v", err)
	}
	if len(reg.Tools) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(reg.Tools))
	}

	schemaRaw := reg.Tools[1].BuildInputSchema()
	var schema map[string]any
	if err := json.Unmarshal(schemaRaw, &schema); err != nil {
		t.Fatal(err)
	}
	props := schema["properties"].(map[string]any)
	if _, ok := props["confirmed"]; !ok {
		t.Fatalf("expected confirmed property injected for confirmation-gated tool")
	}
	if _, ok := props["confirmation_token"]; !ok {
		t.Fatalf("expected confirmation_token property injected")
	}

	// ProgressMessage only fires when confirmed=true.
	if _, ok := reg.ProgressMessageFor("create_qr", json.RawMessage(`{"confirmed":false}`)); ok {
		t.Fatalf("expected progress suppressed when confirmed=false")
	}
	if msg, ok := reg.ProgressMessageFor("create_qr", json.RawMessage(`{"confirmed":true}`)); !ok || msg != "Generating QR..." {
		t.Fatalf("expected progress message when confirmed=true, got %q (%v)", msg, ok)
	}
}

func TestExecutor_RetryAuditAndQRExtraction(t *testing.T) {
	var getAttempts atomic.Int32
	var mutationAttempts atomic.Int32
	var gotActorSource, gotActorPhone, gotHeaderCase string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotActorSource = r.Header.Get("X-Actor-Source")
		gotActorPhone = r.Header.Get("X-Actor-Phone")
		if vals := r.Header["X-Api-Key-Custom"]; len(vals) > 0 {
			gotHeaderCase = vals[0]
		}
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/orders/ORD-1":
			n := getAttempts.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"message":"temporary error"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"PAID","order_id":"ORD-1"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/charge/ORD-1":
			// Simulates a mutation endpoint over HTTP GET (must NEVER retry!)
			mutationAttempts.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"gateway timeout"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/payments/qr":
			_, _ = w.Write([]byte(`{"data":{"order_id":"ORD-1","qr_string":"000201010212DEMOQR"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	reg := &Registry{
		Services: map[string]ServiceSpec{
			"shop": {
				BaseURL:        srv.URL,
				TimeoutSeconds: 5,
				Headers:        map[string]string{"X-Api-Key-Custom": "exact-case-secret"},
			},
		},
		byName: map[string]ToolSpec{},
	}
	exec := NewExecutor(NewBaseHTTPClient(), reg, []string{"127.0.0.1"})

	ctx := security.WithActor(context.Background(), security.Actor{
		Phone:     "628123456789",
		Role:      security.RoleMember,
		RequestID: "req-42",
	})

	// 1. Idempotent read retries on 503 and succeeds on attempt 2.
	readSpec := ToolSpec{
		Name:           "check_order",
		Service:        "shop",
		Method:         http.MethodGet,
		Path:           "/orders/{{order_id}}",
		IdempotentRead: true,
		Parameters:     map[string]ParamSpec{"order_id": {Type: "string", Required: true}},
	}
	res, err := exec.Execute(ctx, readSpec, map[string]any{"order_id": "ORD-1"})
	if err != nil {
		t.Fatalf("expected idempotent read retry to succeed, got %v", err)
	}
	if getAttempts.Load() != 2 {
		t.Fatalf("expected 2 attempts on transient 503, got %d", getAttempts.Load())
	}
	if gotActorSource != AuditActorSourceValue || gotActorPhone != "628123456789" || gotHeaderCase != "exact-case-secret" {
		t.Fatalf("audit/custom headers mismatch: source=%q phone=%q custom=%q", gotActorSource, gotActorPhone, gotHeaderCase)
	}
	if !strings.Contains(res.Formatted, "ORD-1") {
		t.Fatalf("unexpected formatted output: %s", res.Formatted)
	}

	// 2. Non-idempotent GET must NEVER retry.
	mutGetSpec := ToolSpec{
		Name:           "charge_get",
		Service:        "shop",
		Method:         http.MethodGet,
		Path:           "/charge/{{order_id}}",
		IdempotentRead: false,
		Write:          true,
		Parameters:     map[string]ParamSpec{"order_id": {Type: "string", Required: true}},
	}
	_, mutErr := exec.Execute(ctx, mutGetSpec, map[string]any{"order_id": "ORD-1"})
	if mutErr == nil || mutationAttempts.Load() != 1 {
		t.Fatalf("expected single attempt without retry on mutation GET, attempts=%d err=%v", mutationAttempts.Load(), mutErr)
	}

	// 3. QR payload extraction appends standardized QR Payload line.
	qrSpec := ToolSpec{
		Name:                 "create_qr",
		Service:              "shop",
		Method:               http.MethodPost,
		Path:                 "/payments/qr",
		RequiresConfirmation: true,
		QRPayloadField:       "data.qr_string",
		Parameters:           map[string]ParamSpec{"order_id": {Type: "string", Required: true}},
	}
	qrRes, err := exec.Execute(ctx, qrSpec, map[string]any{"order_id": "ORD-1"})
	if err != nil {
		t.Fatalf("QR execute failed: %v", err)
	}
	if qrRes.QRPayload != "000201010212DEMOQR" || !strings.Contains(qrRes.Formatted, "- QR Payload: `000201010212DEMOQR`") {
		t.Fatalf("unexpected QR extraction result: %+v", qrRes)
	}
}
