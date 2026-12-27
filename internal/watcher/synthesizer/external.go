package synthesizer

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/externalproxy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// ExternalModelIDs returns the models one external account serves.
func ExternalModelIDs(proxy externalproxy.Proxy, provider string) []string {
	var ids []string
	for _, model := range proxy.Models {
		if model.Provider() == provider {
			ids = append(ids, model.ID)
		}
	}
	return ids
}

// synthesizeExternalProxies creates one account per protocol for every enabled
// external proxy. The other server translates Responses requests to its own providers.
func synthesizeExternalProxies(now time.Time) []*coreauth.Auth {
	var out []*coreauth.Auth
	for _, proxy := range externalproxy.Default().List() {
		if proxy.Disabled {
			continue
		}
		for _, provider := range externalproxy.Providers {
			baseURL := proxy.BaseURL
			if provider == "codex" {
				baseURL += "/v1"
			}
			ids := ExternalModelIDs(proxy, provider)
			if len(ids) == 0 {
				continue
			}
			hash := sha256.Sum256(fmt.Append(nil, ids))
			out = append(out, &coreauth.Auth{
				ID:       keypolicy.ExternalAccount(proxy.ID) + ":" + provider,
				Provider: provider,
				Label:    proxy.Name,
				Status:   coreauth.StatusActive,
				Attributes: map[string]string{
					"source":      "config:external[" + proxy.ID + "]",
					"api_key":     proxy.APIKey,
					"base_url":    baseURL,
					"auth_kind":   coreauth.AuthKindAPIKey,
					"models_hash": hex.EncodeToString(hash[:]),
				},
				CreatedAt: now,
				UpdatedAt: now,
			})
		}
	}
	return out
}
