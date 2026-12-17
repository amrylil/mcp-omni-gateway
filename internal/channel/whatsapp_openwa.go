package channel

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/amrylil/mcp-omni-gateway/internal/config"
	"github.com/amrylil/mcp-omni-gateway/internal/security"
	"github.com/amrylil/mcp-omni-gateway/internal/store"
)

const lidPhoneCacheTTL = 24 * time.Hour

type openWAProvider struct {
	cfg        config.WhatsAppConfig
	store      store.Store
	httpClient *http.Client
	logger     *slog.Logger
}

func newOpenWAProvider(cfg config.WhatsAppConfig, st store.Store, httpClient *http.Client, logger *slog.Logger) *openWAProvider {
	return &openWAProvider{
		cfg:        cfg,
		store:      st,
		httpClient: httpClient,
		logger:     logger,
	}
}

func (p *openWAProvider) Name() string { return "openwa" }

func (p *openWAProvider) VerifySignature(r *http.Request, rawBody []byte, secret string) bool {
	if sig := strings.TrimSpace(r.Header.Get("X-OpenWA-Signature")); sig != "" {
		return verifyOpenWASignature(rawBody, sig, secret)
	}
	return verifySharedSecretHeader(r, secret)
}

func (p *openWAProvider) ParseWebhook(rawBody []byte) (waIncoming, bool) {
	return parseOpenWAWebhook(rawBody)
}

func (p *openWAProvider) ResolvePhone(ctx context.Context, in waIncoming) string {
	if resolved := security.NormalizePhone(in.SenderPhone); resolved != "" {
		return resolved
	}
	if strings.HasSuffix(strings.ToLower(strings.TrimSpace(in.ReplyChatID)), "@lid") {
		if resolved := p.resolveLIDPhone(ctx, in.ReplyChatID, in.GatewaySession); resolved != "" {
			return resolved
		}
	}
	return security.NormalizePhone(in.Phone)
}

func (p *openWAProvider) SendText(ctx context.Context, req waOutboundRequest) (string, error) {
	sessionID := resolveWASessionID(p.cfg.SessionID, req.GatewaySession)
	base := strings.TrimRight(p.cfg.APIBaseURL, "/")
	var targetURL string
	switch {
	case strings.HasSuffix(base, "/send-text"):
		targetURL = base
	case strings.HasSuffix(base, "/api"):
		targetURL = base + "/sessions/" + url.PathEscape(sessionID) + "/messages/send-text"
	default:
		targetURL = base + "/api/sessions/" + url.PathEscape(sessionID) + "/messages/send-text"
	}

	chatID := formatWAChatID(req.ReplyChatID, req.Phone)
	headers := map[string]string{"X-API-Key": p.cfg.APIToken}
	payload := map[string]any{
		"chatId": chatID,
		"text":   req.Text,
	}
	return postJSONWebhook(ctx, p.httpClient, targetURL, headers, payload, p.logger, req.Phone, chatID)
}

func (p *openWAProvider) SendImage(ctx context.Context, req waOutboundImageRequest) (string, error) {
	sessionID := resolveWASessionID(p.cfg.SessionID, req.GatewaySession)
	base := strings.TrimRight(p.cfg.APIBaseURL, "/")
	var targetURL string
	switch {
	case strings.HasSuffix(base, "/send-image"):
		targetURL = base
	case strings.HasSuffix(base, "/api"):
		targetURL = base + "/sessions/" + url.PathEscape(sessionID) + "/messages/send-image"
	default:
		targetURL = base + "/api/sessions/" + url.PathEscape(sessionID) + "/messages/send-image"
	}

	chatID := formatWAChatID(req.ReplyChatID, req.Phone)
	headers := map[string]string{"X-API-Key": p.cfg.APIToken}
	payload := map[string]any{
		"chatId":   chatID,
		"base64":   req.Base64,
		"mimetype": req.MimeType,
		"filename": req.Filename,
		"caption":  req.Caption,
	}
	return postJSONWebhook(ctx, p.httpClient, targetURL, headers, payload, p.logger, req.Phone, chatID)
}

func (p *openWAProvider) resolveLIDPhone(ctx context.Context, lidJID, gatewaySession string) string {
	lidJID = strings.TrimSpace(lidJID)
	if lidJID == "" {
		return ""
	}
	cacheKey := "wa:lid_phone:" + strings.ToLower(lidJID)
	if p.store != nil {
		if b, ok, err := p.store.Get(ctx, cacheKey); err == nil && ok {
			if phone := security.NormalizePhone(string(b)); phone != "" {
				return phone
			}
		}
	}
	if strings.TrimSpace(p.cfg.APIBaseURL) == "" {
		return ""
	}

	sessionID := resolveWASessionID(p.cfg.SessionID, gatewaySession)
	base := strings.TrimRight(p.cfg.APIBaseURL, "/")
	var targetURL string
	if strings.HasSuffix(base, "/api") {
		targetURL = base + "/sessions/" + url.PathEscape(sessionID) + "/contacts/" + url.PathEscape(lidJID) + "/phone"
	} else {
		targetURL = base + "/api/sessions/" + url.PathEscape(sessionID) + "/contacts/" + url.PathEscape(lidJID) + "/phone"
	}

	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return ""
	}
	if p.cfg.APIToken != "" {
		req.Header.Set("X-API-Key", p.cfg.APIToken)
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		if p.logger != nil {
			p.logger.Warn("openwa_lid_resolve_failed", "lid", lidJID, "error", err)
		}
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ""
	}

	var out struct {
		Phone string `json:"phone"`
	}
	if body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<10)); readErr == nil {
		if json.Unmarshal(body, &out) == nil {
			if normalized := security.NormalizePhone(out.Phone); normalized != "" {
				if p.store != nil {
					_ = p.store.Set(ctx, cacheKey, []byte(normalized), lidPhoneCacheTTL)
				}
				return normalized
			}
		}
	}
	return ""
}

func verifyOpenWASignature(rawBody []byte, sigHeader, secret string) bool {
	sig := strings.TrimSpace(sigHeader)
	if len(sig) > 7 && strings.EqualFold(sig[:7], "sha256=") {
		sig = sig[7:]
	}
	decoded, err := hex.DecodeString(strings.TrimSpace(sig))
	if err != nil || len(decoded) == 0 {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(rawBody)
	return hmac.Equal(decoded, mac.Sum(nil))
}

func parseOpenWAWebhook(raw []byte) (waIncoming, bool) {
	var openwa struct {
		Event          string `json:"event"`
		SessionID      string `json:"sessionId"`
		IdempotencyKey string `json:"idempotencyKey"`
		DeliveryID     string `json:"deliveryId"`
		Data           struct {
			ID          string `json:"id"`
			ChatID      string `json:"chatId"`
			From        string `json:"from"`
			To          string `json:"to"`
			SenderPhone string `json:"senderPhone"`
			FromMe      bool   `json:"fromMe"`
			Body        string `json:"body"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &openwa); err != nil || openwa.Event == "" {
		return waIncoming{}, false
	}

	isOpenWAEnvelope := openwa.DeliveryID != "" ||
		openwa.IdempotencyKey != "" ||
		openwa.SessionID != "" ||
		openwa.Data.ChatID != "" ||
		openwa.Data.From != "" ||
		openwa.Data.To != "" ||
		openwa.Data.Body != "" ||
		openwa.Event == "message.received" ||
		openwa.Event == "message.sent" ||
		strings.HasPrefix(openwa.Event, "session.") ||
		strings.HasPrefix(openwa.Event, "call.")
	if !isOpenWAEnvelope {
		return waIncoming{}, false
	}
	if openwa.Event != "message.received" && openwa.Event != "message.sent" {
		return waIncoming{}, true
	}
	if isIgnoredWAJID(openwa.Data.ChatID) || isIgnoredWAJID(openwa.Data.From) || isIgnoredWAJID(openwa.Data.To) {
		return waIncoming{}, true
	}

	fromMe := openwa.Data.FromMe || openwa.Event == "message.sent"
	rawPhone := strings.TrimSpace(openwa.Data.From)
	if fromMe {
		rawPhone = strings.TrimSpace(openwa.Data.To)
	}
	if rawPhone == "" {
		rawPhone = strings.TrimSpace(openwa.Data.ChatID)
	}
	body := strings.TrimSpace(openwa.Data.Body)
	if rawPhone == "" || body == "" {
		return waIncoming{}, true
	}

	gwSession := strings.TrimSpace(openwa.SessionID)
	if gwSession == "" && strings.HasPrefix(openwa.IdempotencyKey, "msg_") {
		parts := strings.SplitN(openwa.IdempotencyKey, "_", 4)
		if len(parts) >= 2 {
			gwSession = strings.TrimSpace(parts[1])
		}
	}

	replyChatID := rawPhone
	if !strings.Contains(replyChatID, "@") && strings.Contains(openwa.Data.ChatID, "@") {
		replyChatID = strings.TrimSpace(openwa.Data.ChatID)
	}
	return waIncoming{
		Phone:          stripWAJID(rawPhone),
		SenderPhone:    strings.TrimSpace(openwa.Data.SenderPhone),
		ReplyChatID:    replyChatID,
		Message:        body,
		GatewaySession: gwSession,
		MessageID:      strings.TrimSpace(openwa.Data.ID),
		FromMe:         fromMe,
	}, true
}
