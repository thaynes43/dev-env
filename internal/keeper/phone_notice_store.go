package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	kjson "sigs.k8s.io/json"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const (
	PhoneNoticeConfigMap = "dev-env-phone-notices"
	phoneNoticeDataKey   = "notices.json"
	phoneNoticeDailyMax  = 5
	phoneNoticeWindow    = 24 * time.Hour
	phoneNoticeRetention = 40 * 24 * time.Hour

	// Leave room below Kubernetes' ConfigMap limit even after every entry
	// receives its sent timestamp.
	phoneNoticeMaxEntries = 4096
)

var (
	ErrPhoneNoticeRate  = errors.New("phone notice rate limit reached")
	errPhoneNoticeStore = errors.New("phone notice store unavailable")
)

// PhoneNoticeStore uses an uncached reader and updates only the GitOps-created
// object, with the resourceVersion read alongside its contents. The operator
// appends entries. The keeper leader records delivery and prunes sent entries.
type PhoneNoticeStore struct {
	Namespace string
	Reader    client.Reader
	Writer    client.Writer
}

type phoneNoticeRecord struct {
	AddedAt  time.Time `json:"addedAt"`
	StoredAt time.Time `json:"storedAt"`
	SentAt   time.Time `json:"sentAt,omitzero"`
}

type phoneNoticeLedger map[string]phoneNoticeRecord

func (s PhoneNoticeStore) load(ctx context.Context) (*corev1.ConfigMap, phoneNoticeLedger, error) {
	if s.Namespace == "" {
		return nil, nil, errPhoneNoticeStore
	}
	var cm corev1.ConfigMap
	if err := s.Reader.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: PhoneNoticeConfigMap}, &cm); err != nil {
		return nil, nil, err
	}
	if cm.ResourceVersion == "" || cm.DeletionTimestamp != nil || (cm.Immutable != nil && *cm.Immutable) ||
		len(cm.Data) != 1 || len(cm.BinaryData) != 0 {
		return nil, nil, errPhoneNoticeStore
	}
	var entries phoneNoticeLedger
	strict, err := kjson.UnmarshalStrict([]byte(cm.Data[phoneNoticeDataKey]), &entries)
	if err != nil || len(strict) != 0 || entries == nil || len(entries) > phoneNoticeMaxEntries {
		return nil, nil, errPhoneNoticeStore
	}
	for id, entry := range entries {
		if !apiv1.ValidPhoneNoticeID(id) || !phoneNoticeUTC(entry.StoredAt) || !phoneNoticeUTC(entry.AddedAt) ||
			entry.AddedAt.Before(entry.StoredAt.Add(-apiv1.PhoneNoticeMaxAge)) ||
			entry.AddedAt.After(entry.StoredAt.Add(apiv1.PhoneNoticeClockSkew)) ||
			(!entry.SentAt.IsZero() && (!phoneNoticeUTC(entry.SentAt) || entry.SentAt.Before(entry.StoredAt))) {
			return nil, nil, errPhoneNoticeStore
		}
	}
	return &cm, entries, nil
}

func phoneNoticeUTC(t time.Time) bool {
	_, offset := t.Zone()
	return !t.IsZero() && offset == 0
}

func (s PhoneNoticeStore) save(ctx context.Context, cm *corev1.ConfigMap, entries phoneNoticeLedger) error {
	raw, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	cm.Data[phoneNoticeDataKey] = string(raw)
	return s.Writer.Update(ctx, cm)
}

// Enqueue appends a validated request. Rate limiting uses the operator's time,
// not the app's timestamp. A conflict rechecks the ID and cap on a fresh read.
func (s PhoneNoticeStore) Enqueue(ctx context.Context, id string, addedAt, now time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, noticeStoreTimeout)
	defer cancel()
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cm, entries, err := s.load(ctx)
		if err != nil {
			return err
		}
		if _, exists := entries[id]; exists {
			return nil
		}
		recent := 0
		for _, entry := range entries {
			if entry.StoredAt.After(now.Add(-phoneNoticeWindow)) {
				recent++
			}
		}
		if recent >= phoneNoticeDailyMax {
			return ErrPhoneNoticeRate
		}
		if len(entries) >= phoneNoticeMaxEntries {
			return errPhoneNoticeStore
		}
		entries[id] = phoneNoticeRecord{AddedAt: addedAt.UTC(), StoredAt: now.UTC()}
		return s.save(ctx, cm, entries)
	})
}
