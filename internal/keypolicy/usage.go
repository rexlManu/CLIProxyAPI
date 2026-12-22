package keypolicy

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// UsageRow is the usage of one key on one account and model during one UTC day.
type UsageRow struct {
	Day   string `json:"day"`
	Key   string `json:"key"`
	Auth  string `json:"auth"`
	Model string `json:"model"`
	UsageCounts
}

// UsageCounts holds non-overlapping token counts.
type UsageCounts struct {
	Requests   int64 `json:"requests"`
	Failed     int64 `json:"failed,omitempty"`
	Input      int64 `json:"input,omitempty"`
	CacheRead  int64 `json:"cache_read,omitempty"`
	CacheWrite int64 `json:"cache_write,omitempty"`
	Output     int64 `json:"output,omitempty"`
	// Other counts tokens the provider reported without saying what they were.
	Other int64 `json:"other,omitempty"`
}

type usageKey struct{ day, key, auth, model string }

func (c *UsageCounts) add(other UsageCounts) {
	c.Requests += other.Requests
	c.Failed += other.Failed
	c.Input += other.Input
	c.CacheRead += other.CacheRead
	c.CacheWrite += other.CacheWrite
	c.Output += other.Output
	c.Other += other.Other
}

func countsFromRecord(record usage.Record) UsageCounts {
	tokens := record.Detail.TokenBreakdown
	counts := UsageCounts{
		Requests:   1,
		Input:      tokens.Input.UncachedTokens,
		CacheRead:  tokens.Input.CacheReadTokens,
		CacheWrite: tokens.Input.CacheWriteTokens,
		Output:     tokens.Output.TotalTokens,
		Other:      tokens.UnclassifiedTokens,
	}
	if record.Failed {
		counts.Failed = 1
	}
	return counts
}

// cost weighs tokens roughly like the providers price them. Only the ratio
// between keys on the same account matters, so exact prices are not needed.
func (c UsageCounts) cost(model string) float64 {
	tokens := float64(c.Input+c.Other) + 0.1*float64(c.CacheRead) + 1.25*float64(c.CacheWrite) + 5*float64(c.Output)
	model = strings.ToLower(model)
	switch {
	case strings.Contains(model, "haiku"), strings.Contains(model, "mini"):
		return tokens * 0.2
	case strings.Contains(model, "sonnet"):
		return tokens * 0.6
	case strings.Contains(model, "fable"):
		return tokens * 2
	default:
		return tokens
	}
}
