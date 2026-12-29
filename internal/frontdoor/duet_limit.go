package frontdoor

import (
	"sync"
	"time"
)

const (
	writeBudget = 60
	writeWindow = time.Hour
)

type writeLimit struct {
	mu       sync.Mutex
	admitted []time.Time
}

// take returns the first time a write can be tried again when the budget is full.
func (l *writeLimit) take(now time.Time) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	// Sample the clock inside the lock to keep the queue ordered even if two
	// callers reach admission in a different order from their timestamps.
	if n := len(l.admitted); n > 0 && now.Before(l.admitted[n-1]) {
		now = l.admitted[n-1]
	}
	expired := 0
	for _, at := range l.admitted {
		if at.Add(writeWindow).After(now) {
			break
		}
		expired++
	}
	if expired > 0 {
		l.admitted = append(l.admitted[:0], l.admitted[expired:]...)
	}
	if len(l.admitted) == writeBudget {
		return l.admitted[0].Add(writeWindow)
	}
	l.admitted = append(l.admitted, now)
	return time.Time{}
}

func isDuetWrite(name string) bool {
	switch name {
	case "backlog_comment", "backlog_create", "backlog_groom", "backlog_order", "backlog_status",
		"coordinator_start", "session_stop", "parent_send", "parent_answer":
		return true
	default:
		return false
	}
}
