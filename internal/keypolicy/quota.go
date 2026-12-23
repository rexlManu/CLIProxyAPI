package keypolicy

import (
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	// Accounts without a recent reading are disabled, signed out or deleted, so
	// they are left out of averages while other accounts still report.
	freshReading = 30 * time.Minute
	// Response headers round differently than the usage endpoint. Only a larger
	// drop inside one window means that the provider lowered the usage.
	usageNoise = 2.0
	// Providers count usage before the proxy knows the tokens of a long request,
	// so an increase waits this long for its cost before it counts as outside usage.
	costDelay = 10 * time.Minute
)

var windowPeriods = [windowCount]time.Duration{5 * time.Hour, 7 * 24 * time.Hour}

// windowState is the last known usage of one quota window and its split by client key.
type windowState struct {
	Used    float64 `json:"used"`
	ResetAt int64   `json:"reset_at"`
	SeenAt  int64   `json:"seen_at"`
	// Shares is the part of Used attributed to each key, in percent of the window.
	Shares map[string]float64 `json:"shares,omitempty"`
	// Pending is the token cost of each key since Used last increased.
	Pending map[string]float64 `json:"pending,omitempty"`
	// Unassigned is an increase since UnassignedAt that had no cost yet.
	Unassigned   float64 `json:"unassigned,omitempty"`
	UnassignedAt int64   `json:"unassigned_at,omitempty"`
}

type accountState struct {
	ID       string                    `json:"id"`
	Provider string                    `json:"provider"`
	SeenAt   int64                     `json:"seen_at"`
	Windows  [windowCount]*windowState `json:"windows"`
}

type reading struct {
	window  window
	used    float64
	resetAt int64
}

// current returns the usage that counts now. A window past its reset is empty.
func (s *windowState) current(now time.Time) (used float64, ok bool) {
	if s == nil {
		return 0, false
	}
	if now.Unix() >= s.ResetAt {
		return 0, true
	}
	return s.Used, true
}

func (s *windowState) share(keyID string, now time.Time) float64 {
	if s == nil || now.Unix() >= s.ResetAt {
		return 0
	}
	return s.Shares[keyID]
}

// observe applies a reading and splits the increase among keys by pending cost.
func (s *windowState) observe(r reading, at time.Time) {
	if at.Unix() < s.SeenAt {
		return
	}
	sameWindow := math.Abs(float64(r.resetAt-s.ResetAt)) < windowPeriods[r.window].Seconds()/2
	if !sameWindow {
		// addCost moves SeenAt to the reset once it starts counting for the new window.
		if s.SeenAt < s.ResetAt {
			s.Pending = nil
		}
		s.Shares = nil
		s.Used = 0
		s.Unassigned = 0
	}
	s.SeenAt, s.ResetAt = at.Unix(), r.resetAt
	if s.Unassigned > 0 && at.Sub(time.Unix(s.UnassignedAt, 0)) > costDelay {
		s.Unassigned = 0
	}
	increase := r.used - s.Used
	if increase < -usageNoise {
		s.Used = r.used
		s.Unassigned = 0
		s.capShares()
		return
	}
	if increase > 0 {
		s.Used = r.used
		if s.Unassigned == 0 {
			s.UnassignedAt = at.Unix()
		}
		s.Unassigned += increase
	}
	if s.Unassigned > 0 {
		s.attribute()
	}
}

// attribute assigns the open increase to the keys that caused cost since the last one.
func (s *windowState) attribute() {
	total := 0.0
	for _, cost := range s.Pending {
		total += cost
	}
	if total <= 0 {
		return
	}
	if s.Shares == nil {
		s.Shares = make(map[string]float64, len(s.Pending))
	}
	for key, cost := range s.Pending {
		s.Shares[key] += s.Unassigned * cost / total
	}
	s.Pending = nil
	s.Unassigned = 0
}

// capShares keeps the sum of all shares at or below the account usage.
func (s *windowState) capShares() {
	total := 0.0
	for _, share := range s.Shares {
		total += share
	}
	if total <= s.Used {
		return
	}
	for key := range s.Shares {
		s.Shares[key] *= s.Used / total
	}
}

func (s *windowState) addCost(keyID string, cost float64, at time.Time) {
	if at.Unix() >= s.ResetAt && s.SeenAt < s.ResetAt {
		// First cost after the reset: cost from the old window no longer counts.
		s.Pending = nil
		s.Shares = nil
		s.Used = 0
		s.Unassigned = 0
		s.SeenAt = s.ResetAt
	}
	if s.Unassigned > 0 && at.Sub(time.Unix(s.UnassignedAt, 0)) <= costDelay {
		// The cost arrived in time. Keep the increase for the next reading.
		s.UnassignedAt = at.Unix()
	}
	if s.Pending == nil {
		s.Pending = make(map[string]float64)
	}
	s.Pending[keyID] += cost
}

// QuotaReading is the usage of one quota window in percent.
type QuotaReading struct {
	Window  string  `json:"window"`
	Used    float64 `json:"used"`
	ResetAt int64   `json:"reset_at"`
}

// ReadQuota returns the 5-hour and weekly usage from quota response headers.
func ReadQuota(provider string, signals map[string]string, at time.Time) []QuotaReading {
	out := []QuotaReading{}
	for _, r := range parseSignals(provider, signals, at) {
		out = append(out, QuotaReading{Window: windowNames[r.window], Used: r.used, ResetAt: r.resetAt})
	}
	return out
}

// parseSignals reads the 5-hour and weekly windows from quota response headers.
func parseSignals(provider string, signals map[string]string, at time.Time) []reading {
	headers := make(map[string]string, len(signals))
	for name, value := range signals {
		headers[strings.ToLower(name)] = strings.TrimSpace(value)
	}
	var out []reading
	add := func(w window, usedText string, scale float64, resetText, afterText string) {
		used, err := strconv.ParseFloat(usedText, 64)
		if err != nil || math.IsNaN(used) || math.IsInf(used, 0) || used < 0 {
			return
		}
		for _, existing := range out {
			if existing.window == w {
				return
			}
		}
		reset, errReset := strconv.ParseInt(resetText, 10, 64)
		if errReset != nil {
			if parsed, errParse := time.Parse(time.RFC3339, resetText); errParse == nil {
				reset = parsed.Unix()
			} else if after, errAfter := strconv.ParseInt(afterText, 10, 64); errAfter == nil && after >= 0 {
				reset = at.Unix() + after
			}
		}
		if reset <= at.Unix() {
			return
		}
		out = append(out, reading{window: w, used: min(used*scale, 100), resetAt: reset})
	}
	switch provider {
	case "claude":
		const prefix = "anthropic-ratelimit-unified-"
		add(fiveHour, headers[prefix+"5h-utilization"], 100, headers[prefix+"5h-reset"], "")
		add(weekly, headers[prefix+"7d-utilization"], 100, headers[prefix+"7d-reset"], "")
	case "codex":
		for _, name := range []string{"primary", "secondary"} {
			prefix := "x-codex-" + name + "-"
			minutes, err := strconv.ParseFloat(headers[prefix+"window-minutes"], 64)
			if err != nil || minutes <= 0 {
				continue
			}
			w := weekly
			if minutes <= 24*60 {
				w = fiveHour
			}
			add(w, headers[prefix+"used-percent"], 1, headers[prefix+"reset-at"], headers[prefix+"reset-after-seconds"])
		}
	}
	return out
}
