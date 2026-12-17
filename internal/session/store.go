package session

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/amrylil/mcp-omni-gateway/internal/store"
)

const sessionKeyPrefix = "session:"

// Turn represents a single persisted conversational message.
type Turn struct {
	Role      string    `json:"role"` // "user" or "assistant"
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"created_at"`
}

// Manager manages sliding-window chat history backed by store.Store (Memory or Redis).
type Manager struct {
	store        store.Store
	historyLimit int
	ttl          time.Duration
}

// NewManager creates a session Manager.
func NewManager(st store.Store, historyLimit int, ttl time.Duration) *Manager {
	if historyLimit <= 0 {
		historyLimit = 20
	}
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	return &Manager{
		store:        st,
		historyLimit: historyLimit,
		ttl:          ttl,
	}
}

// GetHistory retrieves stored turns for a sessionID.
func (m *Manager) GetHistory(ctx context.Context, sessionID string) ([]Turn, error) {
	if m.store == nil || sessionID == "" {
		return nil, nil
	}
	raw, found, err := m.store.Get(ctx, sessionKeyPrefix+sessionID)
	if err != nil || !found {
		return nil, err
	}
	var turns []Turn
	if err := json.Unmarshal(raw, &turns); err != nil {
		return nil, fmt.Errorf("failed to decode session history: %w", err)
	}
	return turns, nil
}

// Append stores new turns and trims the session history to historyLimit.
func (m *Manager) Append(ctx context.Context, sessionID string, newTurns ...Turn) error {
	if m.store == nil || sessionID == "" || len(newTurns) == 0 {
		return nil
	}
	history, err := m.GetHistory(ctx, sessionID)
	if err != nil {
		history = nil
	}
	history = append(history, newTurns...)
	if len(history) > m.historyLimit {
		history = history[len(history)-m.historyLimit:]
	}
	raw, err := json.Marshal(history)
	if err != nil {
		return err
	}
	return m.store.Set(ctx, sessionKeyPrefix+sessionID, raw, m.ttl)
}

// Clear deletes all stored history for a sessionID.
func (m *Manager) Clear(ctx context.Context, sessionID string) error {
	if m.store == nil || sessionID == "" {
		return nil
	}
	return m.store.Delete(ctx, sessionKeyPrefix+sessionID)
}
