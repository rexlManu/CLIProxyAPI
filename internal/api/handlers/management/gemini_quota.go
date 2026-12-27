package management

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/externalproxy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	t3QuotaAge = 5 * time.Minute
	// T3 Code gives up after ten seconds.
	t3QuotaTimeout = 8 * time.Second
	// t3GeminiInstance is the default ID of the Gemini provider in T3 Code. Limits
	// with this ID also show next to its models.
	t3GeminiInstance  = "antigravity"
	maxQuotaBodyBytes = 1 << 20
)

// The first host can answer without the Gemini limits, then the second one has them.
var geminiQuotaURLs = []string{
	"https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary",
	"https://cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary",
}

var errNoGeminiQuota = errors.New("the account reports no Gemini limits")

// geminiQuota reads the Gemini limits of an Antigravity account. post sends the
// request with the account's token.
func geminiQuota(projectID string, post func(url string, headers map[string]string, data string) ([]byte, error)) ([]keypolicy.QuotaReading, error) {
	if projectID == "" {
		return nil, errors.New("the account has no Google project")
	}
	data, err := json.Marshal(map[string]string{"project": projectID})
	if err != nil {
		return nil, err
	}
	headers := map[string]string{"Content-Type": "application/json", "User-Agent": misc.AntigravityUserAgent()}
	lastErr := errNoGeminiQuota
	for _, url := range geminiQuotaURLs {
		body, errPost := post(url, headers, string(data))
		if errPost != nil {
			lastErr = errPost
			continue
		}
		if quota := parseGeminiQuota(body); len(quota) > 0 {
			return quota, nil
		}
	}
	return nil, lastErr
}

// parseGeminiQuota returns the 5-hour and weekly limit of the Gemini models. The
// account's limits for Claude and GPT models are left out.
func parseGeminiQuota(body []byte) []keypolicy.QuotaReading {
	var summary struct {
		Groups []struct {
			Buckets []struct {
				ID        string    `json:"bucketId"`
				Window    string    `json:"window"`
				ResetTime time.Time `json:"resetTime"`
				Remaining *float64  `json:"remainingFraction"`
			} `json:"buckets"`
		} `json:"groups"`
	}
	if json.Unmarshal(body, &summary) != nil {
		return nil
	}
	var out []keypolicy.QuotaReading
	for _, group := range summary.Groups {
		for _, bucket := range group.Buckets {
			known := bucket.Window == "5h" || bucket.Window == "weekly"
			if !known || bucket.Remaining == nil || !strings.HasPrefix(bucket.ID, "gemini-") {
				continue
			}
			out = append(out, keypolicy.QuotaReading{
				Window:  bucket.Window,
				Used:    min(max(100*(1-*bucket.Remaining), 0), 100),
				ResetAt: bucket.ResetTime.Unix(),
			})
		}
	}
	return out
}

func (h *Handler) ownGeminiQuota(ctx context.Context, auth *coreauth.Auth) ([]keypolicy.QuotaReading, error) {
	token, err := h.resolveTokenForAuth(ctx, auth, "")
	if err != nil {
		return nil, err
	}
	client := &http.Client{Transport: h.apiCallTransport(auth, "")}
	return geminiQuota(stringValue(auth.Metadata, "project_id"), func(url string, headers map[string]string, data string) ([]byte, error) {
		req, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewBufferString(data))
		if errRequest != nil {
			return nil, errRequest
		}
		req.Header.Set("Authorization", "Bearer "+token)
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		resp, errDo := client.Do(req)
		if errDo != nil {
			return nil, errDo
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("the provider answered with status %d", resp.StatusCode)
		}
		return io.ReadAll(io.LimitReader(resp.Body, maxQuotaBodyBytes))
	})
}

// t3QuotaAccount and t3QuotaWindow follow the format of T3 Code's "HTTP quota source".
type t3QuotaAccount struct {
	ID                 string          `json:"id"`
	Label              string          `json:"label"`
	ProviderInstanceID string          `json:"providerInstanceId,omitempty"`
	Windows            []t3QuotaWindow `json:"windows"`
}

type t3QuotaWindow struct {
	ID          string  `json:"id"`
	Kind        string  `json:"kind"`
	Label       string  `json:"label"`
	UsedPercent float64 `json:"usedPercent"`
	ResetsAt    string  `json:"resetsAt,omitempty"`
}

func newT3QuotaAccount(id, label string, quota []keypolicy.QuotaReading) t3QuotaAccount {
	account := t3QuotaAccount{ID: id, Label: label, Windows: []t3QuotaWindow{}}
	for _, reading := range quota {
		window := t3QuotaWindow{ID: reading.Window, Kind: "weekly", Label: "Gemini weekly", UsedPercent: reading.Used}
		if reading.Window == "5h" {
			window.Kind, window.Label = "session", "Gemini 5h"
		}
		if reading.ResetAt > 0 {
			window.ResetsAt = time.Unix(reading.ResetAt, 0).UTC().Format(time.RFC3339)
		}
		account.Windows = append(account.Windows, window)
	}
	return account
}

// t3QuotaCache keeps T3 Code's frequent reads away from Google.
type t3QuotaCache struct {
	mu       sync.Mutex
	readAt   time.Time
	accounts []t3QuotaAccount
}

// GetT3Quota returns the Gemini limits of the own accounts and of the external
// proxies for T3 Code. Its CLIProxyAPI source reads the other providers itself.
func (h *Handler) GetT3Quota(c *gin.Context) {
	cache := &h.t3Quota
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.readAt.IsZero() || time.Since(cache.readAt) >= t3QuotaAge {
		// The result serves later requests too, so it must not end with this one.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), t3QuotaTimeout)
		defer cancel()
		accounts, err := h.readT3Quota(ctx)
		if err != nil {
			log.WithError(err).Warn("T3 quota: some Gemini limits could not be read")
			if len(accounts) == 0 {
				c.JSON(http.StatusBadGateway, gin.H{"error": "the Gemini limits could not be read"})
				return
			}
		}
		cache.accounts, cache.readAt = accounts, time.Now()
	}
	c.JSON(http.StatusOK, gin.H{"version": 1, "accounts": cache.accounts})
}

// readT3Quota returns every account it could read, together with the errors of the others.
func (h *Handler) readT3Quota(ctx context.Context) ([]t3QuotaAccount, error) {
	var (
		mu       sync.Mutex
		wait     sync.WaitGroup
		errs     []error
		accounts = []t3QuotaAccount{}
	)
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		errs = append(errs, err)
	}
	add := func(account t3QuotaAccount) {
		mu.Lock()
		defer mu.Unlock()
		accounts = append(accounts, account)
	}
	for _, auth := range h.authManager.List() {
		if auth == nil || auth.Disabled || !strings.EqualFold(auth.Provider, "antigravity") {
			continue
		}
		wait.Go(func() {
			quota, err := h.ownGeminiQuota(ctx, auth)
			if err != nil {
				fail(err)
				return
			}
			label := auth.Label
			if email := stringValue(auth.Metadata, "email"); email != "" {
				label = email
			}
			if label == "" {
				label = "Gemini"
			}
			account := newT3QuotaAccount(auth.EnsureIndex(), label, quota)
			account.ProviderInstanceID = t3GeminiInstance
			add(account)
		})
	}
	for _, proxy := range externalproxy.Default().List() {
		if proxy.Disabled {
			continue
		}
		wait.Go(func() {
			seats, err := externalproxy.FetchSeats(ctx, proxy)
			if err != nil {
				fail(fmt.Errorf("external proxy %q: %w", proxy.Name, err))
				return
			}
			for _, seat := range seats {
				if seat.Disabled || !strings.EqualFold(seat.Provider, "antigravity") {
					continue
				}
				view := viewExternalSeat(ctx, proxy, seat)
				if len(view.Quota) == 0 {
					fail(fmt.Errorf("external proxy %q: %w", proxy.Name, errNoGeminiQuota))
					continue
				}
				add(newT3QuotaAccount(proxy.ID+":"+view.ID, view.Name+" ("+proxy.Name+")", view.Quota))
			}
		})
	}
	wait.Wait()
	slices.SortFunc(accounts, func(a, b t3QuotaAccount) int { return strings.Compare(a.Label, b.Label) })
	return accounts, errors.Join(errs...)
}
