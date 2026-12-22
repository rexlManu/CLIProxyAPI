package management

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keypolicy"
)

func TestClientKeyPolicyEndpoints(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const rawKey = "sk-client-secret"
	id := keypolicy.KeyID(rawKey)
	t.Cleanup(func() { _ = keypolicy.Default().Put(keypolicy.Policy{ID: id}) })
	h := &Handler{cfg: &config.Config{SDKConfig: config.SDKConfig{APIKeys: []string{rawKey}}}}
	router := gin.New()
	router.GET("/client-keys", h.GetClientKeys)
	router.GET("/client-keys/usage", h.GetClientKeyUsage)
	router.PUT("/client-keys/:id/policy", h.PutClientKeyPolicy)
	call := func(method, path, body string) (int, string) {
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(method, path, strings.NewReader(body)))
		return recorder.Code, recorder.Body.String()
	}

	if code, body := call(http.MethodPut, "/client-keys/"+id+"/policy", `{"label":"Laptop","restrict":true,"accounts":{"a":{"weight":2,"own_5h":20}},"limits":{"account_weekly":80}}`); code != http.StatusOK {
		t.Fatalf("PUT = %d %s", code, body)
	}
	code, body := call(http.MethodGet, "/client-keys", "")
	if code != http.StatusOK || !strings.Contains(body, `"label":"Laptop"`) || !strings.Contains(body, `"own_5h":20`) {
		t.Fatalf("GET = %d %s", code, body)
	}
	if strings.Contains(body, rawKey) {
		t.Fatal("the raw key was returned")
	}
	for name, bad := range map[string]string{"misspelled field": `{"restrikt":true}`, "limit": `{"limits":{"own_5h":120}}`} {
		if code, _ = call(http.MethodPut, "/client-keys/"+id+"/policy", bad); code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", name, code)
		}
	}
	if code, _ = call(http.MethodGet, "/client-keys/usage?since=yesterday", ""); code != http.StatusBadRequest {
		t.Errorf("bad date = %d, want 400", code)
	}
}
