package apiserver

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"golang.org/x/time/rate"
	"k8s.io/apimachinery/pkg/types"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

type confinedRequestLimiter struct {
	mu      sync.Mutex
	pods    map[types.UID]confinedRequests
	sweepAt time.Time
}

type confinedRequests struct {
	heartbeat, outcome, create, child, other, list, publish *rate.Limiter
	lastSeen                                                time.Time
}

func (s *Server) limitConfinedRequest(w http.ResponseWriter, c *caller, r *http.Request) error {
	if c.kind != kindConfined {
		return nil
	}
	if r.Method == http.MethodGet {
		switch r.Pattern {
		case apiv1.SessionsPath, apiv1.InboxPath, apiv1.ParentNotesPath:
		default:
			return nil
		}
	}
	if c.pod == nil || c.pod.UID == "" {
		return confinedDenied()
	}

	now := s.now()
	limiter := &s.confinedRequests
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	if !now.Before(limiter.sweepAt) {
		for uid, entry := range limiter.pods {
			if now.Sub(entry.lastSeen) >= time.Minute {
				delete(limiter.pods, uid)
			}
		}
		limiter.sweepAt = now.Add(time.Minute)
	}
	if limiter.pods == nil {
		limiter.pods = make(map[types.UID]confinedRequests)
	}
	entry, known := limiter.pods[c.pod.UID]
	if !known && len(limiter.pods) >= 256 {
		return tooManyRequests("confined request capacity is full")
	}
	bucket, interval, burst := &entry.other, time.Second, 16
	switch {
	case r.Method == http.MethodGet:
		bucket, interval, burst = &entry.list, 5*time.Second, 4
	case r.Pattern == apiv1.SessionPublishPattern:
		bucket, interval, burst = &entry.publish, 10*time.Second, 6
	case r.Pattern == apiv1.SessionsPath+"/{name}/heartbeat":
		bucket, interval, burst = &entry.heartbeat, protocol.ConfinedHeartbeatInterval, 4
	case r.Pattern == apiv1.SessionsPath+"/{name}/outcome":
		bucket, interval, burst = &entry.outcome, 5*time.Second, 2
	case r.Pattern == apiv1.SessionsPath:
		bucket, interval, burst = &entry.create, 5*time.Second, 16
	case r.Pattern == apiv1.SessionsPath+"/{name}/messages", r.Pattern == apiv1.SessionsPath+"/{name}/resume", r.Pattern == apiv1.SessionsPath+"/{name}/suspend":
		bucket, interval, burst = &entry.child, time.Second, 32
	}
	if *bucket == nil {
		*bucket = rate.NewLimiter(rate.Every(interval), burst)
	}
	if !(*bucket).AllowN(now, 1) {
		w.Header().Set("Retry-After", strconv.Itoa(int(interval/time.Second)))
		return tooManyRequests("the confined pod is sending requests too quickly")
	}
	entry.lastSeen = now
	limiter.pods[c.pod.UID] = entry
	return nil
}
