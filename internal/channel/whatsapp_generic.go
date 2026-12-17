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

type genericWAProvider struct {
	cfg        config.WhatsAppConfig
	httpClient *http.Client
	logger     *slog.Logger
}

func newGenericWAProvider(cfg config.WhatsAppConfig, httpClient *http.Client, logger *slog.Logger) *genericWAProvider {
	return &genericWAProvider{
		cfg:        cfg,
		httpClient: httpClient,
		logger:     logger,
	}
}

func (p *genericWAProvider) Name() string { return "generic" }

func (p *genericWAProvider) VerifySignature(r *http.Request, _ []byte, secret string) bool {
	return verifySharedSecretHeader(r, secret)
}

func (p *genericWAProvider) ParseWebhook(rawBody []byte) (waIncoming, bool) {
	return parseGenericWAWebhook(rawBody)
}

func (p *genericWAProvider) ResolvePhone(_ context.Context, in waIncoming) string {
	return security.NormalizePhone(in.Phone)
}

func (p *genericWAProvider) SendText(ctx context.Context, req waOutboundRequest) (string, error) {
	var headers map[string]string
	if p.cfg.APIToken != "" {
		headers = map[string]string{"Authorization": "Bearer " + p.cfg.APIToken}
	}
	payload := map[string]any{
		"phone":   req.Phone,
		"message": req.Text,
	}
	return postJSONWebhook(ctx, p.httpClient, p.cfg.APIBaseURL, headers, payload, p.logger, req.Phone, req.Phone)
}

func (p *genericWAProvider) SendImage(ctx context.Context, req waOutboundImageRequest) (string, error) {
	var headers map[string]string
	if p.cfg.APIToken != "" {
		headers = map[string]string{"Authorization": "Bearer " + p.cfg.APIToken}
	}
	payload := map[string]any{
		"phone":        req.Phone,
		"message":      req.Caption,
		"image_base64": req.Base64,
		"mime_type":    req.MimeType,
		"filename":     req.Filename,
	}
	return postJSONWebhook(ctx, p.httpClient, p.cfg.APIBaseURL, headers, payload, p.logger, req.Phone, req.Phone)
}

func parseGenericWAWebhook(raw []byte) (waIncoming, bool) {
	var generic WhatsAppGenericRequest
	if err := json.Unmarshal(raw, &generic); err != nil {
		return waIncoming{}, false
	}
	fromRaw := strings.TrimSpace(generic.Phone)
	if fromRaw == "" {
		fromRaw = strings.TrimSpace(generic.From)
	}
	toRaw := strings.TrimSpace(generic.To)
	if isIgnoredWAJID(fromRaw) || isIgnoredWAJID(toRaw) {
		return waIncoming{}, true
	}

	p := fromRaw
	if generic.FromMe && toRaw != "" {
		p = toRaw
	}
	m := strings.TrimSpace(generic.Message)
	if m == "" {
		m = strings.TrimSpace(generic.Text)
	}
	if p == "" || m == "" {
		return waIncoming{}, false
	}
	return waIncoming{
		Phone:       stripWAJID(p),
		ReplyChatID: p,
		Message:     m,
		SessionID:   strings.TrimSpace(generic.SessionID),
		MessageID:   strings.TrimSpace(generic.MessageID),
		FromMe:      generic.FromMe,
	}, true
}
