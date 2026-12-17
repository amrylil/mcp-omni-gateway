package mcpserver

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/amrylil/mcp-omni-gateway/internal/security"
	"github.com/amrylil/mcp-omni-gateway/internal/tools"
)

// PreviewField represents one human-readable parameter in a two-step confirmation preview.
type PreviewField struct {
	Label string
	Value string
}

// ConfirmationPreview summarizes a pending write/payment action requiring explicit approval.
type ConfirmationPreview struct {
	ToolName          string
	ActionTitle       string
	SummaryFields     []PreviewField
	ConfirmationToken string
	ExpiresAt         time.Time
}

// FormatConfirmationPreview produces a clean preview message with a single-use token.
func FormatConfirmationPreview(p ConfirmationPreview) string {
	var b strings.Builder
	fmt.Fprintf(&b, "*CONFIRMATION REQUIRED: %s*\n", p.ActionTitle)
	for _, f := range p.SummaryFields {
		if strings.TrimSpace(f.Value) != "" {
			fmt.Fprintf(&b, "- %s: %s\n", f.Label, f.Value)
		}
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "confirmation_token: `%s`\n", p.ConfirmationToken)
	if !p.ExpiresAt.IsZero() {
		fmt.Fprintf(&b, "Expires at: %s\n", p.ExpiresAt.Format("15:04:05 MST"))
	}
	b.WriteString("\nReply \"YES\" to confirm, or cancel if any detail does not match.")
	return strings.TrimSpace(b.String())
}

// FormatError renders security and upstream errors cleanly without leaking internal secrets.
func FormatError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, security.ErrForbidden) {
		return "Access denied: " + err.Error()
	}
	if errors.Is(err, security.ErrConfirmTokenInvalid) || errors.Is(err, security.ErrConfirmTokenMismatch) {
		return "Confirmation failed: " + err.Error() + ". Please request a fresh preview."
	}
	var upErr *tools.UpstreamError
	if errors.As(err, &upErr) {
		return fmt.Sprintf("Upstream service %s returned an error: %s", upErr.Service, upErr.Error())
	}
	return "Operation failed: " + err.Error()
}
