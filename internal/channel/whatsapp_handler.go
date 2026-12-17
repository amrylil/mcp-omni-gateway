package channel

import (
	"context"
	"crypto/subtle"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/amrylil/mcp-omni-gateway/internal/agent"
	"github.com/amrylil/mcp-omni-gateway/internal/config"
	"github.com/amrylil/mcp-omni-gateway/internal/middleware"
	"github.com/amrylil/mcp-omni-gateway/internal/security"
	"github.com/amrylil/mcp-omni-gateway/internal/store"
)

// WhatsAppHandler receives WhatsApp webhooks, enforces signature verification,
// coordinates human handover, and dispatches text & media replies via WhatsAppProvider.
type WhatsAppHandler struct {
	orchestrator *agent.Orchestrator
	provider     WhatsAppProvider
	handover     *waHandoverManager
	cfg          config.WhatsAppConfig
	logger       *slog.Logger
}

// NewWhatsAppHandler constructs a WhatsAppHandler using the configured WhatsAppProvider adapter.
func NewWhatsAppHandler(orch *agent.Orchestrator, st store.Store, cfg config.WhatsAppConfig, httpClient *http.Client, logger *slog.Logger) *WhatsAppHandler {
	return &WhatsAppHandler{
		orchestrator: orch,
		provider:     newWhatsAppProvider(cfg, st, httpClient, logger),
		handover:     newWAHandoverManager(st, cfg.HandoverTTL, cfg.AdminNotifyPhone),
		cfg:          cfg,
		logger:       logger,
	}
}

// WithRoleGuard attaches a RoleGuard so whitelisted admin phones can issue remote handover commands.
func (h *WhatsAppHandler) WithRoleGuard(guard *security.RoleGuard) *WhatsAppHandler {
	if h == nil {
		return nil
	}
	h.handover.SetRoleGuard(guard)
	return h
}

// Verify handles GET /webhook/whatsapp challenge verification (Meta Cloud API).
func (h *WhatsAppHandler) Verify(w http.ResponseWriter, r *http.Request) {
	mode := r.URL.Query().Get("hub.mode")
	token := r.URL.Query().Get("hub.verify_token")
	challenge := r.URL.Query().Get("hub.challenge")

	if mode == "subscribe" && h.cfg.VerifyToken != "" && subtle.ConstantTimeCompare([]byte(token), []byte(h.cfg.VerifyToken)) == 1 {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(challenge))
		return
	}
	w.WriteHeader(http.StatusForbidden)
}

// Webhook handles POST /webhook/whatsapp for OpenWA, WAHA, Meta Cloud API, and generic gateways.
func (h *WhatsAppHandler) Webhook(w http.ResponseWriter, r *http.Request) {
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeChannelJSON(w, http.StatusBadRequest, map[string]any{"status": "error", "message": "failed to read webhook body"})
		return
	}

	if h.cfg.WebhookSecret != "" && !h.provider.VerifySignature(r, rawBody, h.cfg.WebhookSecret) {
		msg := "invalid webhook secret"
		if strings.TrimSpace(r.Header.Get("X-OpenWA-Signature")) != "" {
			msg = "invalid OpenWA signature"
		}
		writeChannelJSON(w, http.StatusUnauthorized, map[string]any{"status": "error", "message": msg})
		return
	}

	in := parseWebhookWithFallback(h.provider, rawBody)
	normalizedPhone := h.provider.ResolvePhone(r.Context(), in)
	replyChatID := strings.TrimSpace(in.ReplyChatID)
	msg := strings.TrimSpace(in.Message)
	if normalizedPhone == "" || msg == "" {
		writeChannelJSON(w, http.StatusOK, map[string]any{"status": "ignored"})
		return
	}

	if in.FromMe {
		h.handleFromMe(w, r, normalizedPhone, in.MessageID, msg)
		return
	}

	if handled := h.handleCustomerCommands(w, r, normalizedPhone, replyChatID, in.GatewaySession, msg); handled {
		return
	}

	if h.handover.IsActive(r.Context(), normalizedPhone) {
		writeChannelJSON(w, http.StatusOK, map[string]any{
			"status": "handover_active",
			"phone":  normalizedPhone,
		})
		return
	}

	sessionID := strings.TrimSpace(in.SessionID)
	if sessionID == "" {
		sessionID = "wa-" + normalizedPhone
	}
	reqID := middleware.RequestIDFromContext(r.Context())

	makeStatusHook := func(runCtx context.Context, gwSess string) func(agent.Event) {
		if h.cfg.APIBaseURL == "" {
			return nil
		}
		return func(evt agent.Event) {
			if evt.Type == agent.EventStatus && evt.NotifyUser && strings.TrimSpace(evt.Message) != "" {
				h.sendReply(runCtx, replyChatID, normalizedPhone, evt.Message, gwSess)
			}
		}
	}

	if !h.cfg.SyncReply && h.cfg.APIBaseURL != "" {
		gwSession := in.GatewaySession
		go func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), h.cfg.Timeout+60*time.Second)
			defer cancel()
			res, runErr := h.orchestrator.Run(bgCtx, agent.RunInput{
				SessionID:   sessionID,
				SenderPhone: normalizedPhone,
				Channel:     "whatsapp",
				Message:     msg,
				RequestID:   reqID,
				OnStatus:    makeStatusHook(bgCtx, gwSession),
			}, nil)
			if runErr != nil {
				if h.logger != nil {
					h.logger.Error("whatsapp_async_run_failed", "phone", normalizedPhone, "error", runErr)
				}
				return
			}
			h.sendReply(bgCtx, replyChatID, normalizedPhone, res.Reply, gwSession)
			h.sendReplyMedia(bgCtx, replyChatID, normalizedPhone, res.Media, gwSession)
		}()
		writeChannelJSON(w, http.StatusOK, map[string]any{"status": "accepted"})
		return
	}

	res, runErr := h.orchestrator.Run(r.Context(), agent.RunInput{
		SessionID:   sessionID,
		SenderPhone: normalizedPhone,
		Channel:     "whatsapp",
		Message:     msg,
		RequestID:   reqID,
		OnStatus:    makeStatusHook(r.Context(), in.GatewaySession),
	}, nil)
	if runErr != nil {
		writeChannelJSON(w, http.StatusBadGateway, map[string]any{"status": "error", "message": runErr.Error()})
		return
	}

	if h.cfg.APIBaseURL != "" {
		h.sendReply(r.Context(), replyChatID, normalizedPhone, res.Reply, in.GatewaySession)
		h.sendReplyMedia(r.Context(), replyChatID, normalizedPhone, res.Media, in.GatewaySession)
	}

	respBody := map[string]any{
		"status":     "success",
		"phone":      normalizedPhone,
		"session_id": res.SessionID,
		"reply":      res.Reply,
		"tools_used": res.ToolsUsed,
	}
	if len(res.Media) > 0 {
		respBody["media"] = res.Media
	}
	writeChannelJSON(w, http.StatusOK, respBody)
}

func (h *WhatsAppHandler) handleFromMe(w http.ResponseWriter, r *http.Request, normalizedPhone, msgID, msg string) {
	if h.handover.IsBotEcho(r.Context(), normalizedPhone, msgID, msg) {
		writeChannelJSON(w, http.StatusOK, map[string]any{"status": "bot_echo_ignored"})
		return
	}
	if isResumeBotCommand(msg) {
		h.handover.Clear(r.Context(), normalizedPhone)
		writeChannelJSON(w, http.StatusOK, map[string]any{
			"status": "handover_resumed",
			"phone":  normalizedPhone,
		})
		return
	}
	h.handover.Activate(r.Context(), normalizedPhone)
	writeChannelJSON(w, http.StatusOK, map[string]any{
		"status": "handover_activated",
		"phone":  normalizedPhone,
	})
}

func (h *WhatsAppHandler) handleCustomerCommands(w http.ResponseWriter, r *http.Request, normalizedPhone, replyChatID, gatewaySession, msg string) bool {
	if action, targetPhone, ok := parseAdminTargetCommand(msg); ok {
		if !h.handover.IsAdminSender(normalizedPhone) {
			reply := "Sorry, this command is restricted to administrators."
			if h.cfg.APIBaseURL != "" {
				h.sendReply(r.Context(), replyChatID, normalizedPhone, reply, gatewaySession)
			}
			writeChannelJSON(w, http.StatusOK, map[string]any{
				"status": "forbidden",
				"phone":  normalizedPhone,
				"reply":  reply,
			})
			return true
		}
		if action == "pause" {
			h.handover.Activate(r.Context(), targetPhone)
			reply := fmt.Sprintf("AI replies for +%s paused for %d minutes. You can reply directly using the agent number, then send `/bot %s` here when done.", targetPhone, int(h.handover.TTL().Minutes()), targetPhone)
			if h.cfg.APIBaseURL != "" {
				h.sendReply(r.Context(), replyChatID, normalizedPhone, reply, gatewaySession)
			}
			writeChannelJSON(w, http.StatusOK, map[string]any{
				"status":       "admin_handover_paused",
				"admin_phone":  normalizedPhone,
				"target_phone": targetPhone,
				"reply":        reply,
			})
			return true
		}
		h.handover.Clear(r.Context(), targetPhone)
		reply := fmt.Sprintf("AI replies for +%s have been resumed.", targetPhone)
		if h.cfg.APIBaseURL != "" {
			h.sendReply(r.Context(), replyChatID, normalizedPhone, reply, gatewaySession)
		}
		writeChannelJSON(w, http.StatusOK, map[string]any{
			"status":       "admin_handover_resumed",
			"admin_phone":  normalizedPhone,
			"target_phone": targetPhone,
			"reply":        reply,
		})
		return true
	}

	if isResumeBotCommand(msg) {
		h.handover.Clear(r.Context(), normalizedPhone)
		reply := "The AI Assistant is active again. How can I help you today?"
		if h.cfg.APIBaseURL != "" {
			h.sendReply(r.Context(), replyChatID, normalizedPhone, reply, gatewaySession)
		}
		writeChannelJSON(w, http.StatusOK, map[string]any{
			"status": "handover_resumed",
			"phone":  normalizedPhone,
			"reply":  reply,
		})
		return true
	}

	if isRequestAdminCommand(msg) {
		h.handover.Activate(r.Context(), normalizedPhone)
		reply := "Got it — forwarding your conversation to a human support agent. Please wait for our reply. (Send /bot at any time to return to the AI Assistant.)"
		if h.cfg.APIBaseURL != "" {
			h.sendReply(r.Context(), replyChatID, normalizedPhone, reply, gatewaySession)
			if adminPhone := h.handover.AdminNotifyPhone(); adminPhone != "" && adminPhone != normalizedPhone {
				ttlMinutes := int(h.handover.TTL().Minutes())
				notify := fmt.Sprintf("Human support request from +%s:\n\"%s\"\n\nAI is paused for %d minutes. Reply to +%s using the agent number, then send `/bot %s` here when finished.", normalizedPhone, msg, ttlMinutes, normalizedPhone, normalizedPhone)
				h.sendReply(r.Context(), "", adminPhone, notify, gatewaySession)
			}
		}
		writeChannelJSON(w, http.StatusOK, map[string]any{
			"status": "handover_requested",
			"phone":  normalizedPhone,
			"reply":  reply,
		})
		return true
	}

	return false
}

func (h *WhatsAppHandler) sendReply(ctx context.Context, replyChatID, phone, reply, gatewaySession string) {
	h.handover.RecordBotEcho(ctx, replyChatID, phone, reply)

	reqCtx, cancel := context.WithTimeout(ctx, h.cfg.Timeout)
	defer cancel()

	sentID, err := h.provider.SendText(reqCtx, waOutboundRequest{
		Phone:          phone,
		ReplyChatID:    replyChatID,
		Text:           reply,
		GatewaySession: gatewaySession,
	})
	if err == nil && sentID != "" {
		h.handover.RecordBotMsgID(ctx, sentID)
	}
}

func (h *WhatsAppHandler) sendReplyMedia(ctx context.Context, replyChatID, phone string, media []agent.MediaAttachment, gatewaySession string) {
	for _, m := range media {
		if m.Type != "image" || m.DataBase64 == "" {
			continue
		}
		h.handover.RecordBotEcho(ctx, replyChatID, phone, m.Caption)

		reqCtx, cancel := context.WithTimeout(ctx, h.cfg.Timeout)
		sentID, err := h.provider.SendImage(reqCtx, waOutboundImageRequest{
			Phone:          phone,
			ReplyChatID:    replyChatID,
			Base64:         m.DataBase64,
			MimeType:       m.MimeType,
			Filename:       m.Filename,
			Caption:        m.Caption,
			GatewaySession: gatewaySession,
		})
		cancel()
		if err == nil && sentID != "" {
			h.handover.RecordBotMsgID(ctx, sentID)
		}
	}
}
