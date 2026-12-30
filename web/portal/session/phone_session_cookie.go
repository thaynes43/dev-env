package session

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strings"

	"github.com/thaynes43/dev-env/web/portal"
)

type phoneSessionCookies struct {
	key [sha256.Size]byte
}

func (*phoneSessionCookies) String() string     { return "[phone session cookies]" }
func (c *phoneSessionCookies) GoString() string { return c.String() }

func newPhoneSessionCookies(sealingKey, generation string, mode phoneRuntimeMode) *phoneSessionCookies {
	name := "private"
	if mode == publicPhoneMode {
		name = "public"
	}
	// Use the canonical encoding of the sealing key and derive a separate
	// key for this mode and generation. Neither key is stored in PostgreSQL.
	mac := hmac.New(sha256.New, []byte(sealingKey))
	_, _ = mac.Write([]byte("dev-env/approval/session-cookie/v1\x00" + name + "\x00" + generation))
	return &phoneSessionCookies{key: [sha256.Size]byte(mac.Sum(nil))}
}

func (c *phoneSessionCookies) tag(name, handle string) []byte {
	mac := hmac.New(sha256.New, c.key[:])
	_, _ = mac.Write([]byte(name + "\x00" + handle))
	return mac.Sum(nil)
}

func (c *phoneSessionCookies) newHandle(name string) (string, Handle, error) {
	text, handle, err := randomHandle()
	if err != nil {
		return "", Handle{}, err
	}
	return text + "." + base64.RawURLEncoding.EncodeToString(c.tag(name, text)), handle, nil
}

func (c *phoneSessionCookies) requestHandle(r *http.Request, name string) (Handle, error) {
	cookies := r.CookiesNamed(name)
	if len(cookies) != 1 {
		return Handle{}, portal.ErrDenied
	}
	handle, tag, _ := strings.Cut(cookies[0].Value, ".")
	const encodedSize = 43 // unpadded base64url of 32 bytes
	if len(handle) != encodedSize || len(tag) != encodedSize {
		return Handle{}, portal.ErrDenied
	}
	encoding := base64.RawURLEncoding.Strict()
	if _, err := encoding.DecodeString(handle); err != nil {
		return Handle{}, portal.ErrDenied
	}
	proof, err := encoding.DecodeString(tag)
	if err != nil || !hmac.Equal(proof, c.tag(name, handle)) {
		return Handle{}, portal.ErrDenied
	}
	return sha256.Sum256([]byte(handle)), nil
}
