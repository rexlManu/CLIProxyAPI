package management

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/externalproxy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	log "github.com/sirupsen/logrus"
)

const (
	externalModelsInterval = 10 * time.Minute
	// externalQuotaAge is how old a passive reading may be before the seat is asked directly.
	externalQuotaAge      = 10 * time.Minute
	externalSeatsTimeout  = 45 * time.Second
	externalSeatsParallel = 4
)

// externalProxyView is a proxy without its keys.
type externalProxyView struct {
	ID string `json:"id"`
	// Account is the ID that client key policies use for this proxy.
	Account  string   `json:"account"`
	Name     string   `json:"name"`
	BaseURL  string   `json:"base_url"`
	Disabled bool     `json:"disabled"`
	Models   []string `json:"models"`
}

// externalSeatView is one account of an external proxy with its limits.
type externalSeatView struct {
	ID string `json:"id"`
	// Account is the ID that usage rows of this proxy refer to.
	Account  string                   `json:"account"`
	Provider string                   `json:"provider"`
	Name     string                   `json:"name"`
	Plan     string                   `json:"plan,omitempty"`
	Disabled bool                     `json:"disabled"`
	Status   string                   `json:"status"`
	Quota    []keypolicy.QuotaReading `json:"quota"`
}

func viewExternalProxy(proxy externalproxy.Proxy) externalProxyView {
	view := externalProxyView{
		ID: proxy.ID, Account: keypolicy.ExternalAccount(proxy.ID), Name: proxy.Name,
		BaseURL: proxy.BaseURL, Disabled: proxy.Disabled, Models: []string{},
	}
	for _, model := range proxy.Models {
		view.Models = append(view.Models, model.ID)
	}
	return view
}

// GetExternalProxies lists the external proxies without their keys.
func (h *Handler) GetExternalProxies(c *gin.Context) {
	views := []externalProxyView{}
	for _, proxy := range externalproxy.Default().List() {
		views = append(views, viewExternalProxy(proxy))
	}
	c.JSON(http.StatusOK, gin.H{"proxies": views})
}

// SaveExternalProxy adds a proxy, or changes the one in the path. An empty key
// keeps the stored key as long as the endpoint stays the same. Both keys are tested first.
func (h *Handler) SaveExternalProxy(c *gin.Context) {
	var body struct {
		Name          string `json:"name"`
		BaseURL       string `json:"base_url"`
		APIKey        string `json:"api_key"`
		ManagementKey string `json:"management_key"`
		Disabled      bool   `json:"disabled"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<16))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	store := externalproxy.Default()
	var stored externalproxy.Proxy
	if id := c.Param("id"); id != "" {
		var err error
		if stored, err = store.Get(id); err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
	}
	baseURL, err := externalproxy.NormalizeBaseURL(body.BaseURL)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	proxy := stored
	proxy.Name, proxy.BaseURL, proxy.Disabled = strings.TrimSpace(body.Name), baseURL, body.Disabled
	// Stored keys must not travel to a new address.
	if baseURL != stored.BaseURL {
		proxy.APIKey, proxy.ManagementKey = "", ""
	}
	if key := strings.TrimSpace(body.APIKey); key != "" {
		proxy.APIKey = key
	}
	if key := strings.TrimSpace(body.ManagementKey); key != "" {
		proxy.ManagementKey = key
	}
	if proxy.Name == "" || proxy.APIKey == "" || proxy.ManagementKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name, API key and management key are required"})
		return
	}
	// A disabled proxy may be offline, and it must still be possible to switch one off.
	if !proxy.Disabled {
		models, errModels := externalproxy.FetchModels(c.Request.Context(), proxy)
		if errModels != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "API key: " + errModels.Error()})
			return
		}
		if _, errSeats := externalproxy.FetchSeats(c.Request.Context(), proxy); errSeats != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "management key: " + errSeats.Error()})
			return
		}
		proxy.Models = models
	}
	if proxy.ID == "" {
		proxy, err = store.Add(proxy)
	} else {
		err = store.Update(proxy)
	}
	if err != nil {
		h.externalProxyError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"proxy": viewExternalProxy(proxy)})
}

// DeleteExternalProxy removes a proxy and its accounts.
func (h *Handler) DeleteExternalProxy(c *gin.Context) {
	if err := externalproxy.Default().Delete(c.Param("id")); err != nil {
		h.externalProxyError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func (h *Handler) externalProxyError(c *gin.Context, err error) {
	if errors.Is(err, externalproxy.ErrNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	log.WithError(err).Error("external proxies: save failed")
	c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save external proxies"})
}

// GetExternalProxySeats reads the accounts and limits live from the external server.
func (h *Handler) GetExternalProxySeats(c *gin.Context) {
	proxy, err := externalproxy.Default().Get(c.Param("id"))
	if err != nil {
		h.externalProxyError(c, err)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), externalSeatsTimeout)
	defer cancel()
	seats, err := externalproxy.FetchSeats(ctx, proxy)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	views := make([]externalSeatView, len(seats))
	slots := make(chan struct{}, externalSeatsParallel)
	var wait sync.WaitGroup
	for i, seat := range seats {
		wait.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			views[i] = viewExternalSeat(ctx, proxy, seat)
		})
	}
	wait.Wait()
	c.JSON(http.StatusOK, gin.H{"seats": views})
}

// GetExternalProxyUsage returns this server's own usage of an external proxy, split
// by its seats. Query: since=<YYYY-MM-DD>, default 30 days. Rows are null when the
// other server records no usage.
func (h *Handler) GetExternalProxyUsage(c *gin.Context) {
	since, ok := usageSince(c)
	if !ok {
		return
	}
	forwardExternal(h, c, "rows", func(ctx context.Context, proxy externalproxy.Proxy) ([]keypolicy.UsageRow, error) {
		return externalproxy.FetchUsage(ctx, proxy, since)
	})
}

// GetExternalProxyQuotaHistory returns the quota samples an external proxy recorded
// for its seats. Query: since=<unix seconds>, default 24 hours.
func (h *Handler) GetExternalProxyQuotaHistory(c *gin.Context) {
	since := historySince(c)
	forwardExternal(h, c, "samples", func(ctx context.Context, proxy externalproxy.Proxy) (json.RawMessage, error) {
		return externalproxy.FetchQuotaHistory(ctx, proxy, since)
	})
}

// forwardExternal answers with what fetch reads from the proxy in the path. Servers
// that do not know the feature are no error, their field is null.
func forwardExternal[T any](h *Handler, c *gin.Context, field string, fetch func(context.Context, externalproxy.Proxy) (T, error)) {
	proxy, err := externalproxy.Default().Get(c.Param("id"))
	if err != nil {
		h.externalProxyError(c, err)
		return
	}
	value, err := fetch(c.Request.Context(), proxy)
	var status *externalproxy.StatusError
	switch {
	case errors.As(err, &status) && status.Status == http.StatusNotFound:
		c.JSON(http.StatusOK, gin.H{field: nil})
	case err != nil:
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
	default:
		c.JSON(http.StatusOK, gin.H{field: value})
	}
}

func viewExternalSeat(ctx context.Context, proxy externalproxy.Proxy, seat externalproxy.Seat) externalSeatView {
	provider := strings.ToLower(seat.Provider)
	accountID, plan := seat.CodexClaims()
	name := seat.Name
	for _, candidate := range []string{seat.Label, seat.Email} {
		if candidate != "" {
			name = candidate
		}
	}
	view := externalSeatView{
		ID: seat.Index, Account: seat.ID, Provider: provider, Name: name, Plan: plan,
		Disabled: seat.Disabled, Status: seat.Status, Quota: []keypolicy.QuotaReading{},
	}
	now := time.Now()
	view.Quota = keypolicy.ReadQuota(provider, seat.Quota.Signals, now)
	if seat.Disabled || (len(view.Quota) > 0 && now.Sub(seat.Quota.ObservedAt) < externalQuotaAge) {
		return view
	}
	var usageURL string
	headers := map[string]string{}
	switch provider {
	case "claude":
		usageURL = claudeUsageURL
		headers["anthropic-beta"] = "oauth-2025-04-20"
	case "codex":
		usageURL = codexUsageURL
		if accountID != "" {
			headers["Chatgpt-Account-Id"] = accountID
		}
	case "antigravity":
		quota, err := geminiQuota(seat.ProjectID, func(url string, headers map[string]string, data string) ([]byte, error) {
			return externalproxy.FetchThroughSeat(ctx, proxy, seat, url, headers, data)
		})
		if err != nil {
			log.WithError(err).Debug("external proxies: Gemini limits unavailable")
			return view
		}
		view.Quota = quota
		return view
	default:
		return view
	}
	body, err := externalproxy.FetchThroughSeat(ctx, proxy, seat, usageURL, headers, "")
	if err != nil {
		// Older readings are still better than none.
		log.WithError(err).Debug("external proxies: seat usage unavailable")
		return view
	}
	target, err := url.Parse(usageURL)
	if err != nil {
		return view
	}
	signals := map[string]string{}
	for header, values := range quotaUsageHeaders(provider, target, body) {
		signals[header] = values[0]
	}
	if quota := keypolicy.ReadQuota(provider, signals, now); len(quota) > 0 {
		view.Quota = quota
	}
	return view
}

// RefreshExternalModels keeps the model lists of the external proxies current until ctx ends.
func (h *Handler) RefreshExternalModels(ctx context.Context) {
	ticker := time.NewTicker(externalModelsInterval)
	defer ticker.Stop()
	for {
		for _, proxy := range externalproxy.Default().List() {
			if proxy.Disabled {
				continue
			}
			models, err := externalproxy.FetchModels(ctx, proxy)
			// An empty list is more likely a server that is still starting.
			if err == nil && len(models) > 0 {
				err = externalproxy.Default().SetModels(proxy, models)
			}
			if err != nil && ctx.Err() == nil {
				log.WithError(err).Warnf("external proxies: models of %q could not be refreshed", proxy.Name)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
