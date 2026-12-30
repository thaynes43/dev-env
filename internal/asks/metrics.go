package asks

import (
	"errors"

	"github.com/prometheus/client_golang/prometheus"
)

// MetricNearLimit counts create attempts that saw a bound at or above 80 percent.
const MetricNearLimit = "dev_env_asks_near_limit_total"

// Limit scopes reported by MetricNearLimit and LimitError.
const (
	LimitOpen               = "open"
	LimitRequester          = "requester"
	LimitNamespace          = "namespace"
	LimitOpenGrant          = "open-grant"
	LimitOpenGrantNamespace = "open-grant-namespace"
)

// NearLimit is the create-time observation. The operator registers it on its
// metrics registry when --enable-asks is set.
var NearLimit = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: MetricNearLimit,
	Help: "Ask creates that observed a count at or above 80 percent of an ask bound. The scope label is open, requester, namespace, open-grant, or open-grant-namespace.",
}, []string{"scope"})

const MetricClosed = "dev_env_asks_closed_total"

// Closed counts successful operator withdrawals by reason.
var Closed = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: MetricClosed,
	Help: "Asks withdrawn by the operator, by reason.",
}, []string{"reason"})

// RegisterMetrics registers the Ask metrics. A second registration is success.
func RegisterMetrics(r prometheus.Registerer) error {
	if r == nil {
		return ErrUnavailable
	}
	for _, metric := range []prometheus.Collector{NearLimit, Closed} {
		if err := r.Register(metric); err != nil {
			var already prometheus.AlreadyRegisteredError
			if !errors.As(err, &already) {
				return err
			}
		}
	}
	return nil
}

func atEighty(count, limit int64) bool {
	return limit > 0 && count*100 >= limit*80
}
