package live

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Realtime audio moves to an external proxy only when the own account cannot
// serve it and the client key may use that proxy for Codex.
func TestRealtimeWebsocketFallsBackToExternalProxy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const key = "realtime-key"
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cpa/v1/realtime" || r.URL.Query().Get("model") != "gpt-realtime" || r.Header.Get("Authorization") != "Bearer external-key" {
			t.Errorf("external request = %s, auth %q", r.URL, r.Header.Get("Authorization"))
		}
		connection, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = connection.Close() }()
		_ = connection.WriteMessage(websocket.TextMessage, []byte("external"))
	}))
	defer external.Close()
	exhausted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer exhausted.Close()

	id := keypolicy.KeyID(key)
	t.Cleanup(func() { _ = keypolicy.Default().Put(keypolicy.Policy{ID: id}) })
	for _, tc := range []struct {
		name    string
		own     bool
		account string
		want    int
	}{
		{"no own account", false, "external:p:codex", http.StatusSwitchingProtocols},
		{"own account exhausted", true, "external:p", http.StatusSwitchingProtocols},
		{"not allowed", true, "external:other", http.StatusTooManyRequests},
		{"only claude allowed", false, "external:p:claude", http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := keypolicy.Default().Put(keypolicy.Policy{ID: id, Accounts: map[string]keypolicy.Account{tc.account: {}}}); err != nil {
				t.Fatal(err)
			}
			manager := auth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(&captureExecutor{})
			accounts := []*auth.Auth{{ID: "external:p:codex", Provider: "codex", Attributes: map[string]string{
				"api_key": "external-key", "auth_kind": "apikey", "base_url": external.URL + "/cpa/v1",
				// The test executor only knows access tokens.
			}, Metadata: map[string]any{"access_token": "external-key"}}}
			if tc.own {
				accounts = append(accounts, &auth.Auth{ID: "own", Provider: "codex", Metadata: map[string]any{"access_token": "own-token"}})
			}
			for _, account := range accounts {
				if _, err := manager.Register(t.Context(), account); err != nil {
					t.Fatal(err)
				}
			}
			handler := NewHandler(manager, nil)
			handler.sidebandAPIBaseURL = "ws" + strings.TrimPrefix(exhausted.URL, "http")
			router := gin.New()
			router.GET("/v1/realtime", func(c *gin.Context) { c.Set("userApiKey", key) }, handler.HandleRealtimeWebsocket)
			server := httptest.NewServer(router)
			defer server.Close()
			connection, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/realtime?model=gpt-realtime", nil)
			if response == nil || response.StatusCode != tc.want {
				t.Fatalf("response = %v, %v; want %d", response, err, tc.want)
			}
			if connection == nil {
				return
			}
			defer func() { _ = connection.Close() }()
			if _, message, errRead := connection.ReadMessage(); errRead != nil || string(message) != "external" {
				t.Fatalf("message = %q, %v", message, errRead)
			}
		})
	}
}
