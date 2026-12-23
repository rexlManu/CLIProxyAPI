package auth

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const keyRulesModel = "key-rules-model"

type keyRulesExecutor struct {
	mu   sync.Mutex
	used map[string]int
	fail map[string]int
}

func (e *keyRulesExecutor) Identifier() string { return "claude" }

func (e *keyRulesExecutor) call(auth *Auth) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.used[auth.ID]++
	if status := e.fail[auth.ID]; status != 0 {
		return &Error{Code: "upstream", Message: "failed", HTTPStatus: status}
	}
	return nil
}

func (e *keyRulesExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte("{}")}, e.call(auth)
}

func (e *keyRulesExecutor) CountTokens(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte("{}")}, e.call(auth)
}

func (e *keyRulesExecutor) ExecuteStream(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	if err := e.call(auth); err != nil {
		return nil, err
	}
	chunks := make(chan cliproxyexecutor.StreamChunk, 1)
	chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {}\n\n")}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *keyRulesExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) { return auth, nil }

func (e *keyRulesExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not used")
}

func newKeyRulesManager(t *testing.T, selector Selector, authIDs ...string) (*Manager, *keyRulesExecutor) {
	t.Helper()
	manager := NewManager(nil, selector, nil)
	executor := &keyRulesExecutor{used: map[string]int{}, fail: map[string]int{}}
	manager.RegisterExecutor(executor)
	for _, id := range authIDs {
		registry.GetGlobalRegistry().RegisterClient(id, "claude", []*registry.ModelInfo{{ID: keyRulesModel}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		if _, err := manager.Register(context.Background(), &Auth{ID: id, Provider: "claude", Status: StatusActive}); err != nil {
			t.Fatal(err)
		}
	}
	return manager, executor
}

func setKeyPolicy(t *testing.T, apiKey string, policy keypolicy.Policy) {
	t.Helper()
	policy.ID = keypolicy.KeyID(apiKey)
	if err := keypolicy.Default().Put(policy); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = keypolicy.Default().Put(keypolicy.Policy{ID: policy.ID}) })
}

func observeUsage(manager *Manager, authID string, percent int, reset time.Time) {
	manager.ObserveQuotaHeaders(authID, http.Header{
		"Anthropic-Ratelimit-Unified-5h-Utilization": {strconv.FormatFloat(float64(percent)/100, 'f', 2, 64)},
		"Anthropic-Ratelimit-Unified-5h-Reset":       {strconv.FormatInt(reset.Unix(), 10)},
	}, time.Now())
}

func keyRulesSelectors() map[string]func() Selector {
	return map[string]func() Selector{
		"round-robin":    func() Selector { return &RoundRobinSelector{} },
		"fill-first":     func() Selector { return &FillFirstSelector{} },
		"weighted":       func() Selector { return &WeightedRoundRobinSelector{} },
		"earliest-reset": func() Selector { return &EarliestResetSelector{} },
		"affinity":       func() Selector { return NewSessionAffinitySelector(&EarliestResetSelector{}) },
	}
}

// A restricted key must never reach another account, whatever path selects it.
func TestRestrictedKeyNeverReachesOtherAccounts(t *testing.T) {
	const key = "restricted-key"
	for name, selector := range keyRulesSelectors() {
		t.Run(name, func(t *testing.T) {
			allowed, forbidden := "rules-"+name+"-z", "rules-"+name+"-a"
			manager, executor := newKeyRulesManager(t, selector(), forbidden, allowed)
			request := cliproxyexecutor.Request{Model: keyRulesModel, Payload: []byte("{}")}
			options := func(session string) cliproxyexecutor.Options {
				return cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {session}}, OriginalRequest: []byte("{}")}
			}
			// An unrestricted key binds the sessions first, so affinity has a forbidden target.
			for i := range 4 {
				if _, err := manager.Execute(context.Background(), []string{"claude"}, request, options(strconv.Itoa(i))); err != nil {
					t.Fatal(err)
				}
			}
			setKeyPolicy(t, key, keypolicy.Policy{Restrict: true, Accounts: map[string]keypolicy.Account{allowed: {}}})
			ctx := usage.WithAPIKey(context.Background(), key)
			executor.used = map[string]int{}

			for i := range 4 {
				opts := options(strconv.Itoa(i))
				if _, err := manager.Execute(ctx, []string{"claude"}, request, opts); err != nil {
					t.Fatalf("Execute: %v", err)
				}
				if _, err := manager.ExecuteCount(ctx, []string{"claude"}, request, opts); err != nil {
					t.Fatalf("ExecuteCount: %v", err)
				}
				stream, err := manager.ExecuteStream(ctx, []string{"claude"}, request, opts)
				if err != nil {
					t.Fatalf("ExecuteStream: %v", err)
				}
				for range stream.Chunks {
				}
				selected, err := manager.SelectAuth(ctx, "claude", keyRulesModel, opts)
				if err != nil || selected.ID != allowed {
					t.Fatalf("SelectAuth = %v, %v; want %s", selected, err, allowed)
				}
			}

			pinned := options("pinned")
			pinned.Metadata = map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: forbidden}
			_, err := manager.Execute(ctx, []string{"claude"}, request, pinned)
			var status interface{ StatusCode() int }
			if !errors.As(err, &status) || status.StatusCode() != http.StatusForbidden {
				t.Fatalf("pinned to a forbidden account = %v, want 403", err)
			}
			if manager.HasAlternativeTargetForModel(ctx, []string{"claude"}, keyRulesModel, options("alt"), allowed) {
				t.Fatal("the forbidden account counts as an alternative")
			}

			executor.fail[allowed] = http.StatusInternalServerError
			if _, err = manager.Execute(ctx, []string{"claude"}, request, options("failover")); err == nil {
				t.Fatal("failover left the allowed account")
			}
			if executor.used[forbidden] != 0 {
				t.Fatalf("forbidden account was used %d times", executor.used[forbidden])
			}
		})
	}
}

func TestReachedKeyLimitMovesToNextAccountThenReturns429(t *testing.T) {
	const key = "limited-key"
	limit := 80.0
	for name, selector := range keyRulesSelectors() {
		t.Run(name, func(t *testing.T) {
			first, second := "limit-"+name+"-a", "limit-"+name+"-b"
			manager, executor := newKeyRulesManager(t, selector(), first, second)
			perAccount := keypolicy.Account{Limits: keypolicy.Limits{Account5h: &limit}}
			setKeyPolicy(t, key, keypolicy.Policy{Accounts: map[string]keypolicy.Account{first: perAccount, second: perAccount}})
			ctx := usage.WithAPIKey(context.Background(), key)
			request := cliproxyexecutor.Request{Model: keyRulesModel, Payload: []byte("{}")}
			opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {"s"}}, OriginalRequest: []byte("{}")}
			reset := time.Now().Add(time.Hour)

			observeUsage(manager, first, 85, reset)
			observeUsage(manager, second, 10, reset)
			for range 3 {
				if _, err := manager.Execute(ctx, []string{"claude"}, request, opts); err != nil {
					t.Fatal(err)
				}
			}
			if executor.used[first] != 0 || executor.used[second] != 3 {
				t.Fatalf("used = %v, want only %s", executor.used, second)
			}

			observeUsage(manager, second, 80, reset)
			_, err := manager.Execute(ctx, []string{"claude"}, request, opts)
			var refused *keyPolicyError
			if !errors.As(err, &refused) || refused.StatusCode() != http.StatusTooManyRequests {
				t.Fatalf("err = %v, want key limit 429", err)
			}
			if seconds, _ := strconv.Atoi(refused.Headers().Get("Retry-After")); seconds < 3500 || seconds > 3600 {
				t.Fatalf("Retry-After = %d, want about one hour", seconds)
			}
			if _, err = manager.Execute(context.Background(), []string{"claude"}, request, opts); err != nil {
				t.Fatalf("a key without limits was refused: %v", err)
			}
		})
	}
}

func TestKeyWeightsSpreadNewSessions(t *testing.T) {
	const key = "weighted-key"
	three, one := 3, 1
	for name, selector := range keyRulesSelectors() {
		t.Run(name, func(t *testing.T) {
			heavy, light := "weight-"+name+"-a", "weight-"+name+"-b"
			manager, executor := newKeyRulesManager(t, selector(), heavy, light)
			setKeyPolicy(t, key, keypolicy.Policy{Accounts: map[string]keypolicy.Account{heavy: {Weight: &three}, light: {Weight: &one}}})
			ctx := usage.WithAPIKey(context.Background(), key)
			for i := range 8 {
				opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {"w" + strconv.Itoa(i)}}, OriginalRequest: []byte("{}")}
				if _, err := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: keyRulesModel, Payload: []byte("{}")}, opts); err != nil {
					t.Fatal(err)
				}
			}
			if executor.used[heavy] != 6 || executor.used[light] != 2 {
				t.Fatalf("used = %v, want 6 and 2", executor.used)
			}
		})
	}
}

// Open websockets and catalog discovery reach accounts without a selection.
func TestClientKeyAllowsFollowsPolicyChanges(t *testing.T) {
	const key = "live-key"
	ctx := usage.WithAPIKey(context.Background(), key)
	auth := &Auth{ID: "live-account", Provider: "codex"}
	if !ClientKeyAllows(ctx, auth) {
		t.Fatal("a key without policy was refused")
	}
	setKeyPolicy(t, key, keypolicy.Policy{Restrict: true})
	if ClientKeyAllows(ctx, auth) {
		t.Fatal("the removed account is still allowed")
	}
}

// External proxies belong to somebody else, so only an explicit permission opens them.
func TestExternalProxyNeedsExplicitPermission(t *testing.T) {
	zero := 0
	for name, selector := range keyRulesSelectors() {
		t.Run(name, func(t *testing.T) {
			own, external := "own-"+name, "external:"+name+":claude"
			listed := map[string]keypolicy.Account{keypolicy.ExternalAccount(name): {}}
			run := func(key string, policy *keypolicy.Policy, authIDs ...string) (map[string]int, error) {
				manager, executor := newKeyRulesManager(t, selector(), authIDs...)
				ctx := context.Background()
				if key != "" {
					ctx = usage.WithAPIKey(ctx, key)
				}
				if policy != nil {
					setKeyPolicy(t, key, *policy)
				}
				var err error
				for i := range 6 {
					opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {strconv.Itoa(i)}}, OriginalRequest: []byte("{}")}
					if _, errRun := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: keyRulesModel, Payload: []byte("{}")}, opts); errRun != nil {
						err = errRun
					}
				}
				return executor.used, err
			}
			for label, policy := range map[string]*keypolicy.Policy{
				"no policy": nil, "label only": {Label: "x"}, "own rules": {Accounts: map[string]keypolicy.Account{own: {Weight: &zero}}},
				"other protocol": {Accounts: map[string]keypolicy.Account{keypolicy.ExternalAccount(name) + ":codex": {}}},
				"other proxy":    {Accounts: map[string]keypolicy.Account{keypolicy.ExternalAccount(name + "2"): {}}},
			} {
				if used, err := run("closed-"+label, policy, external, own); err != nil || used[external] != 0 {
					t.Fatalf("%s: used = %v, err = %v; want only the own account", label, used, err)
				}
				if used, err := run("alone-"+label, policy, external); err == nil || used[external] != 0 {
					t.Fatalf("%s: used = %v, err = %v; want a refusal", label, used, err)
				}
			}
			if used, err := run("", nil, external); err == nil || used[external] != 0 {
				t.Fatalf("no client key: used = %v, err = %v; want a refusal", used, err)
			}
			if used, err := run("only", &keypolicy.Policy{Restrict: true, Accounts: listed}, external, own); err != nil || used[own] != 0 || used[external] != 6 {
				t.Fatalf("external only: used = %v, err = %v", used, err)
			}
			if used, err := run("claude-only", &keypolicy.Policy{Restrict: true, Accounts: map[string]keypolicy.Account{external: {}}}, external, own); err != nil || used[external] != 6 {
				t.Fatalf("one protocol: used = %v, err = %v", used, err)
			}
			backup := map[string]keypolicy.Account{keypolicy.ExternalAccount(name): {Weight: &zero}}
			if used, err := run("backup", &keypolicy.Policy{Accounts: backup}, external, own); err != nil || used[external] != 0 {
				t.Fatalf("backup was used first: %v, %v", used, err)
			}
		})
	}
}
