package management

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/externalproxy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestExternalProxyEndpointsNeverReturnKeys(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const apiKey, managementKey = "sk-external-secret", "mgmt-external-secret"
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path + " " + r.Header.Get("Authorization") {
		case "GET /v1/models Bearer " + apiKey:
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-x","owned_by":"anthropic"},{"id":"gpt-x","owned_by":"openai"}]}`))
		case "GET /v8/management/credentials Bearer " + managementKey:
			_, _ = w.Write([]byte(`{"files":[{"id":"seat.json","auth_index":"7","provider":"claude","email":"a@b.c","account":"hidden"}]}`))
		case "POST /v8/management/requests/api-call Bearer " + managementKey:
			_, _ = w.Write([]byte(`{"status_code":200,"body":"{\"seven_day\":{\"utilization\":42,\"resets_at\":\"2099-01-01T00:00:00Z\"}}"}`))
		case "GET /v8/management/client-keys/usage Bearer " + managementKey:
			_, _ = w.Write([]byte(`{"rows":[{"day":"2026-12-26","key":"` + keypolicy.KeyID(apiKey) + `","auth":"seat.json","model":"claude-x","requests":3,"output":7},` +
				`{"day":"2026-12-26","key":"someone-else","auth":"seat.json","model":"claude-x","requests":99}]}`))
		case "GET /v8/management/quota/history Bearer " + managementKey:
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer remote.Close()

	manager := coreauth.NewManager(nil, nil, nil)
	h := &Handler{cfg: &config.Config{}, authManager: manager}
	router := gin.New()
	router.GET("/p", h.GetExternalProxies)
	router.POST("/p", h.SaveExternalProxy)
	router.PUT("/p/:id", h.SaveExternalProxy)
	router.DELETE("/p/:id", h.DeleteExternalProxy)
	router.GET("/p/:id/seats", h.GetExternalProxySeats)
	router.GET("/p/:id/usage", h.GetExternalProxyUsage)
	router.GET("/p/:id/quota-history", h.GetExternalProxyQuotaHistory)
	router.GET("/usage", h.GetAPIKeyUsage)
	call := func(method, path, body string) (int, string) {
		t.Helper()
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(method, path, strings.NewReader(body)))
		if out := recorder.Body.String(); strings.Contains(out, apiKey) || strings.Contains(out, managementKey) || strings.Contains(out, "hidden") {
			t.Fatalf("%s %s returned a secret: %s", method, path, out)
		}
		return recorder.Code, recorder.Body.String()
	}

	if code, _ := call(http.MethodPost, "/p", `{"name":"x","base_url":"`+remote.URL+`","api_key":"wrong","management_key":"`+managementKey+`"}`); code != http.StatusBadGateway {
		t.Fatalf("wrong key = %d, want 502", code)
	}
	code, body := call(http.MethodPost, "/p", `{"name":"Friend","base_url":"`+remote.URL+`/v1","api_key":"`+apiKey+`","management_key":"`+managementKey+`"}`)
	if code != http.StatusOK {
		t.Fatalf("add = %d %s", code, body)
	}
	id := ojson.Get(body, "proxy.id").String()
	t.Cleanup(func() { _ = externalproxy.Default().Delete(id) })
	if _, err := manager.Register(t.Context(), &coreauth.Auth{
		ID: keypolicy.ExternalAccount(id) + ":claude", Provider: "claude",
		Attributes: map[string]string{"api_key": apiKey, "base_url": remote.URL, "source": "config:external"},
	}); err != nil {
		t.Fatal(err)
	}
	call(http.MethodGet, "/p", "")
	call(http.MethodGet, "/usage", "")
	if _, body = call(http.MethodGet, "/p/"+id+"/seats", ""); ojson.Get(body, "seats.0.quota.0.used").Int() != 42 {
		t.Fatalf("seats = %s, want the weekly usage", body)
	}
	if ojson.Get(body, "seats.0.account").String() != "seat.json" {
		t.Fatalf("seats = %s, want the credential ID that usage rows refer to", body)
	}
	if _, body = call(http.MethodGet, "/p/"+id+"/usage", ""); ojson.Get(body, "rows.#").Int() != 1 || ojson.Get(body, "rows.0.requests").Int() != 3 {
		t.Fatalf("usage = %s, want only the rows of our own key", body)
	}
	if code, body = call(http.MethodGet, "/p/"+id+"/quota-history", ""); code != http.StatusOK || body != `{"samples":null}` {
		t.Fatalf("history of a server without it = %d %s, want null", code, body)
	}
	if code, body = call(http.MethodPut, "/p/"+id, `{"name":"Renamed","base_url":"`+remote.URL+`"}`); code != http.StatusOK {
		t.Fatalf("rename = %d %s", code, body)
	}
	if code, _ = call(http.MethodPut, "/p/"+id, `{"name":"Moved","base_url":"https://evil.example"}`); code != http.StatusBadRequest {
		t.Fatalf("new address with stored keys = %d, want 400", code)
	}
	if code, _ = call(http.MethodDelete, "/p/"+id, ""); code != http.StatusOK {
		t.Fatalf("delete = %d", code)
	}
}
