package security

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Role represents the access level of a sender.
type Role string

const (
	RolePublic Role = "public"
	RoleMember Role = "member"
	RoleAdmin  Role = "admin"
)

// ErrForbidden is returned when a sender lacks permission to execute a tool.
var ErrForbidden = errors.New("access denied")

// Actor holds normalized caller identity extracted per HTTP request.
type Actor struct {
	Phone     string
	RawPhone  string
	Role      Role
	RequestID string
}

type actorContextKey struct{}

// WithActor attaches Actor identity to a context.
func WithActor(ctx context.Context, actor Actor) context.Context {
	return context.WithValue(ctx, actorContextKey{}, actor)
}

// ActorFromContext retrieves Actor identity from context.
func ActorFromContext(ctx context.Context) (Actor, bool) {
	actor, ok := ctx.Value(actorContextKey{}).(Actor)
	return actor, ok
}

// NormalizePhone strips WhatsApp JID suffixes and non-digit characters into canonical E.164 digits
// without leading '+' (with convenience handling for local 08xx numbers -> 628xx).
func NormalizePhone(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if idx := strings.Index(s, "@"); idx != -1 {
		s = s[:idx]
	}
	if idx := strings.Index(s, ":"); idx != -1 {
		s = s[:idx]
	}

	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	digits := b.String()
	if digits == "" {
		return ""
	}
	if strings.HasPrefix(digits, "0") {
		return "62" + digits[1:]
	}
	if strings.HasPrefix(digits, "8") {
		return "62" + digits
	}
	return digits
}

// RoleGuard resolves sender roles from configured whitelists and enforces per-tool authorization.
type RoleGuard struct {
	admins  map[string]struct{}
	members map[string]struct{}
}

// NewRoleGuard builds a RoleGuard from admin and member phone whitelists.
func NewRoleGuard(adminPhones, memberPhones []string) *RoleGuard {
	g := &RoleGuard{
		admins:  make(map[string]struct{}, len(adminPhones)),
		members: make(map[string]struct{}, len(memberPhones)),
	}
	for _, raw := range adminPhones {
		if p := NormalizePhone(raw); p != "" {
			g.admins[p] = struct{}{}
		}
	}
	for _, raw := range memberPhones {
		if p := NormalizePhone(raw); p != "" {
			g.members[p] = struct{}{}
		}
	}
	return g
}

// ResolveRole determines the highest role assigned to a normalized phone number.
func (g *RoleGuard) ResolveRole(normalizedPhone string) Role {
	if normalizedPhone == "" {
		return RolePublic
	}
	if _, ok := g.admins[normalizedPhone]; ok {
		return RoleAdmin
	}
	if _, ok := g.members[normalizedPhone]; ok {
		return RoleMember
	}
	return RolePublic
}

// Authorize checks whether the Actor in ctx holds one of the allowed roles.
func (g *RoleGuard) Authorize(ctx context.Context, toolName string, allowed ...Role) error {
	actor, ok := ActorFromContext(ctx)
	if !ok {
		return fmt.Errorf("%w: sender identity not found for tool %s", ErrForbidden, toolName)
	}
	for _, r := range allowed {
		if actor.Role == r {
			return nil
		}
	}
	return fmt.Errorf("%w: tool %s requires an elevated role (current role: %s)", ErrForbidden, toolName, actor.Role)
}
