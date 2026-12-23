package externalproxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestStoreSurvivesRestartAndReloadsAccounts(t *testing.T) {
	dir := t.TempDir()
	store := &Store{}
	if err := store.Open(dir); err != nil {
		t.Fatal(err)
	}
	reloads := 0
	store.OnChange(func() {
		// The reload reads the store, so it must run without the lock.
		store.List()
		reloads++
	})
	added, err := store.Add(Proxy{Name: "Friend", BaseURL: "https://a.example", APIKey: "k", ManagementKey: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err = store.SetModels(added, []Model{{ID: "claude-x", Claude: true}}); err != nil {
		t.Fatal(err)
	}
	if err = store.SetModels(Proxy{ID: added.ID, BaseURL: "https://old.example"}, nil); err != nil {
		t.Fatal(err)
	}
	next := &Store{}
	if err = next.Open(dir); err != nil {
		t.Fatal(err)
	}
	got, err := next.Get(added.ID)
	if err != nil || got.APIKey != "k" || len(got.Models) != 1 || reloads != 2 {
		t.Fatalf("after restart = %+v, %v; reloads = %d", got, err, reloads)
	}
	info, err := os.Stat(filepath.Join(dir, fileName))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %v, %v; want 0600", info, err)
	}
	if err = next.Delete(added.ID); err != nil || len(next.List()) != 0 {
		t.Fatalf("delete = %v", err)
	}
	if !errors.Is(next.Delete(added.ID), ErrNotFound) {
		t.Fatal("deleting twice should report a missing proxy")
	}
}

func TestNormalizeBaseURL(t *testing.T) {
	for input, want := range map[string]string{
		"https://a.example/v1/":                "https://a.example",
		" https://a.example/management.html#/": "https://a.example",
		"http://10.0.0.1:8317/cpa/":            "http://10.0.0.1:8317/cpa",
		"ftp://a.example":                      "",
		"https://user:pw@a.example":            "",
		"a.example":                            "",
	} {
		if got, err := NormalizeBaseURL(input); got != want || (err != nil) != (want == "") {
			t.Errorf("%q = %q, %v; want %q", input, got, err, want)
		}
	}
}

func TestModelsAreSplitByProtocol(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-x","owned_by":"openai"},{"id":"team/claude-x","owned_by":"team"},{"id":"claude-y"}]}`))
	}))
	defer server.Close()
	models, err := FetchModels(context.Background(), Proxy{BaseURL: server.URL})
	want := []Model{{ID: "claude-y", Claude: true}, {ID: "gpt-x"}, {ID: "team/claude-x", Claude: true}}
	if err != nil || !slices.Equal(models, want) {
		t.Fatalf("models = %v, %v; want %v", models, err, want)
	}
}

func TestClientKeepsKeysOnTheConfiguredServer(t *testing.T) {
	leaked := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked = true }))
	defer other.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			http.Redirect(w, r, other.URL, http.StatusFound)
		case "/v0/management/auth-files":
			if r.Header.Get("Authorization") != "Bearer m" {
				t.Error("the seats need the management key")
			}
			_, _ = w.Write([]byte(`{"files":[{"auth_index":"1","provider":"codex","email":"a@b.c","account":"sk-secret","id_token":{"plan_type":"plus"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	proxy := Proxy{BaseURL: server.URL, APIKey: "k", ManagementKey: "m"}
	if _, err := FetchModels(context.Background(), proxy); err == nil || leaked {
		t.Fatalf("redirect was followed: err = %v, leaked = %v", err, leaked)
	}
	seats, err := FetchSeats(context.Background(), proxy)
	if err != nil || len(seats) != 1 {
		t.Fatalf("seats from an older server = %v, %v", seats, err)
	}
	if _, plan := seats[0].CodexClaims(); plan != "plus" {
		t.Fatalf("plan = %q", plan)
	}
}
