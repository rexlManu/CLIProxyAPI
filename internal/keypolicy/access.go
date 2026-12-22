package keypolicy

import (
	"fmt"
	"slices"
	"time"
)

// Access answers what one client key may use during one request.
type Access struct {
	store  *Store
	id     string
	policy *Policy
}

// For returns the access rules of a client key, or nil when it has none.
func (s *Store) For(apiKey string) *Access {
	if apiKey == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken {
		return &Access{store: s}
	}
	if len(s.policies) == 0 {
		return nil
	}
	id := KeyID(apiKey)
	policy := s.policies[id]
	if policy == nil || (!policy.Restrict && len(policy.Accounts) == 0 && policy.Limits == (Limits{})) {
		return nil
	}
	return &Access{store: s, id: id, policy: policy}
}

// Check returns nil when the key may use the account, or the reason it may not.
func (a *Access) Check(authID, provider string) *Block {
	if a == nil {
		return nil
	}
	if a.policy == nil {
		return &Block{Unavailable: true, Message: errPoliciesUnreadable.Error()}
	}
	if !a.policy.allowsAccount(authID) {
		return &Block{Message: "This API key has no access to an account that can serve this request"}
	}
	a.store.mu.Lock()
	defer a.store.mu.Unlock()
	now := a.store.now()
	if account := a.store.accounts[authID]; account != nil {
		if block := checkLimits(a.policy.Accounts[authID].Limits, a.id, []*accountState{account}, now); block != nil {
			return block
		}
		// Prefer the provider the readings came from over a caller's alias.
		provider = account.Provider
	}
	if a.policy.Limits == (Limits{}) {
		return nil
	}
	return checkLimits(a.policy.Limits, a.id, a.store.pool(a.policy, provider, now), now)
}

// pool returns the accounts of one provider that count for the key's averages.
func (s *Store) pool(policy *Policy, provider string, now time.Time) []*accountState {
	var all, fresh []*accountState
	for id, account := range s.accounts {
		if account.Provider != provider || (policy != nil && !policy.allowsAccount(id)) {
			continue
		}
		all = append(all, account)
		if now.Sub(time.Unix(account.SeenAt, 0)) < freshReading {
			fresh = append(fresh, account)
		}
	}
	if len(fresh) > 0 {
		return fresh
	}
	return all
}

// average returns the mean account usage, the mean own share and the earliest reset.
func average(pool []*accountState, keyID string, w window, now time.Time) (account, own float64, reset int64, count int) {
	for _, state := range pool {
		used, ok := state.Windows[w].current(now)
		if !ok {
			continue
		}
		count++
		account += used
		own += state.Windows[w].share(keyID, now)
		if at := state.Windows[w].ResetAt; at > now.Unix() && (reset == 0 || at < reset) {
			reset = at
		}
	}
	if count > 0 {
		account /= float64(count)
		own /= float64(count)
	}
	return account, own, reset, count
}

func checkLimits(limits Limits, keyID string, pool []*accountState, now time.Time) *Block {
	var block *Block
	for w := range windowCount {
		accountLimit, ownLimit := limits.forWindow(w)
		if accountLimit == nil && ownLimit == nil {
			continue
		}
		account, own, reset, count := average(pool, keyID, w, now)
		if count == 0 {
			continue
		}
		message := ""
		switch {
		case accountLimit != nil && account >= *accountLimit:
			message = fmt.Sprintf("This API key stops at %g%% of the %s quota of its accounts", *accountLimit, w)
		case ownLimit != nil && own >= *ownLimit:
			message = fmt.Sprintf("This API key has used its own %g%% share of the %s quota", *ownLimit, w)
		default:
			continue
		}
		next := &Block{Limited: true, Message: message}
		if reset > 0 {
			next.ResetAt = time.Unix(reset, 0)
		}
		// With both windows reached, the later reset decides when the key works again.
		if block == nil || next.ResetAt.After(block.ResetAt) {
			block = next
		}
	}
	return block
}

// PickWeighted chooses one of the available accounts by the key's weights. It
// returns false when the key has no weights, so normal routing decides.
func (a *Access) PickWeighted(authIDs []string) (string, bool) {
	if a == nil || a.policy == nil || !a.policy.hasWeights() || len(authIDs) == 0 {
		return "", false
	}
	weights := make(map[string]int, len(authIDs))
	total := 0
	for _, id := range authIDs {
		weight := 1
		if configured := a.policy.Accounts[id].Weight; configured != nil {
			weight = *configured
		}
		weights[id] = weight
		total += weight
	}
	if total == 0 {
		// Only backup accounts are left. Normal routing picks among them.
		return "", false
	}
	ids := slices.Sorted(slices.Values(authIDs))
	a.store.mu.Lock()
	defer a.store.mu.Unlock()
	credits := a.store.picks[a.id]
	if credits == nil {
		credits = map[string]int{}
		a.store.picks[a.id] = credits
	}
	// Smooth weighted round-robin: every account earns its weight, the richest pays the total.
	best := ""
	for _, id := range ids {
		if weights[id] == 0 {
			continue
		}
		credits[id] += weights[id]
		if best == "" || credits[id] > credits[best] {
			best = id
		}
	}
	credits[best] -= total
	return best, true
}

// Standing is a key's current position in one quota window of one provider.
type Standing struct {
	Provider string `json:"provider"`
	Window   string `json:"window"`
	Accounts int    `json:"accounts"`
	// Used is the average usage of the key's accounts, Own its estimated average share.
	Used    float64 `json:"used"`
	Own     float64 `json:"own"`
	ResetAt int64   `json:"reset_at,omitempty"`
}

// AccountUsage is one account's quota usage with the share of every key.
type AccountUsage struct {
	ID       string             `json:"id"`
	Provider string             `json:"provider"`
	Window   string             `json:"window"`
	Used     float64            `json:"used"`
	ResetAt  int64              `json:"reset_at"`
	Shares   map[string]float64 `json:"shares"`
}

var windowNames = [windowCount]string{"5h", "weekly"}

// Standings reports a key's usage per provider and window.
func (s *Store) Standings(keyID string) []Standing {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	out := []Standing{}
	for _, provider := range []string{"claude", "codex"} {
		pool := s.pool(s.policies[keyID], provider, now)
		for w := range windowCount {
			used, own, reset, count := average(pool, keyID, w, now)
			if count > 0 {
				out = append(out, Standing{Provider: provider, Window: windowNames[w], Accounts: count, Used: used, Own: own, ResetAt: reset})
			}
		}
	}
	return out
}

// AccountUsages reports the quota usage of every known account.
func (s *Store) AccountUsages() []AccountUsage {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	out := []AccountUsage{}
	for _, account := range s.accounts {
		for w, state := range account.Windows {
			used, ok := state.current(now)
			if !ok {
				continue
			}
			shares := map[string]float64{}
			for key := range state.Shares {
				if share := state.share(key, now); key != "" && share > 0 {
					shares[key] = share
				}
			}
			out = append(out, AccountUsage{ID: account.ID, Provider: account.Provider, Window: windowNames[w], Used: used, ResetAt: state.ResetAt, Shares: shares})
		}
	}
	return out
}
