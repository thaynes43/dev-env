package approvalpush

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/thaynes43/dev-env/internal/tokenfile"
)

const (
	openingSeedLabel = "dev-env approval push HPKE X25519 v1"
	vapidSeedLabel   = "dev-env approval push VAPID P-256 v1"
)

// LoadSeed derives the keeper's two keys from the exact contents of its seed
// file. The labels and candidate encoding are part of the installation format.
func LoadSeed(path string) (hpke.PrivateKey, *ecdsa.PrivateKey, error) {
	seed, err := tokenfile.Read(path, 4096)
	if err != nil {
		return nil, nil, ErrUnavailable
	}
	defer clear(seed)
	return deriveKeys(seed)
}

func deriveKeys(seed []byte) (hpke.PrivateKey, *ecdsa.PrivateKey, error) {
	if len(seed) != 32 && (!utf8.Valid(seed) || utf8.RuneCount(seed) < 43 || strings.ContainsFunc(string(seed), unicode.IsControl)) {
		return nil, nil, ErrUnavailable
	}
	prk, err := hkdf.Extract(sha256.New, seed, nil)
	if err != nil {
		return nil, nil, ErrUnavailable
	}
	defer clear(prk)
	ikm, err := hkdf.Expand(sha256.New, prk, openingSeedLabel, 32)
	if err != nil {
		return nil, nil, ErrUnavailable
	}
	defer clear(ikm)
	opening, err := hpke.DHKEM(ecdh.X25519()).DeriveKeyPair(ikm)
	if err != nil {
		return nil, nil, ErrUnavailable
	}
	// A P-256 scalar must be nonzero and below the curve order. Reject
	// out-of-range samples and use a new HKDF expansion for each candidate.
	for counter := range 256 {
		sample, err := hkdf.Expand(sha256.New, prk, vapidSeedLabel+string([]byte{byte(counter)}), 32)
		if err != nil {
			return nil, nil, ErrUnavailable
		}
		signing, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), sample)
		clear(sample)
		if err == nil {
			return opening, signing, nil
		}
	}
	return nil, nil, ErrUnavailable
}

// Fingerprint identifies the canonical public bytes logged by keeper,
// operator and portal during installation.
func Fingerprint(public []byte) string {
	sum := sha256.Sum256(public)
	return hex.EncodeToString(sum[:6])
}
