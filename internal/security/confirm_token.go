package security

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/amrylil/mcp-omni-gateway/internal/store"
)

const confirmKeyPrefix = "confirm:"

var (
	ErrConfirmTokenInvalid  = errors.New("confirmation token is invalid or expired")
	ErrConfirmTokenMismatch = errors.New("confirmation token does not match sender, tool, or parameters")
)

// ConfirmationRecord is stored under confirm:<token> with a short TTL.
type ConfirmationRecord struct {
	SenderPhone string    `json:"sender_phone"`
	ToolName    string    `json:"tool_name"`
	PayloadHash string    `json:"payload_hash"`
	CreatedAt   time.Time `json:"created_at"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// ConfirmationManager creates and verifies single-use two-step confirmation tokens.
type ConfirmationManager struct {
	store store.Store
	ttl   time.Duration
}

// NewConfirmationManager initializes a ConfirmationManager with the configured TTL.
func NewConfirmationManager(st store.Store, ttl time.Duration) *ConfirmationManager {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return &ConfirmationManager{
		store: st,
		ttl:   ttl,
	}
}

// CreateToken generates a high-entropy token locked to senderPhone, toolName, and canonical payload hash.
func (m *ConfirmationManager) CreateToken(ctx context.Context, senderPhone, toolName string, payload any) (string, time.Time, error) {
	if senderPhone == "" {
		return "", time.Time{}, errors.New("sender phone is required to issue a confirmation token")
	}
	hash, err := hashPayload(payload)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to compute payload hash: %w", err)
	}

	tokenBytes := make([]byte, 16)
	if _, err := rand.Read(tokenBytes); err != nil {
		return "", time.Time{}, fmt.Errorf("failed to generate random token: %w", err)
	}
	token := hex.EncodeToString(tokenBytes)

	now := time.Now()
	expiresAt := now.Add(m.ttl)
	rec := ConfirmationRecord{
		SenderPhone: senderPhone,
		ToolName:    toolName,
		PayloadHash: hash,
		CreatedAt:   now,
		ExpiresAt:   expiresAt,
	}

	raw, err := json.Marshal(rec)
	if err != nil {
		return "", time.Time{}, err
	}
	if err := m.store.Set(ctx, confirmKeyPrefix+token, raw, m.ttl); err != nil {
		return "", time.Time{}, fmt.Errorf("failed to persist confirmation token: %w", err)
	}
	return token, expiresAt, nil
}

// VerifyAndConsume atomically consumes the token and verifies senderPhone, toolName, and payload hash.
func (m *ConfirmationManager) VerifyAndConsume(ctx context.Context, token, senderPhone, toolName string, payload any) error {
	if token == "" {
		return ErrConfirmTokenInvalid
	}

	raw, found, err := m.store.GetAndDelete(ctx, confirmKeyPrefix+token)
	if err != nil {
		return fmt.Errorf("failed to verify confirmation token: %w", err)
	}
	if !found {
		return ErrConfirmTokenInvalid
	}

	var rec ConfirmationRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return ErrConfirmTokenInvalid
	}
	if time.Now().After(rec.ExpiresAt) {
		return ErrConfirmTokenInvalid
	}

	hash, err := hashPayload(payload)
	if err != nil {
		return fmt.Errorf("failed to compute payload hash: %w", err)
	}

	if rec.SenderPhone != senderPhone || rec.ToolName != toolName || rec.PayloadHash != hash {
		return ErrConfirmTokenMismatch
	}
	return nil
}

// hashPayload produces a canonical SHA-256 hex digest of a JSON-serializable payload.
// encoding/json sorts struct fields and map keys deterministically.
func hashPayload(payload any) (string, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}
