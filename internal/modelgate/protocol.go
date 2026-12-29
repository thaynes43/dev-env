// Package modelgate implements the Claude Console proxy and its operator protocol.
package modelgate

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/thaynes43/dev-env/internal/tokenfile"
)

const (
	ServiceAccount = "dev-env-system/dev-env-model-gate"
	OperatorPath   = "/v1/model-gate"
	MessagesPath   = "/v1/messages"
	CountPath      = "/v1/messages/count_tokens"

	OpAuthorize = "authorize"
	OpReserve   = "reserve"
	OpSettle    = "settle"
	OpTrip      = "trip"

	AnthropicBaseURL = "ANTHROPIC_BASE_URL"
	CallTimeout      = 5 * time.Minute
	MaxInFlight      = 2
	RequestsPerMin   = 60
	TokensPerMin     = 2_256_000
	MaxInputTokens   = 1_000_000
	MaxOutputTokens  = 128_000
)

// OperatorRequest goes only over the HTTPS connection to the operator. A worker
// never supplies a session name, and an opaque reservation ID identifies settlement.
type OperatorRequest struct {
	Operation   string `json:"operation"`
	PodToken    string `json:"podToken,omitempty"`
	Model       string `json:"model,omitempty"`
	MaxOutput   int64  `json:"maxOutput,omitempty"`
	Count       bool   `json:"count,omitempty"`
	Reservation string `json:"reservation,omitempty"`
	Usage       *Usage `json:"usage,omitempty"`
}

type Authorization struct {
	Session     string    `json:"session"`
	SessionUID  string    `json:"sessionUID"`
	Models      []string  `json:"models"`
	Deadline    time.Time `json:"deadline"`
	Reservation string    `json:"reservation,omitempty"`
}

type Usage struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheWrite int64 `json:"cacheWrite"`
	CacheRead  int64 `json:"cacheRead"`
	HourWrites int64 `json:"hourWrites"`
}

func (u Usage) TotalInput() int64 { return u.Input + u.CacheWrite + u.CacheRead }

// Price is in nanodollars per token, equivalent to dollars per million tokens
// multiplied by 1000. The table uses Claude API standard global on-demand rates.
// https://platform.claude.com/docs/en/about-claude/pricing
type Price struct {
	Input, Output, FiveMinuteWrite, HourWrite, Read int64
}

func ModelPrice(model string) (Price, bool) {
	switch model {
	case "claude-opus-5-6":
		return Price{4000, 20000, 5000, 8000, 200}, true
	case "claude-sonnet-5-6":
		return Price{2000, 10000, 2500, 4000, 100}, true
	default:
		return Price{}, false
	}
}

func WorstCase(model string, maxOutput int64, count bool) (cost, tokens int64, ok bool) {
	p, ok := ModelPrice(model)
	if !ok || maxOutput < 0 || maxOutput > MaxOutputTokens || count != (maxOutput == 0) {
		return 0, 0, false
	}
	if count {
		// The token-counting endpoint is free. Its count is still rate limited.
		return 0, MaxInputTokens, true
	}
	return p.HourWrite*MaxInputTokens + p.Output*maxOutput, MaxInputTokens + maxOutput, true
}

func ActualCost(model string, maxOutput int64, count bool, u Usage) (int64, bool) {
	p, ok := ModelPrice(model)
	if !ok || u.Input < 0 || u.Input > MaxInputTokens || u.CacheWrite < 0 || u.CacheWrite > MaxInputTokens ||
		u.CacheRead < 0 || u.CacheRead > MaxInputTokens || u.TotalInput() > MaxInputTokens ||
		u.Output < 0 || u.Output > maxOutput || u.HourWrites < 0 || u.HourWrites > u.CacheWrite {
		return 0, false
	}
	if count {
		return 0, u.CacheWrite == 0 && u.CacheRead == 0 && u.Output == 0
	}
	return u.Input*p.Input + u.Output*p.Output + (u.CacheWrite-u.HourWrites)*p.FiveMinuteWrite +
		u.HourWrites*p.HourWrite + u.CacheRead*p.Read, true
}

// ParseDollars accepts a positive decimal with up to nine places, without
// rounding. Leave headroom for arithmetic on stored spending totals.
func ParseDollars(raw string) (int64, error) {
	invalid := errors.New("model budget must be a positive decimal dollar amount with up to nine decimal places")
	dollars, fraction, decimal := strings.Cut(raw, ".")
	if dollars == "" || strings.IndexFunc(dollars+fraction, func(r rune) bool { return r < '0' || r > '9' }) != -1 ||
		len(fraction) > 9 || decimal && fraction == "" {
		return 0, invalid
	}
	whole, err := strconv.ParseUint(dollars, 10, 32)
	if err != nil || whole > 1_000_000_000 {
		return 0, invalid
	}
	part, _ := strconv.ParseInt(fraction+strings.Repeat("0", 9-len(fraction)), 10, 64)
	value := int64(whole)*1_000_000_000 + part
	if value <= 0 {
		return 0, invalid
	}
	return value, nil
}

func ParseBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		strings.ContainsAny(raw, "#%") {
		return nil, errors.New("model gate requires an HTTPS base URL with only a host and optional port")
	}
	u.Path = ""
	return u, nil
}

func Enabled(path string) bool {
	value, err := tokenfile.Read(path, 5)
	return err == nil && (string(value) == "true" || string(value) == "true\n")
}
