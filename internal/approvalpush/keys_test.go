package approvalpush

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestApprovalPushSeedVector(t *testing.T) {
	// Public test vector. The expected keys were calculated by a separate
	// Python program from RFC 5869, RFC 9180 and the curve formulas.
	seed := []byte("public-test-vector-0123456789-abcdefghijklmnopqrstuvwxyz-ABCDEFG")
	file := filepath.Join(t.TempDir(), "seed")
	if err := os.WriteFile(file, seed, 0600); err != nil {
		t.Fatal(err)
	}
	opening, signing, err := LoadSeed(file)
	if err != nil {
		t.Fatal(err)
	}
	vapid, err := signing.PublicKey.ECDH()
	if err != nil {
		t.Fatal(err)
	}
	const sealingPublic = "kTYPqoPI0KU_Wl-ZEicdPU5kCmyw78KA17aZbUN7ChA"
	const vapidPublic = "BCSb6NqWNoIKdb9zrxSQSmG1m1laZI9XoKUSg_IBorYex2rIL854z8E1wVpzU75nW77vu8756nXkA2TBfSdsJv4"
	sealing := opening.PublicKey().Bytes()
	if pushB64(sealing) != sealingPublic || pushB64(vapid.Bytes()) != vapidPublic ||
		Fingerprint(sealing)+"/"+Fingerprint(vapid.Bytes()) != "5615c019d9de/a5dc5e08f65e" {
		t.Fatal("approval push public key derivation changed")
	}
}

func TestApprovalPushSeedLengths(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed []byte
		ok   bool
	}{
		{"empty", nil, false},
		{"short password", []byte(strings.Repeat("a", 32)), false},
		{"raw bytes", make([]byte, 64), false},
		{"short string", []byte(strings.Repeat("a", 42)), false},
		{"newline cannot extend a short string", []byte(strings.Repeat("a", 42) + "\n"), false},
		{"bytes cannot extend a short string", []byte(strings.Repeat("å", 22)), false},
		{"trailing newline", []byte(strings.Repeat("a", 64) + "\n"), false},
		{"string", []byte(strings.Repeat("a", 43)), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := deriveKeys(tc.seed)
			if (err == nil) != tc.ok {
				t.Fatalf("deriveKeys succeeded = %t, want %t", err == nil, tc.ok)
			}
		})
	}
}
