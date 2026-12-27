// Package keypolicy restricts what each client API key may use: which upstream
// accounts, how much of their quota, and how new sessions spread over them.
// It also records token usage per client key.
package keypolicy

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// MaxWeight bounds the relative weight of one account.
const MaxWeight = 100

// window identifies one of the two quota windows that limits apply to.
type window int

const (
	fiveHour window = iota
	weekly
	windowCount
)

func (w window) String() string {
	if w == fiveHour {
		return "5-hour"
	}
	return "weekly"
}

// Limits are percentages of an upstream quota window. Nil means no limit.
type Limits struct {
	// Account limits stop the key once the account itself is this far used, by anyone.
	Account5h     *float64 `json:"account_5h,omitempty"`
	AccountWeekly *float64 `json:"account_weekly,omitempty"`
	// Own limits stop the key once its own estimated share reaches this value.
	Own5h     *float64 `json:"own_5h,omitempty"`
	OwnWeekly *float64 `json:"own_weekly,omitempty"`
}

func (l Limits) forWindow(w window) (account, own *float64) {
	if w == fiveHour {
		return l.Account5h, l.Own5h
	}
	return l.AccountWeekly, l.OwnWeekly
}

func (l Limits) validate() error {
	for _, value := range []*float64{l.Account5h, l.AccountWeekly, l.Own5h, l.OwnWeekly} {
		// The negated form also rejects NaN.
		if value != nil && !(*value > 0 && *value <= 100) {
			return fmt.Errorf("limits must be above 0 and at most 100")
		}
	}
	return nil
}

// Account holds the settings of one key for one upstream account.
type Account struct {
	// Weight is the relative share of new sessions. Nil counts as 1, and 0 means
	// the account is used only when no other account is available.
	Weight *int `json:"weight,omitempty"`
	Limits
}

// Policy is stored under the SHA-256 of the client key, never the key itself.
type Policy struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
	// Restrict limits the key to the accounts listed in Accounts.
	Restrict bool               `json:"restrict,omitempty"`
	Accounts map[string]Account `json:"accounts,omitempty"`
	// Limits apply to the average over the key's accounts of one provider.
	Limits Limits `json:"limits"`
}

// Validate reports whether the policy can be stored.
func (p Policy) Validate() error {
	if !validID(p.ID) {
		return fmt.Errorf("invalid key id")
	}
	if len(p.Label) > 200 {
		return fmt.Errorf("label is too long")
	}
	if err := p.Limits.validate(); err != nil {
		return err
	}
	for id, account := range p.Accounts {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("account id is empty")
		}
		if account.Weight != nil && (*account.Weight < 0 || *account.Weight > MaxWeight) {
			return fmt.Errorf("weights must be between 0 and %d", MaxWeight)
		}
		if err := account.validate(); err != nil {
			return err
		}
	}
	return nil
}

func (p *Policy) hasWeights() bool {
	for _, account := range p.Accounts {
		if account.Weight != nil {
			return true
		}
	}
	return false
}

func (p *Policy) allowsAccount(authID string) bool {
	_, listed := p.rule(authID)
	return listed || (!p.Restrict && !IsExternal(authID))
}

// rule returns the settings for an account. An external proxy can be listed as a
// whole, or for one protocol only with the full account ID.
func (p *Policy) rule(authID string) (Account, bool) {
	if account, listed := p.Accounts[authID]; listed {
		return account, true
	}
	if rest, external := strings.CutPrefix(authID, externalPrefix); external {
		proxyID, _, _ := strings.Cut(rest, ":")
		account, listed := p.Accounts[ExternalAccount(proxyID)]
		return account, listed
	}
	return Account{}, false
}

const externalPrefix = "external:"

// ExternalAccount is the account ID under which policies list a whole external
// proxy. Its real accounts add ":claude", ":codex" or ":gemini", and policies may list those.
func ExternalAccount(proxyID string) string { return externalPrefix + proxyID }

// IsExternal reports whether an account belongs to an external proxy. Those are
// closed to every key whose policy does not list them.
func IsExternal(authID string) bool { return strings.HasPrefix(authID, externalPrefix) }

// KeyID returns the stable identifier of a client key.
func KeyID(apiKey string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(apiKey)))
	return hex.EncodeToString(sum[:])
}

func validID(id string) bool {
	raw, err := hex.DecodeString(id)
	return err == nil && len(raw) == sha256.Size && strings.ToLower(id) == id
}

// Block explains why a key may not use an account right now.
type Block struct {
	// Limited is true for a reached limit and false for an account the key may never use.
	Limited bool
	// Unavailable is true when the stored policies could not be read.
	Unavailable bool
	Message     string
	// ResetAt is when the limiting window resets. Zero when unknown.
	ResetAt time.Time
}
