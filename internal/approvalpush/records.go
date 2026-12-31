// Package approvalpush stores sealed home approval subscriptions and implements
// Web Push delivery. The operator needs the sealing public key; only the
// keeper needs either private key.
package approvalpush

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/tokenfile"
)

const (
	ConfigMapName = "dev-env-approval-push"
	MaxPhones     = 3
	slotPrefix    = "v1-"
	maxSealed     = 8192
)

var (
	ErrUnavailable = errors.New("approval push subscriptions unavailable")
	ErrFull        = errors.New("approval push phone limit reached")
)

// Principal names the one person who may sign up a phone. The configuration is
// public, so it holds a digest of the identity provider's random user ID.
type Principal struct {
	Issuer        string
	SubjectSHA256 string
}

// SubjectSHA256 is the lower-case hex digest used in configuration.
func SubjectSHA256(subject string) string {
	sum := sha256.Sum256([]byte(subject))
	return hex.EncodeToString(sum[:])
}

func (p Principal) Valid() bool {
	raw, err := hex.DecodeString(p.SubjectSHA256)
	return err == nil && len(raw) == sha256.Size && p.SubjectSHA256 == strings.ToLower(p.SubjectSHA256) &&
		apiv1.ValidPushPrincipal(p.Issuer, p.SubjectSHA256)
}

func (p Principal) Is(issuer, subject string) bool {
	return p.Valid() && p.Issuer == issuer && p.SubjectSHA256 == SubjectSHA256(subject)
}

func (p Principal) Matches(r apiv1.ApprovalPushRequest) bool {
	return p.Is(r.Issuer, r.Subject)
}

func LoadSealingKey(path string) (hpke.PublicKey, error) {
	raw, err := tokenfile.Read(path, 256)
	if err != nil {
		return nil, ErrUnavailable
	}
	b, ok := apiv1.DecodePushBase64(strings.TrimSpace(string(raw)))
	if !ok {
		return nil, ErrUnavailable
	}
	key, err := ecdh.X25519().NewPublicKey(b)
	if err != nil {
		return nil, ErrUnavailable
	}
	// Reject low-order points at startup, even before a phone signs up.
	pub, err := hpke.NewDHKEMPublicKey(key)
	if err != nil {
		return nil, ErrUnavailable
	}
	if _, _, err := hpke.NewSender(pub, hpke.HKDFSHA256(), hpke.AES256GCM(), nil); err != nil {
		return nil, ErrUnavailable
	}
	return pub, nil
}

func binding(id string) []byte { return []byte("dev-env approval push subscription v1:" + id) }

func seal(key hpke.PublicKey, r apiv1.ApprovalPushRequest) (string, error) {
	if key == nil || !r.Valid() || r.Subscription == nil {
		return "", ErrUnavailable
	}
	body, err := json.Marshal(r)
	if err != nil {
		return "", ErrUnavailable
	}
	box, err := hpke.Seal(key, hpke.HKDFSHA256(), hpke.AES256GCM(), binding(r.PhoneID), body)
	if err != nil {
		return "", ErrUnavailable
	}
	return base64.RawURLEncoding.EncodeToString(box), nil
}

func Open(key hpke.PrivateKey, id, value string) (apiv1.ApprovalPushRequest, error) {
	var r apiv1.ApprovalPushRequest
	if key == nil || !apiv1.ValidPushPhoneID(id) || len(value) > maxSealed {
		return r, ErrUnavailable
	}
	box, ok := apiv1.DecodePushBase64(value)
	if !ok {
		return r, ErrUnavailable
	}
	raw, err := hpke.Open(key, hpke.HKDFSHA256(), hpke.AES256GCM(), binding(id), box)
	if err != nil {
		return r, ErrUnavailable
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&r) != nil || !r.Valid() || r.Subscription == nil || r.PhoneID != id {
		return apiv1.ApprovalPushRequest{}, ErrUnavailable
	}
	return r, nil
}

// Store only gets and updates the named ConfigMap, using its resourceVersion.
// Actor checks happen before either the operator or the keeper calls the store.
type Store struct {
	Reader    client.Reader
	Writer    client.Writer
	Namespace string
}

func (s Store) load(ctx context.Context) (*corev1.ConfigMap, error) {
	var cm corev1.ConfigMap
	if s.Reader == nil || s.Namespace == "" ||
		s.Reader.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: ConfigMapName}, &cm) != nil ||
		len(cm.Data) > MaxPhones || len(cm.BinaryData) != 0 {
		return nil, ErrUnavailable
	}
	for slot, box := range cm.Data {
		id, ok := strings.CutPrefix(slot, slotPrefix)
		if !ok || !apiv1.ValidPushPhoneID(id) || len(box) == 0 || len(box) > maxSealed {
			return nil, ErrUnavailable
		}
	}
	return &cm, nil
}

func (s Store) Slots(ctx context.Context) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cm, err := s.load(ctx)
	if err != nil {
		return nil, err
	}
	slots := make(map[string]string, len(cm.Data))
	for slot, box := range cm.Data {
		slots[strings.TrimPrefix(slot, slotPrefix)] = box
	}
	return slots, nil
}

func (s Store) Save(ctx context.Context, key hpke.PublicKey, r apiv1.ApprovalPushRequest) error {
	if !r.Valid() {
		return ErrUnavailable
	}
	value := ""
	if r.Subscription != nil {
		var err error
		value, err = seal(key, r)
		if err != nil {
			return err
		}
	}
	return s.change(ctx, r.PhoneID, value, "")
}

// RemoveExpired deletes only the exact ciphertext that produced a 404 or 410.
// An operator re-signup during a send wins over the stale delivery result.
func (s Store) RemoveExpired(ctx context.Context, id, observed string) error {
	if !apiv1.ValidPushPhoneID(id) || observed == "" {
		return ErrUnavailable
	}
	return s.change(ctx, id, "", observed)
}

func (s Store) change(ctx context.Context, id, value, observed string) error {
	if s.Writer == nil || len(value) > maxSealed {
		return ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	slot := slotPrefix + id
	for range 3 {
		cm, err := s.load(ctx)
		if err != nil {
			return err
		}
		current := cm.Data[slot]
		if value == "" {
			if current == "" || (observed != "" && observed != current) {
				return nil
			}
			delete(cm.Data, slot)
		} else {
			if len(cm.Data) == MaxPhones && current == "" {
				return ErrFull
			}
			if cm.Data == nil {
				cm.Data = make(map[string]string)
			}
			cm.Data[slot] = value
		}
		err = s.Writer.Update(ctx, cm)
		if err == nil {
			return nil
		}
		if !apierrors.IsConflict(err) {
			return ErrUnavailable
		}
	}
	return ErrUnavailable
}
