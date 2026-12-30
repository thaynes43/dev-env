package apiserver

import (
	"errors"
	"net/http"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const modelClockTolerance = 5 * time.Second

type modelClockKey struct{}

type modelClockTransport struct{ http.RoundTripper }

func (t modelClockTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	reply, err := t.RoundTripper.RoundTrip(req)
	if stamp, ok := req.Context().Value(modelClockKey{}).(*time.Time); ok && err == nil {
		*stamp, _ = http.ParseTime(reply.Header.Get("Date"))
	}
	return reply, err
}

// NewModelLedgerReader captures the Kubernetes API's timestamp from the same
// live GET as the ledger resourceVersion. A replica's own wall clock cannot
// move the shared ledger or open a new billing period.
func NewModelLedgerReader(cfg *rest.Config, scheme *runtime.Scheme) (client.Reader, error) {
	cfg = rest.CopyConfig(cfg)
	cfg.Wrap(func(rt http.RoundTripper) http.RoundTripper { return modelClockTransport{rt} })
	return client.New(cfg, client.Options{Scheme: scheme})
}

func (s *Server) modelLedgerTime(l modelLedger, apiTime time.Time) (time.Time, error) {
	now := s.now().UTC()
	if s.ModelGate.LedgerReader == nil && s.Now != nil {
		apiTime = now // Fixtures using a fake Kubernetes client.
	}
	if apiTime.IsZero() || now.Sub(apiTime).Abs() > modelClockTolerance || l.Clock.Sub(apiTime) > modelClockTolerance {
		s.Log.Error(errors.New("missing or inconsistent Kubernetes API time"), "Claude Duet model ledger paused by clock check",
			"replicaClock", now, "kubernetesClock", apiTime, "ledgerClock", l.Clock)
		return time.Time{}, modelLedgerUnavailable()
	}
	return apiTime.UTC(), nil
}
