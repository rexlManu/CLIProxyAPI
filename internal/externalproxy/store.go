// Package externalproxy manages other CLIProxyAPI servers that are used as
// separate upstream accounts. A client key only reaches one of them when its
// policy lists it, see keypolicy.ExternalAccount.
package externalproxy

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/jsonlines"
)

// fileName must not end in .json, because the credential loader reads those files as accounts.
const fileName = "external-proxies.jsonl"

// Model is one model an external proxy serves.
type Model struct {
	ID string `json:"id"`
	// Claude marks models that use the Claude protocol, see Provider.
	Claude bool `json:"claude,omitempty"`
}

// Providers are the parts of an external proxy that a policy can list on their own.
var Providers = []string{"claude", "codex", "gemini"}

// Provider returns the protocol a model is sent with. "codex" is the Responses
// protocol and serves everything that is neither Claude nor Gemini.
func (m Model) Provider() string {
	switch {
	case m.Claude:
		return "claude"
	case hasModelPrefix(m.ID, "gemini-"):
		return "gemini"
	default:
		return "codex"
	}
}

// Proxy is one external server with its credentials.
type Proxy struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	BaseURL       string    `json:"base_url"`
	APIKey        string    `json:"api_key"`
	ManagementKey string    `json:"management_key"`
	Disabled      bool      `json:"disabled,omitempty"`
	Models        []Model   `json:"models,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

var (
	// ErrNotFound reports an unknown proxy ID.
	ErrNotFound   = errors.New("external proxy not found")
	errUnreadable = errors.New("stored external proxies could not be read")
)

// Store holds the external proxies. The zero value is empty and in memory only.
type Store struct {
	mu       sync.Mutex
	path     string
	proxies  []Proxy
	broken   bool
	onChange func()
}

var defaultStore = &Store{}

// Default returns the process-wide store.
func Default() *Store { return defaultStore }

// Open loads the proxies from dir.
func (s *Store) Open(dir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.path = filepath.Join(dir, fileName)
	proxies, err := jsonlines.Read[Proxy](s.path)
	if err != nil {
		// Keep the file for repair instead of overwriting it with the next change.
		s.broken = true
		return fmt.Errorf("read %s: %w", fileName, err)
	}
	s.proxies = proxies
	return nil
}

// OnChange sets the function that reloads accounts after a change.
func (s *Store) OnChange(reload func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onChange = reload
}

// List returns all proxies ordered by creation.
func (s *Store) List() []Proxy {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.proxies)
}

// Get returns one proxy.
func (s *Store) Get(id string) (Proxy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := s.index(id); i >= 0 {
		return s.proxies[i], nil
	}
	return Proxy{}, ErrNotFound
}

func (s *Store) index(id string) int {
	return slices.IndexFunc(s.proxies, func(p Proxy) bool { return p.ID == id })
}

// Add stores a new proxy and returns it with its ID.
func (s *Store) Add(proxy Proxy) (Proxy, error) {
	var id [6]byte
	if _, err := rand.Read(id[:]); err != nil {
		return Proxy{}, fmt.Errorf("create id: %w", err)
	}
	proxy.ID = hex.EncodeToString(id[:])
	proxy.CreatedAt = time.Now().UTC()
	return proxy, s.change(func(proxies []Proxy) ([]Proxy, error) { return append(proxies, proxy), nil })
}

// Update replaces the proxy with the same ID.
func (s *Store) Update(proxy Proxy) error {
	return s.change(func(proxies []Proxy) ([]Proxy, error) {
		i := s.index(proxy.ID)
		if i < 0 {
			return nil, ErrNotFound
		}
		proxies[i] = proxy
		return proxies, nil
	})
}

// SetModels stores a refreshed model list, unless the connection changed meanwhile.
func (s *Store) SetModels(checked Proxy, models []Model) error {
	current, err := s.Get(checked.ID)
	if err != nil || current.BaseURL != checked.BaseURL || current.APIKey != checked.APIKey || slices.Equal(current.Models, models) {
		return err
	}
	return s.change(func(proxies []Proxy) ([]Proxy, error) {
		if i := s.index(checked.ID); i >= 0 && proxies[i].BaseURL == checked.BaseURL && proxies[i].APIKey == checked.APIKey {
			proxies[i].Models = models
		}
		return proxies, nil
	})
}

// Delete removes a proxy.
func (s *Store) Delete(id string) error {
	return s.change(func(proxies []Proxy) ([]Proxy, error) {
		i := s.index(id)
		if i < 0 {
			return nil, ErrNotFound
		}
		return slices.Delete(proxies, i, i+1), nil
	})
}

// change saves an edited copy before it becomes active and then reloads the accounts.
func (s *Store) change(edit func([]Proxy) ([]Proxy, error)) error {
	s.mu.Lock()
	if s.broken {
		s.mu.Unlock()
		return errUnreadable
	}
	next, err := edit(slices.Clone(s.proxies))
	if err == nil && s.path != "" {
		var data []byte
		if data, err = jsonlines.Encode(next); err == nil {
			err = jsonlines.Write(s.path, data)
		}
	}
	if err != nil {
		s.mu.Unlock()
		return err
	}
	s.proxies = next
	reload := s.onChange
	s.mu.Unlock()
	if reload != nil {
		reload()
	}
	return nil
}

// NormalizeBaseURL reduces a pasted address to the server root.
func NormalizeBaseURL(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" || parsed.User != nil {
		return "", fmt.Errorf("endpoint must be an http or https address")
	}
	path := strings.TrimRight(parsed.Path, "/")
	for _, suffix := range []string{"/management.html", "/v1"} {
		path = strings.TrimSuffix(path, suffix)
	}
	return parsed.Scheme + "://" + parsed.Host + strings.TrimRight(path, "/"), nil
}

func sortModels(models []Model) {
	slices.SortFunc(models, func(a, b Model) int { return cmp.Compare(a.ID, b.ID) })
}
