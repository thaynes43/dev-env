package apiserver

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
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

// ReadConfinedPageKey loads the same random 32 bytes on each operator
// replica so either replica can continue a page started by the other.
func ReadConfinedPageKey(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("the confined page cursor key file is unreadable")
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != 32 {
		return nil, errors.New("the confined page cursor key file must contain 32 raw bytes")
	}
	key, err := io.ReadAll(io.LimitReader(f, 33))
	if err != nil || len(key) != 32 {
		return nil, errors.New("the confined page cursor key file must contain 32 raw bytes")
	}
	return key, nil
}

func (s *Server) confinedPageCipher() (cipher.AEAD, error) {
	cursors := &s.confinedPageCursors
	cursors.once.Do(func() {
		key := s.ConfinedPageKey
		if len(key) == 0 {
			key = make([]byte, 32)
			if _, err := rand.Read(key); err != nil {
				cursors.err = err
				return
			}
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			cursors.err = err
			return
		}
		cursors.aead, cursors.err = cipher.NewGCMWithRandomNonce(block)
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
			return nil, "", badRequest("invalid or expired confined inbox continuation")
		}
		sealed, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil {
			return nil, "", badRequest("invalid or expired confined inbox continuation")
		}
		plain, err := aead.Open(nil, nil, sealed, []byte(scope))
		if err != nil || len(plain) <= 8 || !s.now().Before(time.Unix(int64(binary.BigEndian.Uint64(plain)), 0)) {
			return nil, "", badRequest("invalid or expired confined inbox continuation")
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
