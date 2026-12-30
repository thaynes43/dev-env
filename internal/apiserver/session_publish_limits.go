package apiserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/thaynes43/dev-env/api/v1alpha1"
)

const (
	duetPublishAttemptLimit = 30
	duetPublishHourLimit    = 6
	duetPublishRunLimit     = 12
	// A confined Session has at most three hours from its creation. Retain
	// all its charges for longer than that, even when the hourly limit resets.
	duetPublishRetention = 4 * time.Hour
)

type duetPublishCharge struct {
	Run string    `json:"run"`
	At  time.Time `json:"at"`
}

// Reserve one attempt before any GitHub read, independently of the publish
// charge. The same resourceVersion check covers cooperating replicas.
func (s *Server) recordPublishAttempt(ctx context.Context) error {
	for range duetLedgerRetries {
		cm, ledger, err := s.readDuetLedger(ctx)
		if err != nil {
			return err
		}
		if now := s.now().UTC(); now.After(ledger.Clock) {
			ledger.Clock = now
		}
		ledger.PublishAttempts = slices.DeleteFunc(ledger.PublishAttempts, func(at time.Time) bool {
			return ledger.Clock.Sub(at) >= time.Hour
		})
		if len(ledger.PublishAttempts) >= duetPublishAttemptLimit {
			return tooManyRequests("Claude Duet can send at most %d publish attempts to GitHub per hour", duetPublishAttemptLimit)
		}
		ledger.PublishAttempts = append(ledger.PublishAttempts, ledger.Clock)
		if err := s.writeDuetLedger(ctx, cm, ledger); apierrors.IsConflict(err) {
			continue
		} else if err != nil {
			return duetLedgerUnavailable("could not confirm the publish attempt")
		}
		return nil
	}
	return duetLedgerUnavailable("is busy")
}

func (s *Server) chargePublish(ctx context.Context, c *caller, fence publishFence) error {
	for range duetLedgerRetries {
		cm, ledger, err := s.readDuetLedger(ctx)
		if err != nil {
			return err
		}
		if err := s.authorizePublishWrite(ctx, c, fence); err != nil {
			return err
		}
		if now := s.now().UTC(); now.After(ledger.Clock) {
			ledger.Clock = now
		}
		sum := sha256.Sum256([]byte(string(c.session.UID) + "\x00" + fence.run))
		run := hex.EncodeToString(sum[:])
		ledger.Publishes = slices.DeleteFunc(ledger.Publishes, func(ch duetPublishCharge) bool {
			return ledger.Clock.Sub(ch.At) >= duetPublishRetention
		})
		inHour, inRun := 0, 0
		for _, ch := range ledger.Publishes {
			if ledger.Clock.Sub(ch.At) < time.Hour {
				inHour++
			}
			if ch.Run == run {
				inRun++
			}
		}
		if inHour >= duetPublishHourLimit {
			return tooManyRequests("Claude Duet can publish at most %d times per hour", duetPublishHourLimit)
		}
		if inRun >= duetPublishRunLimit {
			return tooManyRequests("this Claude Duet session can publish at most %d times per run", duetPublishRunLimit)
		}
		ledger.Publishes = append(ledger.Publishes, duetPublishCharge{Run: run, At: ledger.Clock})
		if err := s.writeDuetLedger(ctx, cm, ledger); apierrors.IsConflict(err) {
			continue
		} else if err != nil {
			// A lost acknowledgement may have spent a charge. Do not make
			// GitHub calls in that case.
			return duetLedgerUnavailable("could not confirm the publish charge")
		}
		return nil
	}
	return duetLedgerUnavailable("is busy")
}

func publishRun(s *v1alpha1.AgentSession) string {
	return s.Annotations[v1alpha1.AnnotationDuetRun]
}
