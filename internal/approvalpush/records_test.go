package approvalpush

import (
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestSealedSlotsRejectWrongKeyChangesAndStaleRemoval(t *testing.T) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pubPath, privPath := filepath.Join(dir, "seal.pub"), filepath.Join(dir, "seal.key")
	for path, data := range map[string][]byte{pubPath: key.PublicKey().Bytes(), privPath: key.Bytes()} {
		if err := os.WriteFile(path, []byte(pushB64(data)+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	pub, err := LoadSealingKey(pubPath)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := LoadOpeningKey(privPath)
	if err != nil {
		t.Fatal(err)
	}
	other, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	wrong, err := hpke.NewDHKEMPrivateKey(other)
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	const namespace = "fixture"
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: ConfigMapName},
	}).Build()
	store := Store{Reader: client, Writer: client, Namespace: namespace}
	_, _, sub := newPushFixture(t)
	id := pushB64(make([]byte, 16))
	input := apiv1.ApprovalPushRequest{
		PhoneID: id, Issuer: "https://fixture.example", Subject: "fixture-owner", Subscription: &sub,
	}
	if err := store.Save(t.Context(), pub, input); err != nil {
		t.Fatal(err)
	}
	slots, err := store.Slots(t.Context())
	if err != nil || len(slots) != 1 {
		t.Fatal("expected one sealed slot")
	}
	sealed := slots[id]
	if got, err := Open(priv, id, sealed); err != nil || *got.Subscription != sub {
		t.Fatal("keeper could not open its subscription")
	}
	box := rfcValue(t, sealed)
	box[len(box)-1] ^= 1
	for _, tc := range []struct {
		name, slot, sealed string
		key                hpke.PrivateKey
	}{
		{"no private key", id, sealed, nil},
		{"different key", id, sealed, wrong},
		{"tampered ciphertext", id, pushB64(box), priv},
		{"different slot", pushB64(append([]byte{1}, make([]byte, 15)...)), sealed, priv},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Open(tc.key, tc.slot, tc.sealed); !errors.Is(err, ErrUnavailable) {
				t.Fatal("untrusted slot was accepted")
			}
		})
	}

	sub.Endpoint += "-replacement"
	if err := store.Save(t.Context(), pub, input); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveExpired(t.Context(), id, sealed); err != nil {
		t.Fatal(err)
	}
	slots, err = store.Slots(t.Context())
	if err != nil || len(slots) != 1 || slots[id] == sealed {
		t.Fatal("a stale 404 or 410 erased the replacement")
	}
	if err := store.RemoveExpired(t.Context(), id, slots[id]); err != nil {
		t.Fatal(err)
	}
	slots, err = store.Slots(t.Context())
	if err != nil || len(slots) != 0 {
		t.Fatal("the expired slot was not removed")
	}
}
