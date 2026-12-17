package channel

// WebChatRequest is the JSON payload accepted by Web SSE and JSON chat endpoints.
type WebChatRequest struct {
	SessionID string `json:"session_id"`
	Phone     string `json:"phone,omitempty"` // optional; can also be supplied via X-Sender-Phone header
	Message   string `json:"message"`
	Model     string `json:"model,omitempty"` // optional custom model override
}

// WhatsAppGenericRequest is a clean generic webhook payload for custom WA gateways or bridges.
type WhatsAppGenericRequest struct {
	Phone     string `json:"phone"`
	From      string `json:"from,omitempty"`
	To        string `json:"to,omitempty"`
	Message   string `json:"message"`
	Text      string `json:"text,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	FromMe    bool   `json:"from_me,omitempty"`
	MessageID string `json:"message_id,omitempty"`
}
