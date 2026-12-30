package approvalpush

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestApprovalPushSeedVector(t *testing.T) {
	// Public test vector. The expected keys were calculated with HMAC-SHA256
	// and OpenSSL, including RFC 9180's labeled X25519 derivation.
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = byte(i)
	}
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
	const sealingPublic = "s9e-DWGZFhdl5rsoiGSN8vJjKIUV75jDmhp4fYOfjSM"
	const vapidPublic = "BMMDTQZ58lw6nCJ-zHK5lUgvwryV7hdmRB_SWqB684mgXM6fNdDJt1nEFnAD6GrhPP5Dp36IAguqIw4oACT9NjM"
	sealing := opening.PublicKey().Bytes()
	if pushB64(sealing) != sealingPublic || pushB64(vapid.Bytes()) != vapidPublic ||
		Fingerprint(sealing)+"/"+Fingerprint(vapid.Bytes()) != "44434ea9ef6b/a2c41761bff1" {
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
		{"short raw", make([]byte, 31), false},
		{"raw", make([]byte, 32), true},
		{"short string", []byte(strings.Repeat("a", 42)), false},
		{"newline cannot extend a short string", []byte(strings.Repeat("a", 42) + "\n"), false},
		{"bytes cannot extend a short string", []byte(strings.Repeat("å", 22)), false},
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
