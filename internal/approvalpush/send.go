package approvalpush

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/tokenfile"
)

const (
	pushAudience   = "https://" + apiv1.ApprovalPushHost
	pushRecordSize = 4096
	maxRetryDelay  = 2 * time.Second
	defaultPushTTL = 300 // seconds
)

// Sender encrypts HTTP Web Push messages with RFC 8291/8188 and signs VAPID
// claims with RFC 8292. The production transport has no proxy or redirects.
type Sender struct {
	signer  jose.Signer
	public  string
	subject string
	client  *http.Client
	now     func() time.Time
}

func NewSender(keyFile, origin string) (*Sender, error) {
	raw, err := tokenfile.Read(keyFile, 4096)
	if err != nil {
		return nil, ErrUnavailable
	}
	block, rest := pem.Decode(raw)
	if block == nil || block.Type != "PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, ErrUnavailable
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	priv, ok := key.(*ecdsa.PrivateKey)
	if err != nil || !ok || priv.Curve != elliptic.P256() {
		return nil, ErrUnavailable
	}
	client := &http.Client{
		Timeout:       2 * time.Second,
		CheckRedirect: refuseRedirect,
		Transport: &http.Transport{
			DialContext:       (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
			TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
			ForceAttemptHTTP2: true,
			IdleConnTimeout:   30 * time.Second,
			MaxIdleConns:      3,
		},
	}
	return newSender(priv, origin, client, time.Now)
}

func refuseRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func newSender(key *ecdsa.PrivateKey, origin string, client *http.Client, now func() time.Time) (*Sender, error) {
	public, err := key.PublicKey.ECDH()
	if err != nil {
		return nil, ErrUnavailable
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, &jose.SignerOptions{})
	if err != nil {
		return nil, ErrUnavailable
	}
	return &Sender{
		signer: signer, public: base64.RawURLEncoding.EncodeToString(public.Bytes()),
		subject: origin, client: client, now: now,
	}, nil
}

type Delivery struct {
	Status int // Zero means there was no definitive response.
}

// Send makes at most one repeat, only after a 429 or a 5xx. A Retry-After
// outside the bounded delay ends this attempt. A transport failure is
// ambiguous and never retried.
func (s *Sender) Send(ctx context.Context, sub apiv1.ApprovalPushSubscription, payload []byte) Delivery {
	if !sub.Valid() || len(payload) > pushRecordSize-103 {
		return Delivery{}
	}
	status, retryAfter := s.attempt(ctx, sub, payload)
	if status != http.StatusTooManyRequests && (status < 500 || status > 599) {
		return Delivery{Status: status}
	}
	delay, ok := retryDelay(retryAfter, s.now())
	if !ok {
		return Delivery{Status: status}
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return Delivery{Status: status}
	case <-timer.C:
	}
	status, _ = s.attempt(ctx, sub, payload)
	return Delivery{Status: status}
}

func retryDelay(value string, now time.Time) (time.Duration, bool) {
	if value == "" {
		return time.Second, true
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds < 0 || seconds > int(maxRetryDelay/time.Second) {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	when, err := http.ParseTime(value)
	delay := max(0, when.Sub(now))
	return delay, err == nil && delay <= maxRetryDelay
}

func (s *Sender) attempt(ctx context.Context, sub apiv1.ApprovalPushSubscription, payload []byte) (int, string) {
	phone, auth, ok := sub.Keys()
	if !ok {
		return 0, ""
	}
	local, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return 0, ""
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return 0, ""
	}
	body, err := encryptPush(local, phone, auth, salt, payload)
	if err != nil {
		return 0, ""
	}
	token, err := jwt.Signed(s.signer).Claims(jwt.Claims{
		Audience: jwt.Audience{pushAudience}, Expiry: jwt.NewNumericDate(s.now().Add(time.Hour)), Subject: s.subject,
	}).Serialize()
	if err != nil {
		return 0, ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, ""
	}
	req.GetBody = nil
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", strconv.Itoa(defaultPushTTL))
	req.Header.Set("Authorization", "vapid t="+token+", k="+s.public)
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, ""
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, resp.Header.Get("Retry-After")
}

// RFC 8291 uses the phone and ephemeral public keys, in that order, in the
// authentication-secret derivation. RFC 8188 adds a final record delimiter
// and the salt, record size and ephemeral public-key header.
func encryptPush(local *ecdh.PrivateKey, phone *ecdh.PublicKey, auth, salt, payload []byte) ([]byte, error) {
	secret, err := local.ECDH(phone)
	if err != nil {
		return nil, ErrUnavailable
	}
	ephemeral := local.PublicKey().Bytes()
	info := append([]byte("WebPush: info\x00"), phone.Bytes()...)
	info = append(info, ephemeral...)
	ikm, err := hkdf.Key(sha256.New, secret, auth, string(info), 32)
	if err != nil {
		return nil, ErrUnavailable
	}
	parts, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, ErrUnavailable
	}
	key, err := hkdf.Expand(sha256.New, parts, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, ErrUnavailable
	}
	nonce, err := hkdf.Expand(sha256.New, parts, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, ErrUnavailable
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, ErrUnavailable
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, ErrUnavailable
	}
	header := binary.BigEndian.AppendUint32(append([]byte{}, salt...), pushRecordSize)
	header = append(header, byte(len(ephemeral)))
	header = append(header, ephemeral...)
	plain := append(append([]byte{}, payload...), 2)
	return aead.Seal(header, nonce, plain, nil), nil
}
