package management

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/externalproxy"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const geminiSummary = `{"groups":[
	{"buckets":[{"bucketId":"3p-weekly","window":"weekly","resetTime":"2099-01-01T00:00:00Z","remainingFraction":0.1}]},
	{"buckets":[{"bucketId":"gemini-weekly","window":"weekly","resetTime":"2099-01-01T00:00:00Z","remainingFraction":0.75},
		{"bucketId":"gemini-5h","window":"5h","resetTime":"2099-01-01T00:00:00Z","remainingFraction":1}]}]}`

func TestParseGeminiQuotaSkipsOtherModels(t *testing.T) {
	quota := parseGeminiQuota([]byte(geminiSummary))
	if len(quota) != 2 || quota[0].Window != "weekly" || quota[0].Used != 25 || quota[1].Window != "5h" || quota[1].Used != 0 {
		t.Fatalf("quota = %+v, want 25%% weekly and 0%% in 5 hours", quota)
	}
	if quota = parseGeminiQuota([]byte(`{"groups":[{"buckets":[{"bucketId":"gemini-weekly","window":"weekly"}]}]}`)); len(quota) != 0 {
		t.Fatalf("quota without a value = %+v, want none", quota)
	}
}

func TestT3QuotaListsGeminiOfExternalProxies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var reads atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v8/management/credentials":
			_, _ = w.Write([]byte(`{"files":[{"auth_index":"1","provider":"antigravity","email":"a@example.com","project_id":"p"},` +
				`{"auth_index":"2","provider":"claude","email":"b@example.com"}]}`))
		case "/v8/management/requests/api-call":
			reads.Add(1)
			_, _ = w.Write([]byte(`{"status_code":200,"body":` + quoteJSON(geminiSummary) + `}`))
		}
	}))
	defer remote.Close()
	proxy, err := externalproxy.Default().Add(externalproxy.Proxy{Name: "Friend", BaseURL: remote.URL, APIKey: "k", ManagementKey: "m"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = externalproxy.Default().Delete(proxy.ID) })

	h := &Handler{cfg: &config.Config{}, authManager: coreauth.NewManager(nil, nil, nil)}
	router := gin.New()
	router.GET("/t3", h.GetT3Quota)
	var body string
	for range 2 {
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/t3", nil))
		if body = recorder.Body.String(); recorder.Code != http.StatusOK {
			t.Fatalf("status = %d %s", recorder.Code, body)
		}
	}
	account := ojson.Get(body, "accounts.0")
	if ojson.Get(body, "version").Int() != 1 || ojson.Get(body, "accounts.#").Int() != 1 ||
		account.Get("label").String() != "a@example.com (Friend)" ||
		account.Get("windows.0.kind").String() != "weekly" || account.Get("windows.0.usedPercent").Float() != 25 ||
		account.Get("windows.0.resetsAt").String() != "2099-01-01T00:00:00Z" {
		t.Fatalf("body = %s", body)
	}
	if reads.Load() != 1 {
		t.Fatalf("limits were read %d times, want 1 because of the cache", reads.Load())
	}
}

func quoteJSON(text string) string {
	return `"` + strings.NewReplacer(`"`, `\"`, "\n", "", "\t", "").Replace(text) + `"`
}
