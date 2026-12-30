package frontdoor

import (
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/thaynes43/dev-env/internal/tokenfile"
)

const (
	duetScope      = "dev-env-duet"
	metadataPath   = "/.well-known/oauth-protected-resource/mcp"
	maxAccessToken = 8 << 10
	maxJWKS        = tokenfile.MaxBytes
	tokenLeeway    = 30 * time.Second
	maxTokenLife   = 10 * time.Minute
)

// OAuthConfig pins the authorization server and the one application and
// subject it may authenticate. ClientRanges is a comma-separated CIDR list.
type OAuthConfig struct {
	ResourceURL   string
	Issuer        string
	ClientID      string
	Scope         string
	JWKSFile      string
	SubjectSHA256 string
	ClientRanges  string
}

type oauthVerifier struct {
	cfg      OAuthConfig
	subject  [sha256.Size]byte
	ranges   []netip.Prefix
	origin   string
	metadata string
}

func newOAuthVerifier(cfg OAuthConfig) (*oauthVerifier, error) {
	resource, err := httpsURL(cfg.ResourceURL)
	if err != nil || resource.EscapedPath() != mcpPath {
		return nil, errors.New("OAuth resource URL must be an HTTPS URL ending in /mcp")
	}
	if _, err := httpsURL(cfg.Issuer); err != nil {
		return nil, errors.New("OAuth issuer must be an HTTPS URL without a query or fragment")
	}
	if cfg.ClientID == "" || strings.IndexFunc(cfg.ClientID, func(r rune) bool { return r <= ' ' || r >= 0x7f }) >= 0 {
		return nil, errors.New("OAuth client ID must be a nonempty printable value without spaces")
	}
	if cfg.Scope != duetScope {
		return nil, errors.New("OAuth scope must be dev-env-duet")
	}
	subject, err := hex.DecodeString(cfg.SubjectSHA256)
	if err != nil || len(subject) != sha256.Size {
		return nil, errors.New("OAuth subject SHA-256 must be 64 hexadecimal characters")
	}
	v := &oauthVerifier{cfg: cfg, origin: originOf(resource), metadata: "https://" + resource.Host + metadataPath}
	copy(v.subject[:], subject)
	for raw := range strings.SplitSeq(cfg.ClientRanges, ",") {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(raw))
		if err != nil || prefix != prefix.Masked() || prefix.Addr().Is4In6() || prefix.Bits() == 0 {
			return nil, errors.New("OAuth client ranges must be a nonempty list of canonical CIDRs")
		}
		v.ranges = append(v.ranges, prefix)
	}
	if _, err := readSigningKeys(cfg.JWKSFile); err != nil {
		return nil, err
	}
	return v, nil
}

func httpsURL(text string) (*url.URL, error) {
	u, err := url.Parse(text)
	if err != nil || !strings.HasPrefix(text, "https://") || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") ||
		u.User != nil || strings.ContainsAny(text, "?#\\ \"") || u.String() != text {
		return nil, errors.New("invalid HTTPS URL")
	}
	if port := u.Port(); port != "" {
		if _, err := netip.ParseAddrPort("127.0.0.1:" + port); err != nil {
			return nil, errors.New("invalid HTTPS port")
		}
	}
	return u, nil
}

func originOf(u *url.URL) string {
	return "https://" + strings.TrimSuffix(strings.ToLower(u.Host), ":443")
}

func readSigningKeys(path string) (map[string]*rsa.PublicKey, error) {
	raw, err := tokenfile.Read(path, maxJWKS)
	if err != nil {
		return nil, errors.New("OAuth JWKS file is required and must be readable")
	}
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(raw, &set); err != nil {
		return nil, errors.New("OAuth JWKS file is invalid")
	}
	keys := make(map[string]*rsa.PublicKey)
	seen := make(map[string]bool)
	for _, key := range set.Keys {
		if key.KeyID == "" || seen[key.KeyID] || !key.IsPublic() || !key.Valid() {
			return nil, errors.New("OAuth JWKS must contain valid public keys with unique, nonempty IDs")
		}
		seen[key.KeyID] = true
		public, rsaKey := key.Key.(*rsa.PublicKey)
		if rsaKey && public.N.BitLen() >= 2048 && (key.Algorithm == "" || key.Algorithm == string(jose.RS256)) &&
			(key.Use == "" || key.Use == "sig") {
			keys[key.KeyID] = public
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("OAuth JWKS contains no usable RS256 signing key")
	}
	return keys, nil
}

func (v *oauthVerifier) allowsAddress(r *http.Request) bool {
	values := r.Header.Values("Cf-Connecting-Ip")
	if len(values) != 1 {
		return false
	}
	addr, err := netip.ParseAddr(values[0])
	return err == nil && addr.Zone() == "" && slices.ContainsFunc(v.ranges, func(prefix netip.Prefix) bool {
		return prefix.Contains(addr)
	})
}

func (v *oauthVerifier) allowsOrigin(r *http.Request) bool {
	values := r.Header.Values("Origin")
	if len(values) == 0 {
		return true
	}
	if len(values) != 1 {
		return false
	}
	u, err := httpsURL(values[0])
	return err == nil && u.EscapedPath() == "" && originOf(u) == v.origin
}

func (v *oauthVerifier) challenge(presented bool) string {
	header := `Bearer resource_metadata="` + v.metadata + `", scope="openid ` + v.cfg.Scope + ` offline_access"`
	if presented {
		header += `, error="invalid_token"`
	}
	return header
}

func (v *oauthVerifier) writeMetadata(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"resource":                 v.cfg.ResourceURL,
		"authorization_servers":    []string{v.cfg.Issuer},
		"scopes_supported":         []string{"openid", v.cfg.Scope, "offline_access"},
		"bearer_methods_supported": []string{"header"},
	})
}

func (v *oauthVerifier) authenticate(r *http.Request, now time.Time) (string, *jwt.Claims) {
	token, ok := presentedBearer(r)
	if !ok || len(r.Header.Values(bearerHeader)) != 1 || len(token) > maxAccessToken {
		return "", nil
	}
	parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil || len(parsed.Headers) != 1 || parsed.Headers[0].KeyID == "" {
		return "", nil
	}
	keys, err := readSigningKeys(v.cfg.JWKSFile)
	if err != nil {
		return "", nil
	}
	key := keys[parsed.Headers[0].KeyID]
	if key == nil {
		return "", nil
	}
	// JWT claim names are case-sensitive. Decode the signed payload by exact
	// map key before unmarshalling into Go structs with case-insensitive fields.
	var verified map[string]json.RawMessage
	if err := parsed.Claims(key, &verified); err != nil {
		return "", nil
	}
	names := []string{"iss", "aud", "azp", "scope", "sub", "exp", "iat", "nbf", "act", "jti"}
	for name := range verified {
		if !slices.Contains(names, name) {
			delete(verified, name)
		}
	}
	raw, err := json.Marshal(verified)
	if err != nil {
		return "", nil
	}
	var claims jwt.Claims
	var access struct {
		Client    string          `json:"azp"`
		Scope     string          `json:"scope"`
		Actor     json.RawMessage `json:"act"`
		Issued    *float64        `json:"iat"`
		Expires   *float64        `json:"exp"`
		NotBefore json.RawMessage `json:"nbf"`
	}
	if json.Unmarshal(raw, &claims) != nil || json.Unmarshal(raw, &access) != nil {
		return "", nil
	}
	subject := sha256.Sum256([]byte(claims.Subject))
	if access.Actor != nil || claims.Subject == "" || subtle.ConstantTimeCompare(subject[:], v.subject[:]) != 1 ||
		access.Client != v.cfg.ClientID || !slices.Contains(strings.Split(access.Scope, " "), v.cfg.Scope) ||
		access.Expires == nil || access.Issued == nil ||
		(access.NotBefore != nil && claims.NotBefore == nil) {
		return "", nil
	}
	life := *access.Expires - *access.Issued
	if life <= 0 || life > maxTokenLife.Seconds() || (claims.NotBefore != nil && claims.NotBefore.Time().After(claims.Expiry.Time())) {
		return "", nil
	}
	if err := claims.ValidateWithLeeway(jwt.Expected{
		Issuer: v.cfg.Issuer, AnyAudience: jwt.Audience{v.cfg.ResourceURL}, Time: now,
	}, tokenLeeway); err != nil {
		return "", nil
	}
	return token, &claims
}
