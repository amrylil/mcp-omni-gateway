package agent

import (
	"encoding/base64"
	"regexp"
	"strings"

	qrcode "github.com/skip2/go-qrcode"
)

// MediaAttachment carries generated binary media (such as a QR PNG image) back to channel adapters.
type MediaAttachment struct {
	Type       string `json:"type"` // "image"
	MimeType   string `json:"mime_type"`
	Filename   string `json:"filename,omitempty"`
	Caption    string `json:"caption,omitempty"`
	DataBase64 string `json:"data_base64"`
	DataURL    string `json:"data_url,omitempty"`
}

var qrPayloadPattern = regexp.MustCompile("(?m)^-\\s*QR Payload:\\s*`([^`\\r\\n]+)`\\s*$")

// extractQRFromToolOutput detects a standardized QR payload line inside MCP tool output,
// renders a 512x512 PNG image, and replaces the raw string so the LLM does not echo
// long QR payloads into text replies.
func extractQRFromToolOutput(toolOutput string) (*MediaAttachment, string) {
	match := qrPayloadPattern.FindStringSubmatch(toolOutput)
	if len(match) < 2 {
		return nil, toolOutput
	}
	payload := strings.TrimSpace(match[1])
	if payload == "" {
		return nil, toolOutput
	}

	pngBytes, err := qrcode.Encode(payload, qrcode.Medium, 512)
	if err != nil || len(pngBytes) == 0 {
		return nil, toolOutput
	}

	b64 := base64.StdEncoding.EncodeToString(pngBytes)
	caption, refID := buildQRCaption(toolOutput)
	filename := "payment-qr.png"
	if refID != "" {
		safeID := strings.Map(func(r rune) rune {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
				return r
			}
			return '-'
		}, refID)
		filename = "qr-" + safeID + ".png"
	}

	sanitized := qrPayloadPattern.ReplaceAllString(
		toolOutput,
		"- QR Image: [GENERATED & ATTACHED AUTOMATICALLY AS PNG — do not paste raw QR string in text reply]",
	)

	return &MediaAttachment{
		Type:       "image",
		MimeType:   "image/png",
		Filename:   filename,
		Caption:    caption,
		DataBase64: b64,
		DataURL:    "data:image/png;base64," + b64,
	}, sanitized
}

func buildQRCaption(toolOutput string) (caption string, refID string) {
	var meta []string
	for _, rawLine := range strings.Split(toolOutput, "\n") {
		line := strings.TrimSpace(rawLine)
		lower := strings.ToLower(line)
		switch {
		case strings.Contains(lower, "order_id"), strings.Contains(lower, "payment_id"), strings.Contains(lower, "reference"):
			if refID == "" {
				if _, val, ok := strings.Cut(line, ":"); ok {
					refID = strings.Trim(strings.TrimSpace(val), `", `)
				}
			}
			meta = append(meta, line)
		case strings.Contains(lower, "amount"), strings.Contains(lower, "expires_at"), strings.Contains(lower, "status"):
			meta = append(meta, line)
		}
		if len(meta) >= 4 {
			break
		}
	}

	var b strings.Builder
	b.WriteString("*Payment QR Code*\n")
	for _, m := range meta {
		b.WriteString(m)
		b.WriteByte('\n')
	}
	b.WriteString("\nScan or save this QR code image to complete your payment.")
	return strings.TrimSpace(b.String()), refID
}
