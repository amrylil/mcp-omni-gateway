package channel

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/amrylil/mcp-omni-gateway/internal/config"
	"github.com/amrylil/mcp-omni-gateway/internal/store"
)

type waIncoming struct {
	Phone          string
	SenderPhone    string
	ReplyChatID    string
	Message        string
	SessionID      string
	GatewaySession string
	MessageID      string
	FromMe         bool
}

type waOutboundRequest struct {
	Phone          string
	ReplyChatID    string
	Text           string
	GatewaySession string
}

type waOutboundImageRequest struct {
	Phone          string
	ReplyChatID    string
	Base64         string
	MimeType       string
	Filename       string
	Caption        string
	GatewaySession string
}

// WhatsAppProvider is the Hexagonal port for WhatsApp gateways (OpenWA, Meta Cloud, WAHA, generic).
type WhatsAppProvider interface {
	Name() string
	VerifySignature(r *http.Request, rawBody []byte, secret string) bool
	ParseWebhook(rawBody []byte) (waIncoming, bool)
	ResolvePhone(ctx context.Context, in waIncoming) string
	SendText(ctx context.Context, req waOutboundRequest) (string, error)
	SendImage(ctx context.Context, req waOutboundImageRequest) (string, error)
}

func newWhatsAppProvider(cfg config.WhatsAppConfig, st store.Store, httpClient *http.Client, logger *slog.Logger) WhatsAppProvider {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	switch strings.ToLower(strings.TrimSpace(cfg.Provider)) {
	case "openwa":
		return newOpenWAProvider(cfg, st, httpClient, logger)
	case "meta_cloud":
		return newMetaCloudProvider(cfg, httpClient, logger)
	case "waha":
		return newWAHAProvider(cfg, httpClient, logger)
	default:
		return newGenericWAProvider(cfg, httpClient, logger)
	}
}

func parseWebhookWithFallback(primary WhatsAppProvider, rawBody []byte) waIncoming {
	if primary != nil {
		if in, matched := primary.ParseWebhook(rawBody); matched {
			return in
		}
	}
	parsers := []func([]byte) (waIncoming, bool){
		parseOpenWAWebhook,
		parseWAHAWebhook,
		parseGenericWAWebhook,
		parseMetaCloudWebhook,
	}
	for _, parse := range parsers {
		if in, matched := parse(rawBody); matched {
			return in
		}
	}
	return waIncoming{}
}

func verifySharedSecretHeader(r *http.Request, secret string) bool {
	if secret == "" {
		return true
	}
	got := strings.TrimSpace(r.Header.Get("X-Webhook-Secret"))
	if got == "" {
		auth := strings.TrimSpace(r.Header.Get("Authorization"))
		got = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(secret)) == 1
}

func isIgnoredWAJID(jid string) bool {
	lower := strings.ToLower(strings.TrimSpace(jid))
	return strings.Contains(lower, "@g.us") || strings.Contains(lower, "status@broadcast")
}

func stripWAJID(jid string) string {
	jid = strings.TrimSpace(jid)
	if idx := strings.IndexByte(jid, '@'); idx > 0 {
		jid = jid[:idx]
	}
	return jid
}

func resolveWASessionID(configuredSession, gatewaySession string) string {
	cfgSess := strings.TrimSpace(configuredSession)
	if cfgSess != "" && cfgSess != "default" {
		return cfgSess
	}
	if gw := strings.TrimSpace(gatewaySession); gw != "" {
		return gw
	}
	if cfgSess != "" {
		return cfgSess
	}
	return "default"
}

func formatWAChatID(replyChatID, phone string) string {
	chatID := strings.TrimSpace(replyChatID)
	if chatID != "" && strings.Contains(chatID, "@") {
		return chatID
	}
	return phone + "@c.us"
}

func postJSONWebhook(ctx context.Context, client *http.Client, targetURL string, headers map[string]string, payload any, logger *slog.Logger, phone, chatID string) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		if logger != nil {
			logger.Error("whatsapp_outbound_send_failed", "phone", phone, "chat_id", chatID, "error", err)
		}
		return "", err
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return extractSentMessageID(respBody), nil
	}

	if logger != nil {
		logger.Error("whatsapp_outbound_http_error", "status", resp.StatusCode, "phone", phone, "chat_id", chatID, "body", strings.TrimSpace(string(respBody)))
	}
	return "", nil
}

func extractSentMessageID(respBody []byte) string {
	var sendResp struct {
		ID  string `json:"id"`
		Key struct {
			ID string `json:"id"`
		} `json:"key"`
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(respBody, &sendResp) != nil {
		return ""
	}
	switch {
	case sendResp.ID != "":
		return sendResp.ID
	case sendResp.Data.ID != "":
		return sendResp.Data.ID
	case sendResp.Key.ID != "":
		return sendResp.Key.ID
	default:
		return ""
	}
}
