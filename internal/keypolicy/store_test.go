package keypolicy

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

type clock struct{ time.Time }

func newTestStore(t *testing.T) (*Store, *clock) {
	t.Helper()
	c := &clock{time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)}
	s := NewStore()
	s.now = func() time.Time { return c.Time }
	return s, c
}

func claude(used5h, used7d float64, reset5h, reset7d time.Time) map[string]string {
	return map[string]string{
		"Anthropic-Ratelimit-Unified-5h-Utilization": strconv.FormatFloat(used5h/100, 'f', -1, 64),
		"Anthropic-Ratelimit-Unified-5h-Reset":       strconv.FormatInt(reset5h.Unix(), 10),
		"Anthropic-Ratelimit-Unified-7d-Utilization": strconv.FormatFloat(used7d/100, 'f', -1, 64),
		"Anthropic-Ratelimit-Unified-7d-Reset":       strconv.FormatInt(reset7d.Unix(), 10),
	}
}

func spend(s *Store, key, auth string, output int64) {
	s.HandleUsage(context.Background(), usage.Record{APIKey: key, AuthID: auth, Model: "claude-opus-5-6", Detail: usage.Detail{
		TokenBreakdown: usage.NewIndependentTokenBreakdown(0, 0, 0, output, 0, output),
	}})
}

func ptr[T any](v T) *T { return &v }

func mustPut(t *testing.T, s *Store, p Policy) {
	t.Helper()
	if err := s.Put(p); err != nil {
		t.Fatal(err)
	}
}

func near(a, b float64) bool { return math.Abs(a-b) < 0.01 }

func TestRestrictedKeyOnlyUsesListedAccounts(t *testing.T) {
	s, _ := newTestStore(t)
	mustPut(t, s, Policy{ID: KeyID("k"), Restrict: true, Accounts: map[string]Account{"a": {}}})
	access := s.For("k")
	if access.Check("a", "claude") != nil {
		t.Fatal("listed account was refused")
	}
	if block := access.Check("b", "claude"); block == nil || block.Limited {
		t.Fatalf("unlisted account = %+v, want forbidden", block)
	}
	if s.For("other") != nil {
		t.Fatal("a key without policy got rules")
	}
}

func TestAccountAndGlobalLimits(t *testing.T) {
	s, c := newTestStore(t)
	short, long := c.Add(2*time.Hour), c.Add(48*time.Hour)
	s.Observe("a", "claude", claude(90, 20, short, long), c.Time)
	s.Observe("b", "claude", claude(60, 20, short, long), c.Time)
	s.Observe("x", "codex", map[string]string{
		"X-Codex-Primary-Used-Percent": "100", "X-Codex-Primary-Window-Minutes": "10080",
		"X-Codex-Primary-Reset-At": strconv.FormatInt(long.Unix(), 10),
	}, c.Time)

	mustPut(t, s, Policy{ID: KeyID("account"), Accounts: map[string]Account{"a": {Limits: Limits{Account5h: ptr(80.0)}}}})
	access := s.For("account")
	block := access.Check("a", "claude")
	if block == nil || !block.Limited || !block.ResetAt.Equal(short) {
		t.Fatalf("block = %+v, want limited until the 5-hour reset", block)
	}
	if access.Check("b", "claude") != nil {
		t.Fatal("a limit on one account blocked another")
	}

	// The average is 75%, and the full Codex account does not count for Claude.
	mustPut(t, s, Policy{ID: KeyID("below"), Limits: Limits{Account5h: ptr(80.0)}})
	if block := s.For("below").Check("a", "claude"); block != nil {
		t.Fatalf("average below the limit was blocked: %+v", block)
	}
	mustPut(t, s, Policy{ID: KeyID("reached"), Limits: Limits{Account5h: ptr(75.0)}})
	if s.For("reached").Check("b", "claude") == nil {
		t.Fatal("average at the limit was allowed")
	}

	c.Time = short
	if access.Check("a", "claude") != nil {
		t.Fatal("the limit still applies after the reset")
	}
}

func TestAverageIgnoresAccountsWithoutRecentReadings(t *testing.T) {
	s, c := newTestStore(t)
	reset := c.Add(4 * time.Hour)
	s.Observe("signed-out", "claude", claude(0, 0, reset, reset), c.Time)
	c.Time = c.Add(time.Hour)
	s.Observe("a", "claude", claude(90, 0, reset, reset), c.Time)
	mustPut(t, s, Policy{ID: KeyID("k"), Limits: Limits{Account5h: ptr(80.0)}})
	if s.For("k").Check("a", "claude") == nil {
		t.Fatal("a stale account lowered the average")
	}
}

func TestOwnShareFollowsTokenCost(t *testing.T) {
	s, c := newTestStore(t)
	short, long := c.Add(5*time.Hour), c.Add(7*24*time.Hour)
	s.Observe("a", "claude", claude(10, 5, short, long), c.Time)
	spend(s, "big", "a", 3000)
	spend(s, "small", "a", 1000)
	s.Observe("a", "claude", claude(50, 9, short, long), c.Time)
	// Without cost in between, somebody used the account outside the proxy.
	s.Observe("a", "claude", claude(60, 10, short, long), c.Time)

	own := func(key, window string) float64 {
		for _, standing := range s.Standings(KeyID(key)) {
			if standing.Window == window {
				return standing.Own
			}
		}
		return -1
	}
	if got := own("big", "5h"); !near(got, 30) {
		t.Fatalf("big 5h = %v, want 30", got)
	}
	if got := own("small", "weekly"); !near(got, 1) {
		t.Fatalf("small weekly = %v, want 1", got)
	}
	mustPut(t, s, Policy{ID: KeyID("big"), Limits: Limits{Own5h: ptr(30.0)}})
	if s.For("big").Check("a", "claude") == nil {
		t.Fatal("own limit was not enforced")
	}

	// Rounding differences between sources must not count twice.
	s.Observe("a", "claude", claude(59, 10, short, long), c.Time)
	s.Observe("a", "claude", claude(60, 10, short, long), c.Time)
	if got := own("big", "5h"); !near(got, 30) {
		t.Fatalf("big after noise = %v, want 30", got)
	}

	// Cost before the reset does not count for the next window.
	spend(s, "small", "a", 5000)
	c.Time = short.Add(time.Minute)
	spend(s, "big", "a", 1000)
	s.Observe("a", "claude", claude(8, 12, c.Add(5*time.Hour), long), c.Time)
	if big, small := own("big", "5h"), own("small", "5h"); !near(big, 8) || !near(small, 0) {
		t.Fatalf("after reset big = %v, small = %v; want 8 and 0", big, small)
	}
}

func TestCostBeforeResetIsDroppedWithoutNewRequests(t *testing.T) {
	s, c := newTestStore(t)
	short, long := c.Add(time.Hour), c.Add(48*time.Hour)
	s.Observe("a", "claude", claude(10, 5, short, long), c.Time)
	spend(s, "k", "a", 1000)
	c.Time = short.Add(time.Minute)
	s.Observe("a", "claude", claude(4, 5, c.Add(5*time.Hour), long), c.Time)
	if got := s.Standings(KeyID("k"))[0].Own; got != 0 {
		t.Fatalf("own = %v, want 0", got)
	}
}

func TestPickWeighted(t *testing.T) {
	s, _ := newTestStore(t)
	mustPut(t, s, Policy{ID: KeyID("k"), Accounts: map[string]Account{"a": {Weight: ptr(3)}, "backup": {Weight: ptr(0)}}})
	access := s.For("k")
	counts := map[string]int{}
	for range 40 {
		id, ok := access.PickWeighted([]string{"backup", "b", "a"})
		if !ok {
			t.Fatal("no weighted pick")
		}
		counts[id]++
	}
	if counts["a"] != 30 || counts["b"] != 10 || counts["backup"] != 0 {
		t.Fatalf("picks = %v, want a=30 b=10", counts)
	}
	if _, ok := access.PickWeighted([]string{"backup"}); ok {
		t.Fatal("backup accounts should be left to normal routing")
	}
}

func TestStorePersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	s, c := newTestStore(t)
	if err := s.Open(dir); err != nil {
		t.Fatal(err)
	}
	reset := c.Add(4 * time.Hour)
	mustPut(t, s, Policy{ID: KeyID("k"), Label: "Laptop", Restrict: true, Accounts: map[string]Account{"a": {Weight: ptr(2), Limits: Limits{Own5h: ptr(20.0)}}}})
	s.Observe("a", "claude", claude(10, 5, reset, reset), c.Time)
	spend(s, "k", "a", 100)
	s.Observe("a", "claude", claude(40, 5, reset, reset), c.Time)
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	spend(s, "k", "a", 50)
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}

	next, _ := newTestStore(t)
	if err := next.Open(dir); err != nil {
		t.Fatal(err)
	}
	if block := next.For("k").Check("a", "claude"); block == nil || !block.Limited {
		t.Fatalf("block after restart = %+v, want own limit", block)
	}
	rows := next.Usage("2026-12-22")
	if len(rows) != 1 || rows[0].Requests != 2 || rows[0].Output != 150 {
		t.Fatalf("usage after restart = %+v", rows)
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "*.json")); len(files) > 0 {
		t.Fatalf("the credential loader would read %v", files)
	}
}

func TestUnreadablePoliciesRefuseEveryKey(t *testing.T) {
	for name, content := range map[string]string{
		"damaged":          "{broken\n",
		"misspelled field": `{"id":"` + KeyID("k") + `","restrikt":true,"limits":{}}` + "\n",
		"joined records":   `{"id":"` + KeyID("a") + `","limits":{}}{"id":"` + KeyID("k") + `","restrict":true,"limits":{}}` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, policiesFile), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			s := NewStore()
			if err := s.Open(dir); err == nil {
				t.Fatal("broken file was accepted")
			}
			if block := s.For("any").Check("a", "claude"); block == nil || !block.Unavailable {
				t.Fatalf("block = %+v, want unavailable", block)
			}
			if err := s.Put(Policy{ID: KeyID("k")}); err == nil {
				t.Fatal("a save would overwrite the broken file")
			}
		})
	}
}

func TestLateCostIsChargedAndOutsideUsageExpires(t *testing.T) {
	s, c := newTestStore(t)
	short, long := c.Add(5*time.Hour), c.Add(7*24*time.Hour)
	own := func() float64 { return s.Standings(KeyID("k"))[0].Own }
	s.Observe("a", "claude", claude(10, 5, short, long), c.Time)
	// The provider reports a long request before its tokens are known.
	s.Observe("a", "claude", claude(20, 5, short, long), c.Time)
	c.Time = c.Add(9 * time.Minute)
	spend(s, "k", "a", 1000)
	c.Time = c.Add(4 * time.Minute)
	s.Observe("a", "claude", claude(20, 5, short, long), c.Time)
	if got := own(); !near(got, 10) {
		t.Fatalf("late cost = %v, want 10", got)
	}
	s.Observe("a", "claude", claude(50, 5, short, long), c.Time)
	c.Time = c.Add(time.Hour)
	spend(s, "k", "a", 1000)
	s.Observe("a", "claude", claude(52, 5, short, long), c.Time)
	if got := own(); !near(got, 12) {
		t.Fatalf("own = %v, want 12 without the outside usage", got)
	}
}

func TestLaterResetWinsAcrossAccountAndGlobalLimits(t *testing.T) {
	s, c := newTestStore(t)
	short, long := c.Add(time.Hour), c.Add(48*time.Hour)
	s.Observe("a", "claude", claude(90, 90, short, long), c.Time)
	mustPut(t, s, Policy{ID: KeyID("k"), Accounts: map[string]Account{"a": {Limits: Limits{Account5h: ptr(80.0)}}}, Limits: Limits{AccountWeekly: ptr(80.0)}})
	if block := s.For("k").Check("a", "claude"); block == nil || !block.ResetAt.Equal(long) {
		t.Fatalf("block = %+v, want the weekly reset", block)
	}
}

func TestValidateRejectsBadValues(t *testing.T) {
	id := KeyID("k")
	for name, policy := range map[string]Policy{
		"id":     {ID: "raw-key"},
		"limit":  {ID: id, Limits: Limits{Own5h: ptr(0.0)}},
		"nan":    {ID: id, Limits: Limits{OwnWeekly: ptr(math.NaN())}},
		"weight": {ID: id, Accounts: map[string]Account{"a": {Weight: ptr(-1)}}},
	} {
		if policy.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
