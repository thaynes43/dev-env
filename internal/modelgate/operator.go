package modelgate

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	kjson "sigs.k8s.io/json"

	"github.com/thaynes43/dev-env/internal/tokenfile"
)

const operatorTimeout = 3 * time.Second

type operatorClient struct {
	url, tokenFile string
	transport      http.RoundTripper
}

func newOperatorClient(baseURL, caFile, tokenFile string) (operatorClient, error) {
	u, err := ParseBaseURL(baseURL)
	if err != nil || caFile == "" || tokenFile == "" {
		return operatorClient{}, errors.New("operator HTTPS URL, CA file and projected token file are required")
	}
	ca, err := os.ReadFile(caFile)
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return operatorClient{}, errors.New("operator CA file is invalid or unreadable")
	}
	return operatorClient{
		url: u.String() + OperatorPath, tokenFile: tokenFile, transport: directTransport(roots),
	}, nil
}

func directTransport(roots *x509.CertPool) *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	transport.DisableCompression = true
	transport.MaxResponseHeaderBytes = 32 << 10
	return transport
}

// The only bearer sent to the operator in a header is the gate's own
// projected token. A pod token under review travels in the HTTPS body.
func (o operatorClient) call(ctx context.Context, request OperatorRequest) (Authorization, int) {
	ctx, cancel := context.WithTimeout(ctx, operatorTimeout)
	defer cancel()
	raw, err := tokenfile.Read(o.tokenFile, 8192)
	token := strings.TrimSpace(string(raw))
	if err != nil || !validCredential(token, 8192) {
		return Authorization{}, http.StatusServiceUnavailable
	}
	body, err := json.Marshal(request)
	if err != nil {
		return Authorization{}, http.StatusServiceUnavailable
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, o.url, bytes.NewReader(body))
	if err != nil {
		return Authorization{}, http.StatusServiceUnavailable
	}
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	res, err := o.transport.RoundTrip(r)
	if err != nil {
		return Authorization{}, http.StatusServiceUnavailable
	}
	defer func() { _ = res.Body.Close() }()
	switch res.StatusCode {
	case http.StatusNoContent:
		return Authorization{}, res.StatusCode
	case http.StatusOK:
		body, err := readBounded(res.Body, 8192)
		if err != nil {
			return Authorization{}, http.StatusServiceUnavailable
		}
		var auth Authorization
		if strict, err := kjson.UnmarshalStrict(body, &auth); err != nil || len(strict) != 0 || !validAuthorization(auth) {
			return Authorization{}, http.StatusServiceUnavailable
		}
		return auth, res.StatusCode
	case http.StatusTooManyRequests, http.StatusUnauthorized, http.StatusForbidden:
		return Authorization{}, res.StatusCode
	default:
		return Authorization{}, http.StatusServiceUnavailable
	}
}

func validAuthorization(auth Authorization) bool {
	if !validCredential(auth.Session, 63) || !validCredential(auth.SessionUID, 128) ||
		!time.Now().Before(auth.Deadline) || len(auth.Models) == 0 || len(auth.Models) > 2 {
		return false
	}
	for _, model := range auth.Models {
		if _, ok := ModelPrice(model); !ok {
			return false
		}
	}
	return true
}
