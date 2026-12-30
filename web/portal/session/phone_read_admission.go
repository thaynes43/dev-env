package session

import (
	"errors"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	phoneReadBurst        = 4
	phoneReadInterval     = 500 * time.Millisecond
	phoneReadSessionLimit = 256
)

var errPhoneReadLimited = errors.New("phone session read limit")

type phoneReadBucket struct {
	limiter *rate.Limiter
	expiry  time.Time
}

// Admission follows validation of the sealed session to keep anonymous
// requests from filling the map. List and detail reads share the bucket.
type phoneReadAdmission struct {
	mu       sync.Mutex
	sessions map[Handle]phoneReadBucket
}

func (a *phoneReadAdmission) allow(key Handle, now, expiry time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	bucket, ok := a.sessions[key]
	if !ok || !now.Before(bucket.expiry) {
		if len(a.sessions) >= phoneReadSessionLimit {
			for id, saved := range a.sessions {
				if !now.Before(saved.expiry) {
					delete(a.sessions, id)
				}
			}
			if len(a.sessions) >= phoneReadSessionLimit {
				return false
			}
		}
		bucket = phoneReadBucket{rate.NewLimiter(rate.Every(phoneReadInterval), phoneReadBurst), expiry}
		a.sessions[key] = bucket
	}
	return bucket.limiter.AllowN(now, 1)
}
