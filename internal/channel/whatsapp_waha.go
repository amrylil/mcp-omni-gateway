package channel

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"github.com/amrylil/mcp-omni-gateway/internal/config"
	"github.com/amrylil/mcp-omni-gateway/internal/security"
)

type wahaProvider struct {
	cfg        config.WhatsAppConfig
	httpClient *http.Client
	logger     *slog.Logger
}

func newWAHAProvider(cfg config.WhatsAppConfig, httpClient *http.Client, logger *slog.Logger) *wahaProvider {
	return &wahaProvider{
		cfg:        cfg,
		httpClient: httpClient,
		logger:     logger,
	}
}

func (p *wahaProvider) Name() string { return "waha" }

func (p *wahaProvider) VerifySignature(r *http.Request, _ []byte, secret string) bool {
	return verifySharedSecretHeader(r, secret)
}

func (p *wahaProvider) ParseWebhook(rawBody []byte) (waIncoming, bool) {
	return parseWAHAWebhook(rawBody)
}

func (p *wahaProvider) ResolvePhone(_ context.Context, in waIncoming) string {
	return security.NormalizePhone(in.Phone)
}

func (p *wahaProvider) SendText(ctx context.Context, req waOutboundRequest) (string, error) {
	targetURL := strings.TrimRight(p.cfg.APIBaseURL, "/")
	if !strings.HasSuffix(targetURL, "/sendText") {
		targetURL += "/api/sendText"
	}
	chatID := formatWAChatID(req.ReplyChatID, req.Phone)
	headers := map[string]string{"X-Api-Key": p.cfg.APIToken}
	payload := map[string]any{
		"session": resolveWASessionID(p.cfg.SessionID, req.GatewaySession),
		"chatId":  chatID,
		"text":    req.Text,
	}
	return postJSONWebhook(ctx, p.httpClient, targetURL, headers, payload, p.logger, req.Phone, chatID)
}

func (p *wahaProvider) SendImage(ctx context.Context, req waOutboundImageRequest) (string, error) {
	targetURL := strings.TrimRight(p.cfg.APIBaseURL, "/")
	if !strings.HasSuffix(targetURL, "/sendImage") {
		targetURL += "/api/sendImage"
	}
	chatID := formatWAChatID(req.ReplyChatID, req.Phone)
	headers := map[string]string{"X-Api-Key": p.cfg.APIToken}
	payload := map[string]any{
		"session": resolveWASessionID(p.cfg.SessionID, req.GatewaySession),
		"chatId":  chatID,
		"caption": req.Caption,
		"file": map[string]string{
			"mimetype": req.MimeType,
			"filename": req.Filename,
			"data":     req.Base64,
		},
	}
	return postJSONWebhook(ctx, p.httpClient, targetURL, headers, payload, p.logger, req.Phone, chatID)
}

func parseWAHAWebhook(raw []byte) (waIncoming, bool) {
	var waha struct {
		Event   string `json:"event"`
		Session string `json:"session"`
		Payload struct {
			ID     string `json:"id"`
			From   string `json:"from"`
			To     string `json:"to"`
			FromMe bool   `json:"fromMe"`
			Body   string `json:"body"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(raw, &waha); err != nil {
		return waIncoming{}, false
	}
	if waha.Event == "" && waha.Payload.From == "" && waha.Payload.To == "" {
		return waIncoming{}, false
	}
	if waha.Event != "" && waha.Event != "message" && waha.Event != "message.any" {
		return waIncoming{}, true
	}
	if isIgnoredWAJID(waha.Payload.From) || isIgnoredWAJID(waha.Payload.To) {
		return waIncoming{}, true
	}

	rawPhone := strings.TrimSpace(waha.Payload.From)
	if waha.Payload.FromMe && strings.TrimSpace(waha.Payload.To) != "" {
		rawPhone = strings.TrimSpace(waha.Payload.To)
	}
	body := strings.TrimSpace(waha.Payload.Body)
	if rawPhone == "" || body == "" {
		return waIncoming{}, true
	}
	return waIncoming{
		Phone:          stripWAJID(rawPhone),
		ReplyChatID:    rawPhone,
		Message:        body,
		GatewaySession: strings.TrimSpace(waha.Session),
		MessageID:      strings.TrimSpace(waha.Payload.ID),
		FromMe:         waha.Payload.FromMe,
	}, true
}
