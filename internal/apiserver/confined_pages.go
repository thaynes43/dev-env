package apiserver

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	coord "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
)

const (
	confinedPageScans     = 16
	confinedPageCursorTTL = 5 * time.Minute
	maxConfinedCursor     = 5600
)

type confinedPageCursors struct {
	once sync.Once
	aead cipher.AEAD
	err  error
}

// Use the operator's TLS Secret as input to a purpose-separated HKDF. Read
// the mounted file so certificate-key rotation also rotates continuations.
func confinedPageKeyFromTLS(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("the operator cursor key source is unreadable")
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	const limit = 32 << 10
	if err != nil || !st.Mode().IsRegular() || st.Size() < 32 || st.Size() > limit {
		return nil, errors.New("the operator cursor key source is invalid")
	}
	source, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(source) < 32 || len(source) > limit {
		return nil, errors.New("the operator cursor key source is invalid")
	}
	return hkdf.Key(sha256.New, source, nil, "dev-env operator confined inbox cursor v1", 32)
}

func buildConfinedPageCipher(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (s *Server) confinedPageCipher() (cipher.AEAD, error) {
	if s.ConfinedPageTLSKeyFile != "" {
		key, err := confinedPageKeyFromTLS(s.ConfinedPageTLSKeyFile)
		if err != nil {
			return nil, err
		}
		return buildConfinedPageCipher(key)
	}
	cursors := &s.confinedPageCursors
	cursors.once.Do(func() {
		// Test handlers and API instances without TLS use a local key.
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			cursors.err = err
			return
		}
		cursors.aead, cursors.err = buildConfinedPageCipher(key)
	})
	return cursors.aead, cursors.err
}

type inboxPage func(context.Context, int64, string) ([]coord.InboxMessage, string, error)

// Each list asks for at most the remaining number of visible items. This
// preserves the store cursor without skipping a visible item after it.
func (s *Server) confinedInboxPage(ctx context.Context, scope, cursor string, limit int64, page inboxPage,
	visible func(*coord.InboxMessage) bool) ([]coord.InboxMessage, string, error) {
	var raw string
	aead, err := s.confinedPageCipher()
	if err != nil {
		return nil, "", inboxUnknown()
	}
	if cursor != "" {
		if len(cursor) > maxConfinedCursor {
			return nil, "", badRequest("invalid or expired confined inbox continuation. Start the list again")
		}
		sealed, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil {
			return nil, "", badRequest("invalid or expired confined inbox continuation. Start the list again")
		}
		plain, err := aead.Open(nil, nil, sealed, []byte(scope))
		if err != nil || len(plain) <= 8 || !s.now().Before(time.Unix(int64(binary.BigEndian.Uint64(plain)), 0)) {
			return nil, "", badRequest("invalid or expired confined inbox continuation. Start the list again")
		}
		raw = string(plain[8:])
	}

	out := make([]coord.InboxMessage, 0, limit)
	for range confinedPageScans {
		items, next, err := page(ctx, limit-int64(len(out)), raw)
		if err != nil || next != "" && next == raw {
			return nil, "", inboxUnknown()
		}
		for i := range items {
			if visible(&items[i]) {
				out = append(out, items[i])
			}
		}
		if next == "" {
			return out, "", nil
		}
		raw = next
		if int64(len(out)) == limit {
			break
		}
	}
	plain := binary.BigEndian.AppendUint64(nil, uint64(s.now().Add(confinedPageCursorTTL).Unix()))
	opaque := base64.RawURLEncoding.EncodeToString(aead.Seal(nil, nil, append(plain, raw...), []byte(scope)))
	if len(opaque) > maxConfinedCursor {
		return nil, "", inboxUnknown()
	}
	return out, opaque, nil
}
