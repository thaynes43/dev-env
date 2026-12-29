package keeper

import (
	"errors"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
)

type codexRefreshOutcome string

const (
	codexRefreshOK         codexRefreshOutcome = "ok"
	codexRefreshRequest    codexRefreshOutcome = "request"
	codexRefreshTimeout    codexRefreshOutcome = "timeout"
	codexRefreshCanceled   codexRefreshOutcome = "canceled"
	codexRefreshNetwork    codexRefreshOutcome = "network"
	codexRefreshHTTP1xx    codexRefreshOutcome = "http_1xx"
	codexRefreshHTTP2xx    codexRefreshOutcome = "http_2xx"
	codexRefreshHTTP3xx    codexRefreshOutcome = "http_3xx"
	codexRefreshHTTP400    codexRefreshOutcome = "http_400"
	codexRefreshHTTP401    codexRefreshOutcome = "http_401"
	codexRefreshHTTP403    codexRefreshOutcome = "http_403"
	codexRefreshHTTP429    codexRefreshOutcome = "http_429"
	codexRefreshHTTP4xx    codexRefreshOutcome = "http_4xx"
	codexRefreshHTTP5xx    codexRefreshOutcome = "http_5xx"
	codexRefreshHTTPOther  codexRefreshOutcome = "http_other"
	codexRefreshBody       codexRefreshOutcome = "body"
	codexRefreshDecode     codexRefreshOutcome = "decode"
	codexRefreshMissing    codexRefreshOutcome = "missing_token"
	codexRefreshTokenSize  codexRefreshOutcome = "token_size"
	codexRefreshClaims     codexRefreshOutcome = "claims"
	codexRefreshAccount    codexRefreshOutcome = "account"
	codexRefreshLifetime   codexRefreshOutcome = "lifetime"
	codexRefreshValidation codexRefreshOutcome = "validation"
	codexRefreshFence      codexRefreshOutcome = "fence"
	codexRefreshSave       codexRefreshOutcome = "save"
	codexRefreshJournal    codexRefreshOutcome = "journal"

	codexRefreshIntentFence   codexRefreshOutcome = "intent_fence"
	codexRefreshIntentSave    codexRefreshOutcome = "intent_save"
	codexRefreshIntentJournal codexRefreshOutcome = "intent_journal"
)

// codexAllowance names one way an accepted refresh reply differed from what this
// keeper used to require. The set is closed: the success log line carries these
// words and nothing taken from the reply. "none" means the old checks on the
// reply's members would have passed too; it does not explain an earlier failure.
type codexAllowance string

const (
	codexAllowUnknownField     codexAllowance = "unknown_field"
	codexAllowTokenTypeNotText codexAllowance = "token_type_not_text"
	codexAllowScopeNotText     codexAllowance = "scope_not_text"
	codexAllowKeptIDToken      codexAllowance = "kept_id_token"
	codexAllowKeptRefreshToken codexAllowance = "kept_refresh_token"
	codexAllowancesNone                       = "none"
)

// codexMergeRefresh applies the pinned client's rule to an accepted reply: a
// field the reply left out keeps its stored value, and a refresh token equal to
// the one sent is no change. The client keeps the stored value for absent and
// null only; for "" it aborts on an empty id_token and stores an empty
// refresh_token. The keeper is deliberately more lenient and keeps the stored
// value for "" too. It returns the ID and refresh token to store and the
// allowances used, in a fixed order.
func codexMergeRefresh(old codexRecord, got codexRefreshTokens) (id, refresh secretValue, used []codexAllowance) {
	id, refresh = got.ID, got.Refresh
	if got.UnknownField {
		used = append(used, codexAllowUnknownField)
	}
	if got.TokenTypeNotText {
		used = append(used, codexAllowTokenTypeNotText)
	}
	if got.ScopeNotText {
		used = append(used, codexAllowScopeNotText)
	}
	if id.Empty() {
		id = newSecretValue(old.Access.IDToken)
		used = append(used, codexAllowKeptIDToken)
	}
	if refresh.Empty() || refresh.Reveal() == old.Refresh.Reveal() {
		refresh = old.Refresh
		used = append(used, codexAllowKeptRefreshToken)
	}
	return id, refresh, used
}

// codexAllowanceWords renders used for the log: fixed words only.
func codexAllowanceWords(used []codexAllowance) string {
	if len(used) == 0 {
		return codexAllowancesNone
	}
	words := make([]string, len(used))
	for i, u := range used {
		words[i] = string(u)
	}
	return strings.Join(words, ",")
}

// codexRefreshAttemptError holds a fixed reason and a keeper-authored error.
// Provider, HTTP and journal errors must never be placed in cause.
type codexRefreshAttemptError struct {
	reason codexRefreshOutcome
	cause  error
}

func (e codexRefreshAttemptError) Error() string {
	if e.cause == nil {
		return errCodexRefresh.Error()
	}
	return e.cause.Error()
}

func (e codexRefreshAttemptError) Unwrap() error { return e.cause }

func codexRefreshReason(err error) codexRefreshOutcome {
	var attempt codexRefreshAttemptError
	if errors.As(err, &attempt) {
		return attempt.reason
	}
	return ""
}

func newCodexRefreshOutcomes() *prometheus.CounterVec {
	counter := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "dev_env_keeper_codex_refresh_outcomes_total",
		Help: "Codex journaled refresh attempts, by fixed outcome. Success means the replacement was confirmed Ready before access publication.",
	}, []string{"outcome"})
	for _, outcome := range []codexRefreshOutcome{
		codexRefreshOK, codexRefreshRequest, codexRefreshTimeout, codexRefreshCanceled, codexRefreshNetwork,
		codexRefreshHTTP1xx, codexRefreshHTTP2xx, codexRefreshHTTP3xx, codexRefreshHTTP400, codexRefreshHTTP401,
		codexRefreshHTTP403, codexRefreshHTTP429, codexRefreshHTTP4xx, codexRefreshHTTP5xx, codexRefreshHTTPOther,
		codexRefreshBody, codexRefreshDecode, codexRefreshMissing, codexRefreshTokenSize,
		codexRefreshClaims, codexRefreshAccount, codexRefreshLifetime, codexRefreshValidation,
		codexRefreshIntentFence, codexRefreshIntentSave, codexRefreshIntentJournal,
		codexRefreshFence, codexRefreshSave, codexRefreshJournal,
	} {
		counter.WithLabelValues(string(outcome))
	}
	return counter
}
