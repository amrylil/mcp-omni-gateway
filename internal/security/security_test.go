package security

import (
	"context"
	"testing"
	"time"

	"github.com/amrylil/mcp-omni-gateway/internal/store"
)

func TestNormalizePhone(t *testing.T) {
	cases := map[string]string{
		"0812-3456-7890":            "6281234567890",
		"+62 812 3456 7890":         "6281234567890",
		"6281234567890@c.us":        "6281234567890",
		"6281234567890:1@s.wa.net":  "6281234567890",
		"15551234567":               "15551234567",
		"":                          "",
		"abc":                       "",
	}
	for in, want := range cases {
		if got := NormalizePhone(in); got != want {
			t.Fatalf("NormalizePhone(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRoleGuard(t *testing.T) {
	guard := NewRoleGuard([]string{"08110001"}, []string{"+628120002"})
	if r := guard.ResolveRole("628110001"); r != RoleAdmin {
		t.Fatalf("expected RoleAdmin, got %s", r)
	}
	if r := guard.ResolveRole("628120002"); r != RoleMember {
		t.Fatalf("expected RoleMember, got %s", r)
	}
	if r := guard.ResolveRole("628999999"); r != RolePublic {
		t.Fatalf("expected RolePublic, got %s", r)
	}

	ctx := WithActor(context.Background(), Actor{Phone: "628120002", Role: RoleMember})
	if err := guard.Authorize(ctx, "refund_order", RoleAdmin, RoleMember); err != nil {
		t.Fatalf("expected authorized member, got %v", err)
	}
	if err := guard.Authorize(ctx, "system_purge", RoleAdmin); err == nil {
		t.Fatalf("expected forbidden for member calling admin-only tool")
	}
}

func TestConfirmationManager_TwoStepAndAntiTamper(t *testing.T) {
	st := store.NewMemoryStore(time.Minute)
	defer st.Close()
	mgr := NewConfirmationManager(st, time.Minute)
	ctx := context.Background()

	payload := map[string]any{"order_id": "ORD-101", "amount": 150000}
	token, _, err := mgr.CreateToken(ctx, "628123456", "create_payment", payload)
	if err != nil || token == "" {
		t.Fatalf("CreateToken failed: %v", err)
	}

	// Tampered payload must fail (and consumes token atomically).
	tampered := map[string]any{"order_id": "ORD-101", "amount": 999999}
	if err := mgr.VerifyAndConsume(ctx, token, "628123456", "create_payment", tampered); err != ErrConfirmTokenMismatch {
		t.Fatalf("expected ErrConfirmTokenMismatch, got %v", err)
	}

	// Re-using consumed token must fail.
	if err := mgr.VerifyAndConsume(ctx, token, "628123456", "create_payment", payload); err != ErrConfirmTokenInvalid {
		t.Fatalf("expected ErrConfirmTokenInvalid on replay, got %v", err)
	}

	// Valid flow succeeds once.
	token2, _, err := mgr.CreateToken(ctx, "628123456", "create_payment", payload)
	if err != nil {
		t.Fatalf("CreateToken 2 failed: %v", err)
	}
	if err := mgr.VerifyAndConsume(ctx, token2, "628123456", "create_payment", payload); err != nil {
		t.Fatalf("expected valid confirmation, got %v", err)
	}
	if err := mgr.VerifyAndConsume(ctx, token2, "628123456", "create_payment", payload); err != ErrConfirmTokenInvalid {
		t.Fatalf("expected single-use consumption, got %v", err)
	}
}

func TestValidateOutboundURL_SSRFGuard(t *testing.T) {
	if err := ValidateOutboundURL("http://127.0.0.1:8090/orders", nil); err == nil {
		t.Fatalf("expected loopback blocked without allowlist")
	}
	if err := ValidateOutboundURL("http://169.254.169.254/latest/meta-data", nil); err == nil {
		t.Fatalf("expected metadata IP blocked")
	}
	if err := ValidateOutboundURL("http://demo-store:8090/orders", []string{"demo-store"}); err != nil {
		t.Fatalf("expected allowlisted host permitted, got %v", err)
	}
	if err := ValidateOutboundURL("https://93.184.216.34/api", nil); err != nil {
		t.Fatalf("expected public IP allowed, got %v", err)
	}
}
