package channel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/amrylil/mcp-omni-gateway/internal/security"
	"github.com/amrylil/mcp-omni-gateway/internal/store"
)

const (
	defaultHandoverTTL = 60 * time.Minute
	botEchoTTL         = 30 * time.Second
	botMsgIDTTL        = 60 * time.Second
)

// waHandoverManager manages human-in-the-loop handover state (pause/resume AI) and bot anti-echo markers.
type waHandoverManager struct {
	store            store.Store
	ttl              time.Duration
	adminNotifyPhone string
	roleGuard        *security.RoleGuard
}

func newWAHandoverManager(st store.Store, ttl time.Duration, adminNotifyPhone string) *waHandoverManager {
	if ttl <= 0 {
		ttl = defaultHandoverTTL
	}
	return &waHandoverManager{
		store:            st,
		ttl:              ttl,
		adminNotifyPhone: strings.TrimSpace(adminNotifyPhone),
	}
}

func (m *waHandoverManager) SetRoleGuard(guard *security.RoleGuard) {
	if m != nil {
		m.roleGuard = guard
	}
}

func (m *waHandoverManager) TTL() time.Duration {
	if m == nil || m.ttl <= 0 {
		return defaultHandoverTTL
	}
	return m.ttl
}

func (m *waHandoverManager) AdminNotifyPhone() string {
	if m == nil {
		return ""
	}
	return security.NormalizePhone(m.adminNotifyPhone)
}

func (m *waHandoverManager) Activate(ctx context.Context, phone string) {
	if m == nil || m.store == nil || phone == "" {
		return
	}
	_ = m.store.Set(ctx, handoverKey(phone), []byte("1"), m.TTL())
}

func (m *waHandoverManager) Clear(ctx context.Context, phone string) {
	if m == nil || m.store == nil || phone == "" {
		return
	}
	_ = m.store.Delete(ctx, handoverKey(phone))
}

func (m *waHandoverManager) IsActive(ctx context.Context, phone string) bool {
	if m == nil || m.store == nil || phone == "" {
		return false
	}
	_, ok, err := m.store.Get(ctx, handoverKey(phone))
	return err == nil && ok
}

func (m *waHandoverManager) RecordBotEcho(ctx context.Context, replyChatID, phone, text string) {
	if m == nil || m.store == nil || strings.TrimSpace(text) == "" {
		return
	}
	if phone != "" {
		_ = m.store.Set(ctx, botEchoKey(phone, text), []byte("1"), botEchoTTL)
	}
	if strings.HasSuffix(strings.ToLower(strings.TrimSpace(replyChatID)), "@lid") {
		if lidRaw := security.NormalizePhone(stripWAJID(replyChatID)); lidRaw != "" && lidRaw != phone {
			_ = m.store.Set(ctx, botEchoKey(lidRaw, text), []byte("1"), botEchoTTL)
		}
	}
}

func (m *waHandoverManager) RecordBotMsgID(ctx context.Context, msgID string) {
	if m == nil || m.store == nil || strings.TrimSpace(msgID) == "" {
		return
	}
	_ = m.store.Set(ctx, botMsgIDKey(strings.TrimSpace(msgID)), []byte("1"), botMsgIDTTL)
}

func (m *waHandoverManager) IsBotEcho(ctx context.Context, phone, msgID, text string) bool {
	if m == nil || m.store == nil {
		return false
	}
	if strings.TrimSpace(msgID) != "" {
		if _, ok, err := m.store.GetAndDelete(ctx, botMsgIDKey(strings.TrimSpace(msgID))); err == nil && ok {
			return true
		}
	}
	if phone != "" && strings.TrimSpace(text) != "" {
		if _, ok, err := m.store.GetAndDelete(ctx, botEchoKey(phone, text)); err == nil && ok {
			return true
		}
	}
	return false
}

func (m *waHandoverManager) IsAdminSender(normalizedPhone string) bool {
	if m == nil || normalizedPhone == "" {
		return false
	}
	if admin := m.AdminNotifyPhone(); admin != "" && admin == normalizedPhone {
		return true
	}
	return m.roleGuard != nil && m.roleGuard.ResolveRole(normalizedPhone) == security.RoleAdmin
}

func handoverKey(phone string) string {
	return "wa:handover:" + phone
}

func botMsgIDKey(msgID string) string {
	return "wa:bot_msgid:" + msgID
}

func botEchoKey(phone, text string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(text)))
	return "wa:bot_echo:" + phone + ":" + hex.EncodeToString(sum[:8])
}

func isResumeBotCommand(msg string) bool {
	switch strings.ToLower(strings.TrimSpace(msg)) {
	case "/bot", "#bot", "/ai", "/resume":
		return true
	default:
		return false
	}
}

func isRequestAdminCommand(msg string) bool {
	switch strings.ToLower(strings.TrimSpace(msg)) {
	case "talk to human", "talk to agent", "contact admin", "contact support", "human support", "/human", "/admin", "#admin":
		return true
	default:
		return false
	}
}

func parseAdminTargetCommand(msg string) (action, targetPhone string, ok bool) {
	fields := strings.Fields(strings.TrimSpace(msg))
	if len(fields) < 2 {
		return "", "", false
	}
	switch strings.ToLower(fields[0]) {
	case "/pause", "#pause", "/join", "#join":
		action = "pause"
	case "/bot", "#bot", "/resume", "#resume":
		action = "resume"
	default:
		return "", "", false
	}
	targetPhone = security.NormalizePhone(strings.Join(fields[1:], ""))
	if targetPhone == "" {
		return "", "", false
	}
	return action, targetPhone, true
}
