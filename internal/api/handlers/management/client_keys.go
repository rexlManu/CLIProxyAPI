package management

import (
	"context"
	"net/http"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

const maxClientKeyPolicyBytes = 1 << 20

// clientKey describes one configured key by its hash. Raw keys are never returned.
type clientKey struct {
	ID        string               `json:"id"`
	Policy    *keypolicy.Policy    `json:"policy"`
	Standings []keypolicy.Standing `json:"standings"`
}

// configAccount is an account from the provider settings. Those have no
// credential file, so the credentials list does not contain them.
type configAccount struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Label    string `json:"label"`
}

// StartClientKeyPolicies loads the client key policies and records usage until ctx ends.
func (h *Handler) StartClientKeyPolicies(ctx context.Context) {
	store := keypolicy.Default()
	dir, err := util.ResolveAuthDir(h.cfg.AuthDir)
	if err != nil || dir == "" {
		log.Warn("api key policies disabled: auth directory unavailable")
		return
	}
	if err = store.Open(dir); err != nil {
		log.WithError(err).Error("api key policies: refusing all client keys until the file is fixed")
	}
	usage.RegisterNamedPlugin("client-key-policies", store)
	go store.Run(ctx)
}

// GetClientKeys lists the configured keys with policy and quota position.
func (h *Handler) GetClientKeys(c *gin.Context) {
	store := keypolicy.Default()
	h.mu.Lock()
	apiKeys := append([]string(nil), h.cfg.APIKeys...)
	h.mu.Unlock()
	keys := make([]clientKey, 0, len(apiKeys))
	for _, apiKey := range apiKeys {
		id := keypolicy.KeyID(apiKey)
		key := clientKey{ID: id, Standings: store.Standings(id)}
		if policy, ok := store.Policy(id); ok {
			key.Policy = &policy
		}
		keys = append(keys, key)
	}
	c.JSON(http.StatusOK, gin.H{"keys": keys, "accounts": store.AccountUsages(), "config_accounts": h.configAccounts()})
}

func (h *Handler) configAccounts() []configAccount {
	out := []configAccount{}
	if h.authManager == nil {
		return out
	}
	for _, auth := range h.authManager.List() {
		if auth != nil && !keypolicy.IsExternal(auth.ID) && authAttribute(auth, "path") == "" && !isRuntimeOnlyAuth(auth) {
			out = append(out, configAccount{ID: auth.ID, Provider: auth.Provider, Label: auth.Label})
		}
	}
	return out
}

// GetClientKeyUsage returns daily usage rows. Query: since=<YYYY-MM-DD>, default 30 days.
func (h *Handler) GetClientKeyUsage(c *gin.Context) {
	if since, ok := usageSince(c); ok {
		c.JSON(http.StatusOK, gin.H{"rows": keypolicy.Default().Usage(since)})
	}
}

// usageSince reads the first day of a usage request and answers invalid ones.
func usageSince(c *gin.Context) (string, bool) {
	since := c.DefaultQuery("since", time.Now().UTC().AddDate(0, 0, -29).Format(time.DateOnly))
	if _, err := time.Parse(time.DateOnly, since); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "since must be a date like 2026-01-31"})
		return "", false
	}
	return since, true
}

// PutClientKeyPolicy replaces the policy of one key.
func (h *Handler) PutClientKeyPolicy(c *gin.Context) {
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, maxClientKeyPolicyBytes))
	// A misspelled field must not silently drop a restriction.
	decoder.DisallowUnknownFields()
	var policy keypolicy.Policy
	if err := decoder.Decode(&policy); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	policy.ID = c.Param("id")
	if err := policy.Validate(); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := keypolicy.Default().Put(policy); err != nil {
		log.WithError(err).Error("api key policies: save failed")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save policy"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"policy": policy})
}
