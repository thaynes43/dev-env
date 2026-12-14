package keeper

import (
	"errors"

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
	codexRefreshSameToken  codexRefreshOutcome = "same_token"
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
		codexRefreshBody, codexRefreshDecode, codexRefreshMissing, codexRefreshTokenSize, codexRefreshSameToken,
		codexRefreshClaims, codexRefreshAccount, codexRefreshLifetime, codexRefreshValidation,
		codexRefreshIntentFence, codexRefreshIntentSave, codexRefreshIntentJournal,
		codexRefreshFence, codexRefreshSave, codexRefreshJournal,
	} {
		counter.WithLabelValues(string(outcome))
	}
	return counter
}
