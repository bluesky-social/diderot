package ask

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/bluesky-social/diderot/internal/authorization"
)

// IsModerationLookupTool recognizes the canonical name and namespaced forms
// exposed by MCP proxies. All forms use the same authorization grant.
func IsModerationLookupTool(name string) bool {
	const canonical = authorization.ModerationLookupToolName
	return name == canonical || strings.HasSuffix(name, "_"+canonical)
}

type moderationAccessKey struct{}
type moderationTurnKey struct{}

// WithModerationAccess is set by the authenticated personal HTTP entry point.
func WithModerationAccess(ctx context.Context) context.Context {
	return context.WithValue(ctx, moderationAccessKey{}, true)
}

func hasModerationAccess(ctx context.Context) bool {
	allowed, _ := ctx.Value(moderationAccessKey{}).(bool)
	return allowed
}

type moderationTurn struct {
	protected atomic.Bool
	mark      func(context.Context) error
}

func moderationTurnFromContext(ctx context.Context) *moderationTurn {
	state, _ := ctx.Value(moderationTurnKey{}).(*moderationTurn)
	return state
}

// protectModerationCall runs after the audience check and before the MCP request.
func protectModerationCall(ctx context.Context, name string) error {
	if !IsModerationLookupTool(name) {
		return nil
	}
	state := moderationTurnFromContext(ctx)
	if state.protected.Load() {
		return nil
	}
	if err := state.mark(ctx); err != nil {
		return fmt.Errorf("%w: could not protect the moderation conversation", ErrToolInvariant)
	}
	state.protected.Store(true)
	return nil
}
