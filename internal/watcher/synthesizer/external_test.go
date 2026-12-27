package synthesizer

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/externalproxy"
)

func TestExternalProxyHasOneAccountPerProtocol(t *testing.T) {
	store := externalproxy.Default()
	proxy, err := store.Add(externalproxy.Proxy{
		Name: "Friend", BaseURL: "https://friend.example", APIKey: "k", ManagementKey: "m",
		Models: []externalproxy.Model{{ID: "claude-x", Claude: true}, {ID: "gpt-x"}, {ID: "grok-x"}, {ID: "gemini-x"}, {ID: "team/gemini-y"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Delete(proxy.ID) })

	want := map[string]struct {
		baseURL string
		models  int
	}{
		"claude": {proxy.BaseURL, 1}, "codex": {proxy.BaseURL + "/v1", 2}, "gemini": {proxy.BaseURL, 2},
	}
	auths := synthesizeExternalProxies(time.Now())
	if len(auths) != len(want) {
		t.Fatalf("got %d accounts, want %d", len(auths), len(want))
	}
	for _, auth := range auths {
		expected := want[auth.Provider]
		if auth.ID != "external:"+proxy.ID+":"+auth.Provider || auth.Attributes["base_url"] != expected.baseURL {
			t.Errorf("account %s uses %s, want %s", auth.ID, auth.Attributes["base_url"], expected.baseURL)
		}
		if got := len(ExternalModelIDs(proxy, auth.Provider)); got != expected.models {
			t.Errorf("%s has %d models, want %d", auth.Provider, got, expected.models)
		}
	}
}
