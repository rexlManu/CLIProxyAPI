package externalproxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
)

const maxResponseBytes = 16 << 20

// StatusError is an unexpected HTTP status from the external server.
type StatusError struct{ Status int }

func (e *StatusError) Error() string {
	switch e.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Sprintf("the external proxy rejected the key (HTTP %d)", e.Status)
	default:
		return fmt.Sprintf("the external proxy answered with HTTP %d", e.Status)
	}
}

var client = &http.Client{
	Timeout: 20 * time.Second,
	// A redirect could hand the key to another server.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func call(ctx context.Context, method, target, key string, body, out any) error {
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		payload = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, payload)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("the external proxy is not reachable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return &StatusError{Status: resp.StatusCode}
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(out); err != nil {
		return fmt.Errorf("the address does not answer like CLIProxyAPI: %w", err)
	}
	return nil
}

// FetchModels lists the models the proxy's API key can use.
func FetchModels(ctx context.Context, proxy Proxy) ([]Model, error) {
	var response struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := call(ctx, http.MethodGet, proxy.BaseURL+"/v1/models", proxy.APIKey, nil, &response); err != nil {
		return nil, err
	}
	models := make([]Model, 0, len(response.Data))
	for _, model := range response.Data {
		if id := strings.TrimSpace(model.ID); id != "" {
			models = append(models, Model{ID: id, Claude: model.OwnedBy == "anthropic" || hasModelPrefix(id, "claude-")})
		}
	}
	sortModels(models)
	return models, nil
}

// hasModelPrefix also looks behind a credential prefix, as in "team/claude-opus-5-6".
func hasModelPrefix(id, prefix string) bool {
	return strings.HasPrefix(id[strings.LastIndex(id, "/")+1:], prefix)
}

// Seat is one account on the external server. Fields that may hold secrets are left out.
type Seat struct {
	// ID is the credential ID, which usage rows refer to.
	ID       string `json:"id"`
	Index    string `json:"auth_index"`
	Provider string `json:"provider"`
	Name     string `json:"name"`
	Email    string `json:"email"`
	Label    string `json:"label"`
	Disabled bool   `json:"disabled"`
	Status   string `json:"status"`
	Quota    struct {
		ObservedAt time.Time         `json:"observed_at"`
		Signals    map[string]string `json:"signals"`
	} `json:"quota"`
	// IDToken holds selected Codex claims. Its shape differs between server versions.
	IDToken json.RawMessage `json:"id_token"`
	// ProjectID is the Google project of an Antigravity seat.
	ProjectID string `json:"project_id"`
}

// CodexClaims returns the ChatGPT account and plan of a Codex seat, if known.
func (s Seat) CodexClaims() (accountID, plan string) {
	var claims struct {
		AccountID string `json:"chatgpt_account_id"`
		Plan      string `json:"plan_type"`
	}
	if len(s.IDToken) > 0 && json.Unmarshal(s.IDToken, &claims) != nil {
		return "", ""
	}
	return claims.AccountID, claims.Plan
}

// FetchSeats lists the accounts of the external server. Servers before v8 only have the old path.
func FetchSeats(ctx context.Context, proxy Proxy) ([]Seat, error) {
	var response struct {
		Files []Seat `json:"files"`
	}
	err := call(ctx, http.MethodGet, proxy.BaseURL+"/v8/management/credentials", proxy.ManagementKey, nil, &response)
	if status, ok := err.(*StatusError); ok && status.Status == http.StatusNotFound {
		err = call(ctx, http.MethodGet, proxy.BaseURL+"/v0/management/auth-files", proxy.ManagementKey, nil, &response)
	}
	return response.Files, err
}

// FetchThroughSeat lets the external server send a request with a seat's own
// token, so the token never leaves that server. With data it is a POST request.
func FetchThroughSeat(ctx context.Context, proxy Proxy, seat Seat, url string, headers map[string]string, data string) ([]byte, error) {
	header := map[string]string{"Authorization": "Bearer $TOKEN$"}
	for name, value := range headers {
		header[name] = value
	}
	request := map[string]any{"auth_index": seat.Index, "method": http.MethodGet, "url": url, "header": header}
	if data != "" {
		request["method"], request["data"] = http.MethodPost, data
	}
	var response struct {
		StatusCode int    `json:"status_code"`
		Body       string `json:"body"`
	}
	err := call(ctx, http.MethodPost, proxy.BaseURL+"/v8/management/requests/api-call", proxy.ManagementKey, request, &response)
	if status, ok := err.(*StatusError); ok && status.Status == http.StatusNotFound {
		err = call(ctx, http.MethodPost, proxy.BaseURL+"/v0/management/api-call", proxy.ManagementKey, request, &response)
	}
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, &StatusError{Status: response.StatusCode}
	}
	return []byte(response.Body), nil
}

// FetchUsage returns what this server's API key used on the external server, by
// day, seat and model. Usage of other keys is left out. Servers without the
// usage history answer with status 404.
func FetchUsage(ctx context.Context, proxy Proxy, since string) ([]keypolicy.UsageRow, error) {
	var response struct {
		Rows []keypolicy.UsageRow `json:"rows"`
	}
	target := proxy.BaseURL + "/v8/management/client-keys/usage?since=" + url.QueryEscape(since)
	if err := call(ctx, http.MethodGet, target, proxy.ManagementKey, nil, &response); err != nil {
		return nil, err
	}
	keyID := keypolicy.KeyID(proxy.APIKey)
	rows := []keypolicy.UsageRow{}
	for _, row := range response.Rows {
		if row.Key == keyID {
			rows = append(rows, row)
		}
	}
	return rows, nil
}

// FetchQuotaHistory returns the recorded quota samples of the external server as they are.
func FetchQuotaHistory(ctx context.Context, proxy Proxy, since int64) (json.RawMessage, error) {
	var response struct {
		Samples json.RawMessage `json:"samples"`
	}
	target := fmt.Sprintf("%s/v8/management/quota/history?since=%d", proxy.BaseURL, since)
	err := call(ctx, http.MethodGet, target, proxy.ManagementKey, nil, &response)
	return response.Samples, err
}
