package auth

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// keyRules applies the policy of the requesting client key during one selection
// and remembers why accounts were refused. A nil value allows every own account.
type keyRules struct {
	access *keypolicy.Access
	mu     sync.Mutex
	block  *keypolicy.Block
}

func keyRulesFromContext(ctx context.Context) *keyRules {
	access := keypolicy.Default().For(usage.APIKeyFromContext(ctx))
	if access == nil {
		return nil
	}
	return &keyRules{access: access}
}

// ClientKeyAllows reports whether the client key in ctx may use auth right now.
// Code that reaches an account without a new selection must ask first.
func ClientKeyAllows(ctx context.Context, auth *Auth) bool {
	return auth != nil && keyRulesFromContext(ctx).allows(auth)
}

func (r *keyRules) allows(auth *Auth) bool {
	if r == nil {
		// External proxies need an explicit permission, so a key without rules has none.
		return !keypolicy.IsExternal(auth.ID)
	}
	block := r.access.Check(auth.ID, strings.ToLower(strings.TrimSpace(auth.Provider)))
	if block == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// A reached limit explains more than a forbidden account, and the earliest
	// reset tells the client when the key works again.
	if r.block == nil || (block.Limited && (!r.block.Limited || block.ResetAt.Before(r.block.ResetAt))) {
		r.block = block
	}
	return false
}

func (r *keyRules) blockedError() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.block == nil {
		return nil
	}
	return &keyPolicyError{block: *r.block}
}

// narrowByKeyWeight leaves the account chosen by the client key's weights. It
// returns auths unchanged when the key has no weights.
func narrowByKeyWeight(ctx context.Context, auths []*Auth) []*Auth {
	access := keypolicy.Default().For(usage.APIKeyFromContext(ctx))
	if access == nil || len(auths) < 2 {
		return auths
	}
	ids := make([]string, 0, len(auths))
	for _, auth := range auths {
		ids = append(ids, auth.ID)
	}
	picked, ok := access.PickWeighted(ids)
	if !ok {
		return auths
	}
	for _, auth := range auths {
		if auth.ID == picked {
			return []*Auth{auth}
		}
	}
	return auths
}

// keyPolicyError tells the client that its own key policy refused the request.
type keyPolicyError struct {
	block keypolicy.Block
}

func (e *keyPolicyError) Error() string {
	code := "api_key_not_allowed"
	kind := "permission_error"
	switch {
	case e.block.Unavailable:
		code, kind = "api_key_policy_unavailable", "api_error"
	case e.block.Limited:
		code, kind = "api_key_limit_reached", "rate_limit_error"
	}
	data, err := json.Marshal(map[string]any{"error": map[string]any{"type": kind, "code": code, "message": e.block.Message}})
	if err != nil {
		return code
	}
	return string(data)
}

// StatusCode maps a reached limit to 429 and a forbidden account to 403.
func (e *keyPolicyError) StatusCode() int {
	switch {
	case e.block.Unavailable:
		return http.StatusServiceUnavailable
	case e.block.Limited:
		return http.StatusTooManyRequests
	default:
		return http.StatusForbidden
	}
}

func (e *keyPolicyError) Headers() http.Header { return e.SafeResponseHeaders() }

func (e *keyPolicyError) SafeResponseHeaders() http.Header {
	headers := http.Header{"Content-Type": []string{"application/json"}}
	if wait := time.Until(e.block.ResetAt); e.block.Limited && wait > 0 {
		headers.Set("Retry-After", strconv.FormatInt(int64(math.Ceil(wait.Seconds())), 10))
	}
	return headers
}
