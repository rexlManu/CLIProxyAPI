package keypolicy

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

// The files live in the auth directory. They must not end in .json, because the
// credential loader reads every .json file there as an account.
const (
	policiesFile  = "api-key-policies.jsonl"
	sharesFile    = "api-key-shares.jsonl"
	usagePrefix   = "api-key-usage-"
	usageSuffix   = ".jsonl"
	flushInterval = time.Minute
	forgetAccount = 14 * 24 * time.Hour
)

var errPoliciesUnreadable = errors.New("stored API key policies could not be read")

// Store holds policies, quota shares and usage. The zero value allows everything.
type Store struct {
	flushMu  sync.Mutex
	mu       sync.Mutex
	dir      string
	now      func() time.Time
	policies map[string]*Policy
	accounts map[string]*accountState
	usage    map[usageKey]*UsageCounts
	// picks holds the smooth round-robin credit of each key's weighted accounts.
	picks map[string]map[string]int
	// broken refuses all keys, so an unreadable file never lifts a restriction.
	broken      bool
	dirtyShares bool
	dirtyMonths map[string]bool
}

var defaultStore = NewStore()

// Default returns the process-wide store used by account selection.
func Default() *Store { return defaultStore }

// NewStore returns an empty in-memory store.
func NewStore() *Store {
	return &Store{
		now:         time.Now,
		policies:    map[string]*Policy{},
		accounts:    map[string]*accountState{},
		usage:       map[usageKey]*UsageCounts{},
		picks:       map[string]map[string]int{},
		dirtyMonths: map[string]bool{},
	}
}

// Open loads the store from dir. After a policy read error the store refuses
// every key until the file is fixed and the proxy restarts.
func (s *Store) Open(dir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dir = dir
	policies, err := readLines[Policy](filepath.Join(dir, policiesFile))
	if err == nil {
		for _, policy := range policies {
			if errValidate := policy.Validate(); errValidate != nil {
				err = errValidate
				break
			}
			s.policies[policy.ID] = &policy
		}
	}
	if err != nil {
		s.broken = true
		return fmt.Errorf("read %s: %w", policiesFile, err)
	}

	// Shares and usage are statistics. A damaged file is reported but not fatal.
	accounts, err := readLines[accountState](filepath.Join(dir, sharesFile))
	if err != nil {
		log.WithError(err).Warn("api key policies: quota shares could not be read")
	}
	for _, account := range accounts {
		if s.now().Sub(time.Unix(account.SeenAt, 0)) < forgetAccount {
			s.accounts[account.ID] = &account
		}
	}
	files, err := filepath.Glob(filepath.Join(dir, usagePrefix+"*"+usageSuffix))
	if err != nil {
		return fmt.Errorf("list usage files: %w", err)
	}
	for _, file := range files {
		rows, errRead := readLines[UsageRow](file)
		if errRead != nil {
			log.WithError(errRead).Warnf("api key policies: %s could not be read completely", filepath.Base(file))
		}
		for _, row := range rows {
			s.addUsage(usageKey{row.Day, row.Key, row.Auth, row.Model}, row.UsageCounts)
		}
	}
	return nil
}

// Run writes statistics to disk every minute until ctx ends.
func (s *Store) Run(ctx context.Context) {
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.Flush(); err != nil {
				log.WithError(err).Warn("api key policies: statistics could not be saved")
			}
		}
	}
}

// Flush writes changed quota shares and usage months to disk. Requests wait only
// while the data is encoded, not while it is written.
func (s *Store) Flush() error {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	files, err := s.encodeChanges()
	if err != nil {
		return err
	}
	for path, data := range files {
		if errWrite := writeFile(path, data); errWrite != nil {
			// Everything is encoded again on the next flush.
			s.mu.Lock()
			s.dirtyShares = true
			for name := range files {
				if month, ok := strings.CutPrefix(filepath.Base(name), usagePrefix); ok {
					s.dirtyMonths[strings.TrimSuffix(month, usageSuffix)] = true
				}
			}
			s.mu.Unlock()
			return errWrite
		}
	}
	return nil
}

func (s *Store) encodeChanges() (map[string][]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	files := map[string][]byte{}
	if s.dir == "" || s.broken {
		return files, nil
	}
	if s.dirtyShares {
		accounts := make([]*accountState, 0, len(s.accounts))
		for _, account := range s.accounts {
			accounts = append(accounts, account)
		}
		slices.SortFunc(accounts, func(a, b *accountState) int { return cmp.Compare(a.ID, b.ID) })
		data, err := encodeLines(accounts)
		if err != nil {
			return nil, err
		}
		files[filepath.Join(s.dir, sharesFile)] = data
	}
	for month := range s.dirtyMonths {
		data, err := encodeLines(s.usageRows(month, ""))
		if err != nil {
			return nil, err
		}
		files[filepath.Join(s.dir, usagePrefix+month+usageSuffix)] = data
	}
	s.dirtyShares = false
	clear(s.dirtyMonths)
	return files, nil
}

// Put validates and stores a policy, replacing the previous one. Policies of
// deleted keys stay, so a key can never outlive its rules.
func (s *Store) Put(policy Policy) error {
	if err := policy.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken {
		return errPoliciesUnreadable
	}
	next := make([]*Policy, 0, len(s.policies)+1)
	for otherID, other := range s.policies {
		if otherID != policy.ID {
			next = append(next, other)
		}
	}
	next = append(next, &policy)
	slices.SortFunc(next, func(a, b *Policy) int { return cmp.Compare(a.ID, b.ID) })
	// Save first, so a restriction is never active in memory only.
	if s.dir != "" {
		data, err := encodeLines(next)
		if err != nil {
			return err
		}
		if err = writeFile(filepath.Join(s.dir, policiesFile), data); err != nil {
			return err
		}
	}
	delete(s.picks, policy.ID)
	s.policies[policy.ID] = &policy
	return nil
}

// Policy returns the stored policy of a key id.
func (s *Store) Policy(id string) (Policy, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	policy, ok := s.policies[id]
	if !ok {
		return Policy{}, false
	}
	return *policy, true
}

// Observe records the quota headers of one account.
func (s *Store) Observe(authID, provider string, signals map[string]string, at time.Time) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	readings := parseSignals(provider, signals, at)
	if len(readings) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	account := s.accounts[authID]
	if account == nil {
		account = &accountState{ID: authID}
		s.accounts[authID] = account
	}
	account.Provider = provider
	account.SeenAt = max(account.SeenAt, at.Unix())
	for _, r := range readings {
		if state := account.Windows[r.window]; state != nil {
			state.observe(r, at)
			continue
		}
		// The first reading is only a baseline. Nobody knows who used it.
		account.Windows[r.window] = &windowState{Used: r.used, ResetAt: r.resetAt, SeenAt: at.Unix()}
	}
	s.dirtyShares = true
}

// HandleUsage implements usage.Plugin.
func (s *Store) HandleUsage(_ context.Context, record usage.Record) {
	if record.AuthID == "" {
		return
	}
	keyID := ""
	if record.APIKey != "" {
		keyID = KeyID(record.APIKey)
	}
	counts := countsFromRecord(record)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if cost := counts.cost(record.Model); cost > 0 && s.accounts[record.AuthID] != nil {
		for _, state := range s.accounts[record.AuthID].Windows {
			if state != nil {
				// Requests without a client key keep their own bucket, so other keys do not pay for them.
				state.addCost(keyID, cost, now)
			}
		}
		s.dirtyShares = true
	}
	if keyID == "" {
		return
	}
	day := now.UTC().Format(time.DateOnly)
	s.addUsage(usageKey{day, keyID, record.AuthID, record.Model}, counts)
	s.dirtyMonths[day[:len("2006-01")]] = true
}

func (s *Store) addUsage(key usageKey, counts UsageCounts) {
	total := s.usage[key]
	if total == nil {
		total = &UsageCounts{}
		s.usage[key] = total
	}
	total.add(counts)
}

// Usage returns all rows from the given UTC day (YYYY-MM-DD) onwards.
func (s *Store) Usage(since string) []UsageRow {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usageRows("", since)
}

func (s *Store) usageRows(month, since string) []UsageRow {
	rows := []UsageRow{}
	for key, counts := range s.usage {
		if strings.HasPrefix(key.day, month) && key.day >= since {
			rows = append(rows, UsageRow{Day: key.day, Key: key.key, Auth: key.auth, Model: key.model, UsageCounts: *counts})
		}
	}
	slices.SortFunc(rows, func(a, b UsageRow) int {
		return cmp.Or(cmp.Compare(a.Day, b.Day), cmp.Compare(a.Key, b.Key), cmp.Compare(a.Auth, b.Auth), cmp.Compare(a.Model, b.Model))
	})
	return rows
}

func readLines[T any](path string) ([]T, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	var out []T
	reader := bufio.NewReader(file)
	for {
		line, errRead := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var value T
			decoder := json.NewDecoder(bytes.NewReader(line))
			// A misspelled policy field must fail instead of lifting a restriction.
			decoder.DisallowUnknownFields()
			if err = decoder.Decode(&value); err != nil {
				return out, err
			}
			// Records joined on one line must not be dropped silently.
			if _, err = decoder.Token(); !errors.Is(err, io.EOF) {
				return out, fmt.Errorf("unexpected data after record %d", len(out)+1)
			}
			out = append(out, value)
		}
		if errors.Is(errRead, io.EOF) {
			return out, nil
		}
		if errRead != nil {
			return out, errRead
		}
	}
}

func encodeLines[T any](values []T) ([]byte, error) {
	var data bytes.Buffer
	for _, value := range values {
		line, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("encode line: %w", err)
		}
		data.Write(line)
		data.WriteByte('\n')
	}
	return data.Bytes(), nil
}

func writeFile(path string, data []byte) error {
	if err := misc.WriteFileAtomic(path, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	return nil
}
