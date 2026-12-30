package session

import (
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const publicFixtureConfig = `{"subject":"synthetic-owner","clientId":"synthetic-client"}`

func writePublicPhoneFixture(t *testing.T, root string) map[string][]byte {
	t.Helper()
	cert, key := selfSigned(t, "approve.haynesnetwork.com")
	_, issuerCA := mintNamed(t, "authentik.haynesnetwork.com")
	_, operatorCA := mintNamed(t, "dev-env-operator.dev-env-system.svc.cluster.local")
	_, dbCA := mintNamed(t, "postgres16-rw.database.svc.cluster.local")
	files := map[string][]byte{
		"config.json": []byte(publicFixtureConfig), "tls.crt": cert, "tls.key": key,
		"issuer-ca.crt": issuerCA, "operator-ca.crt": operatorCA, "db-ca.crt": dbCA,
		"oidc-secret": []byte("synthetic-client-secret"), "db-password": []byte("synthetic-db-password"),
		"phone-key": []byte(base64.StdEncoding.EncodeToString(make([]byte, 32))), "phone-generation": []byte(strings.Repeat("p", 32)),
		"operator-token": []byte(fixtureOperatorToken(apiv1.TokenAudience, time.Now().Add(time.Hour))),
	}
	for name, raw := range files {
		writePhoneFixtureFile(t, filepath.Join(root, name), raw)
	}
	return files
}

func writePhoneFixtureFile(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestPhonePublicRuntimeFixedSettings(t *testing.T) {
	for name, value := range map[string]string{
		"PGHOST": "elsewhere.invalid", "PGPORT": "6543", "PGDATABASE": "wrong_db", "PGUSER": "wrong_user",
		"PGPASSWORD": "wrong_password", "PGSSLMODE": "disable", "PGSSLSNI": "0", "PGTARGETSESSIONATTRS": "any",
		"PGSSLNEGOTIATION": "direct", "PGOPTIONS": "-c search_path=wrong_schema", "PGCHANNELBINDING": "disable",
		"HTTPS_PROXY": "http://elsewhere.invalid:8443", "HTTP_PROXY": "http://elsewhere.invalid:8080", "ALL_PROXY": "http://elsewhere.invalid:8888",
		"PORT": "8888", "PORTAL_ORIGIN": "https://elsewhere.invalid", "PORTAL_ISSUER": "https://elsewhere.invalid",
		"PORTAL_OPERATOR_ORIGIN": "https://elsewhere.invalid", "PORTAL_CONFIG_ROOT": "/wrong-config", "PORTAL_PHONE_ROOT": "/wrong-phones",
	} {
		t.Setenv(name, value)
	}
	root := t.TempDir()
	files := writePublicPhoneFixture(t, root)
	rt, err := loadPhoneRuntime(t.Context(), publicPhoneMode, root)
	if err != nil {
		t.Fatal("validated public configuration was refused")
	}
	defer rt.store.Close()
	defer rt.phone.gate.store.removalPool.Close()
	if rt.network != "tcp" || rt.address != ":8443" || len(rt.tls.Certificates) != 1 || rt.tls.MinVersion == 0 ||
		rt.phone.origin != "https://approve.haynesnetwork.com" || rt.phone.passkeys.webauthn.Config.RPID != "approve.haynesnetwork.com" ||
		rt.phone.gate.store.person.Issuer != "https://authentik.haynesnetwork.com/application/o/dev-env-approvals/" ||
		rt.phone.verifier.issuer != rt.phone.gate.store.person.Issuer ||
		rt.phone.provider.oauth.RedirectURL != "https://approve.haynesnetwork.com/auth/callback" {
		t.Fatal("wrong fixed public settings")
	}
	if rt.phone.gate.store.person.Subject != "synthetic-owner" || rt.phone.provider.oauth.ClientID != "synthetic-client" {
		t.Fatal("public identity was not loaded from its two fields")
	}
	asks := rt.phone.asks.(phoneAsks)
	if asks.source.apiOrigin() != "https://dev-env-operator.dev-env-system.svc.cluster.local:8443" {
		t.Fatal("wrong fixed operator origin")
	}
	for _, check := range []struct {
		client *http.Client
		host   string
		caFile string
	}{
		{rt.phone.provider.client, "authentik.haynesnetwork.com", "issuer-ca.crt"},
		{asks.source.client, "dev-env-operator.dev-env-system.svc.cluster.local", "operator-ca.crt"},
	} {
		transport := check.client.Transport.(*http.Transport)
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(files[check.caFile]) || transport.TLSClientConfig.ServerName != check.host ||
			!transport.TLSClientConfig.RootCAs.Equal(roots) || transport.TLSClientConfig.InsecureSkipVerify ||
			transport.Proxy != nil || !errors.Is(check.client.CheckRedirect(nil, nil), http.ErrUseLastResponse) {
			t.Fatalf("%s does not enforce its TLS pin or direct connection", check.host)
		}
	}
	cfg := rt.store.pool.Config().ConnConfig
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(files["db-ca.crt"]) || cfg.Host != "postgres16-rw.database.svc.cluster.local" ||
		cfg.Port != 5432 || cfg.Database != "dev_env_approvals" || cfg.User != "dev_env_approvals_runtime" ||
		cfg.Password != string(files["db-password"]) || cfg.TLSConfig.ServerName != cfg.Host ||
		cfg.TLSConfig.InsecureSkipVerify || !cfg.TLSConfig.RootCAs.Equal(roots) || len(cfg.Fallbacks) != 0 ||
		cfg.SSLNegotiation != "postgres" || cfg.ChannelBinding != "prefer" ||
		!reflect.DeepEqual(cfg.RuntimeParams, map[string]string{
			"application_name": "dev-env-approval", "search_path": "pg_catalog,portal", "statement_timeout": "5000",
		}) {
		t.Fatal("wrong database identity, endpoint or TLS verification")
	}

	for _, key := range []string{"origin", "rpId", "listen", "issuer", "operatorOrigin", "databaseHost", "databasePort", "database", "databaseUser", "sslmode", "configRoot", "allowRoot", "unknown"} {
		t.Run("refuses-config-"+key, func(t *testing.T) {
			data := fmt.Sprintf(`%s,%q:"override"}`, strings.TrimSuffix(publicFixtureConfig, "}"), key)
			if _, err := publicPhoneMode.topology([]byte(data)); err == nil {
				t.Fatal("accepted an extra field")
			}
		})
	}
	for _, raw := range []string{`{"subject":"a"}`, `{"clientId":"b"}`, `{"subject":null,"clientId":"b"}`, `{"subject":"a","subject":"b","clientId":"b"}`} {
		if _, err := publicPhoneMode.topology([]byte(raw)); err == nil {
			t.Fatal("accepted missing, invalid or duplicate identity")
		}
	}

	mustRefuse := func(reason string, otherRoots ...string) {
		t.Helper()
		runtime, err := loadPhoneRuntime(t.Context(), publicPhoneMode, root, otherRoots...)
		if err == nil {
			runtime.store.Close()
			runtime.phone.gate.store.removalPool.Close()
			t.Fatalf("accepted %s", reason)
		}
	}
	unknown := filepath.Join(root, "extra")
	writePhoneFixtureFile(t, unknown, []byte("extra"))
	mustRefuse("an extra file")
	removePhoneFixtureFile(t, unknown)
	configPath := filepath.Join(root, "config.json")
	removePhoneFixtureFile(t, configPath)
	mustRefuse("a missing file")
	outside := filepath.Join(t.TempDir(), "config.json")
	writePhoneFixtureFile(t, outside, files["config.json"])
	linkPhoneFixtureFile(t, outside, configPath)
	mustRefuse("a symlink out of the mount")
	removePhoneFixtureFile(t, configPath)
	if err := os.Link(outside, configPath); err != nil {
		t.Fatal(err)
	}
	mustRefuse("a hard link out of the mount")
	removePhoneFixtureFile(t, configPath)
	writePhoneFixtureFile(t, configPath, files["config.json"])
	wrongCert, wrongKey := selfSigned(t, "elsewhere.invalid")
	writePhoneFixtureFile(t, filepath.Join(root, "tls.crt"), wrongCert)
	writePhoneFixtureFile(t, filepath.Join(root, "tls.key"), wrongKey)
	mustRefuse("a serving certificate for the wrong name")
}

func removePhoneFixtureFile(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

func linkPhoneFixtureFile(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Symlink(from, to); err != nil {
		t.Fatal(err)
	}
}

func TestPhonePublicProjectedMountAndTokenRotation(t *testing.T) {
	root := t.TempDir()
	first := "..2026_12_30_09_00_00.111111111"
	second := "..2026_12_30_09_10_00.222222222"
	firstDir, secondDir := filepath.Join(root, first), filepath.Join(root, second)
	if err := os.Mkdir(firstDir, 0700); err != nil {
		t.Fatal(err)
	}
	files := writePublicPhoneFixture(t, firstDir)
	linkPhoneFixtureFile(t, first, filepath.Join(root, "..data"))
	for name := range files {
		linkPhoneFixtureFile(t, "..data/"+name, filepath.Join(root, name))
	}
	rt, err := loadPhoneRuntime(t.Context(), publicPhoneMode, root)
	if err != nil {
		t.Fatal("Kubernetes-style projection was refused")
	}
	defer rt.store.Close()
	defer rt.phone.gate.store.removalPool.Close()
	asks := rt.phone.asks.(phoneAsks)
	readToken := func() string {
		t.Helper()
		source, err := asks.withTokenPath()
		if err != nil {
			t.Fatal(err)
		}
		value, err := source.credential()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	if readToken() != string(files["operator-token"]) {
		t.Fatal("did not read the initial projected token")
	}
	if err := os.Mkdir(secondDir, 0700); err != nil {
		t.Fatal(err)
	}
	rotated := fixtureOperatorToken(apiv1.TokenAudience, time.Now().Add(2*time.Hour))
	for name, value := range files {
		if name == "operator-token" {
			value = []byte(rotated)
		}
		writePhoneFixtureFile(t, filepath.Join(secondDir, name), value)
	}
	linkPhoneFixtureFile(t, second, filepath.Join(root, "..data_tmp"))
	if err := os.Rename(filepath.Join(root, "..data_tmp"), filepath.Join(root, "..data")); err != nil {
		t.Fatal(err)
	}
	if readToken() != rotated {
		t.Fatal("did not pick up the rotated operator token")
	}
	escaped := filepath.Join(secondDir, "operator-token")
	removePhoneFixtureFile(t, escaped)
	linkPhoneFixtureFile(t, filepath.Join(firstDir, "operator-token"), escaped)
	if _, err := asks.withTokenPath(); err == nil {
		t.Fatal("accepted a redirected projected token file")
	}
	// Like a kubelet, the fixture removes the old generation after the swap.
	for name := range files {
		removePhoneFixtureFile(t, filepath.Join(firstDir, name))
	}
	removePhoneFixtureFile(t, firstDir)
	if _, _, err := loadPhoneConfigMount(root); err == nil {
		t.Fatal("accepted a linked-out projected file")
	}
}

func TestPhoneRoutesMatchDocsAndBothMuxes(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/portal-session-runtime.md")
	if err != nil {
		t.Fatal(err)
	}
	_, routes, found := strings.Cut(string(raw), "Both approval commands expose this exact route list.")
	if !found {
		t.Fatal("missing approval route table in runtime documentation")
	}
	routes, _, _ = strings.Cut(routes, "A removal responds")
	doc := map[string]string{}
	pattern := regexp.MustCompile("(GET|POST) `([^`]+)`")
	for _, match := range pattern.FindAllStringSubmatch(routes, -1) {
		if _, duplicate := doc[match[2]]; duplicate {
			t.Fatalf("documented duplicate route %s", match[2])
		}
		doc[match[2]] = match[1]
	}
	table := map[string]string{}
	for _, route := range phoneRoutes {
		if _, duplicate := table[route.path]; duplicate {
			t.Fatalf("duplicate route %s", route.path)
		}
		table[route.path] = route.method
	}
	if !reflect.DeepEqual(table, doc) {
		t.Fatalf("route table differs from documentation\ncode %v\ndocs %v", table, doc)
	}

	for _, origin := range []string{testPhoneOrigin, "https://approve.haynesnetwork.com"} {
		host := strings.TrimPrefix(origin, "https://")
		h := phoneRuntimeGate(&phoneHTTP{origin: origin}, host)
		request := func(method, url, overrideHost string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, url, nil)
			if overrideHost != "" {
				r.Host = overrideHost
			}
			for _, header := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-Ip", "Cf-Connecting-Ip", "Cf-Ray", "Cf-Visitor"} {
				r.Header.Set(header, "untrusted-metadata")
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Header().Get("Cache-Control") != "no-store, no-transform" {
				t.Errorf("%s %s lacked the required cache control", method, url)
			}
			return w
		}
		for path, method := range doc {
			url := origin + strings.ReplaceAll(path, "<id>", "ask-1111111111111111")
			if path == "/healthz" || path == "/readyz" {
				if w := request(method, url, ""); w.Code != http.StatusOK || w.Body.String() != "ok\n" {
					t.Errorf("%s did not serve the installed probe", url)
				}
				if w := request(method, url, "elsewhere.invalid"); w.Code != http.StatusServiceUnavailable {
					t.Errorf("%s accepted the wrong Host", url)
				}
				if w := request(method, "http:"+strings.TrimPrefix(url, "https:"), ""); w.Code != http.StatusServiceUnavailable {
					t.Errorf("%s accepted plaintext", url)
				}
				continue
			}
			if w := request(http.MethodPatch, url, ""); w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != method {
				t.Errorf("%s missing from mux as %s, status %d, allow %s", url, method, w.Code, w.Header().Get("Allow"))
			}
		}
		for _, path := range []string{"/", SessionsPath, "/phone/setup/", "/auth/bootstrap?", "/phone/%61pp.js", AsksPath + "/bad-id/challenge"} {
			if w := request(http.MethodGet, origin+path, ""); w.Code != http.StatusNotFound {
				t.Errorf("%s exposed %s", origin, path)
			}
		}
		if w := request(http.MethodGet, origin+"/phone/app.js", ""); w.Code != http.StatusOK {
			t.Errorf("%s did not serve the phone script", origin)
		}
	}
}
