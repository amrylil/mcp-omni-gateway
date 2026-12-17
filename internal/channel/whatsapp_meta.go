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

type metaCloudProvider struct {
	cfg        config.WhatsAppConfig
	httpClient *http.Client
	logger     *slog.Logger
}

func newMetaCloudProvider(cfg config.WhatsAppConfig, httpClient *http.Client, logger *slog.Logger) *metaCloudProvider {
	return &metaCloudProvider{
		cfg:        cfg,
		httpClient: httpClient,
		logger:     logger,
	}
}

func (p *metaCloudProvider) Name() string { return "meta_cloud" }

func (p *metaCloudProvider) VerifySignature(r *http.Request, _ []byte, secret string) bool {
	return verifySharedSecretHeader(r, secret)
}

func (p *metaCloudProvider) ParseWebhook(rawBody []byte) (waIncoming, bool) {
	return parseMetaCloudWebhook(rawBody)
}

func (p *metaCloudProvider) ResolvePhone(_ context.Context, in waIncoming) string {
	return security.NormalizePhone(in.Phone)
}

func (p *metaCloudProvider) SendText(ctx context.Context, req waOutboundRequest) (string, error) {
	var headers map[string]string
	if p.cfg.APIToken != "" {
		headers = map[string]string{"Authorization": "Bearer " + p.cfg.APIToken}
	}
	payload := map[string]any{
		"messaging_product": "whatsapp",
		"to":                req.Phone,
		"type":              "text",
		"text":              map[string]string{"body": req.Text},
	}
	return postJSONWebhook(ctx, p.httpClient, p.cfg.APIBaseURL, headers, payload, p.logger, req.Phone, req.Phone)
}

func (p *metaCloudProvider) SendImage(_ context.Context, req waOutboundImageRequest) (string, error) {
	if p.logger != nil {
		p.logger.Warn("meta_cloud_base64_image_not_supported", "phone", req.Phone, "filename", req.Filename)
	}
	return "", nil
}

func parseMetaCloudWebhook(raw []byte) (waIncoming, bool) {
	var meta struct {
		Entry []struct {
			Changes []struct {
				Value struct {
					Messages []struct {
						ID   string `json:"id"`
						From string `json:"from"`
						Type string `json:"type"`
						Text struct {
							Body string `json:"body"`
						} `json:"text"`
					} `json:"messages"`
					MessageEchoes []struct {
						ID   string `json:"id"`
						To   string `json:"to"`
						Type string `json:"type"`
						Text struct {
							Body string `json:"body"`
						} `json:"text"`
					} `json:"message_echoes"`
				} `json:"value"`
			} `json:"changes"`
		} `json:"entry"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil || len(meta.Entry) == 0 {
		return waIncoming{}, false
	}

	for _, e := range meta.Entry {
		for _, ch := range e.Changes {
			for _, m := range ch.Value.Messages {
				if m.From != "" && strings.TrimSpace(m.Text.Body) != "" {
					return waIncoming{
						Phone:     stripWAJID(m.From),
						Message:   strings.TrimSpace(m.Text.Body),
						MessageID: strings.TrimSpace(m.ID),
						FromMe:    false,
					}, true
				}
			}
			for _, echo := range ch.Value.MessageEchoes {
				if echo.To != "" && strings.TrimSpace(echo.Text.Body) != "" {
					return waIncoming{
						Phone:     stripWAJID(echo.To),
						Message:   strings.TrimSpace(echo.Text.Body),
						MessageID: strings.TrimSpace(echo.ID),
						FromMe:    true,
					}, true
				}
			}
		}
	}
	return waIncoming{}, true
}
