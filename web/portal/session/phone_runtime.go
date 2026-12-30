package session

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thaynes43/dev-env/web/portal"
)

const (
	PhoneApprovalRoot = "/etc/dev-env-approval-private"
	phoneAllowMount   = "dev-env-approval-phones"

	publicPhoneRoot      = "/etc/dev-env-approval"
	publicPhoneAllowRoot = "/etc/" + phoneAllowMount
	publicPhoneOrigin    = "https://approve.haynesnetwork.com"
	publicPhoneIssuer    = "https://authentik.haynesnetwork.com/application/o/dev-env-approvals/"
	publicPhoneOperator  = "https://dev-env-operator.dev-env-system.svc.cluster.local:8443"
	publicPhoneListen    = ":8443"
	publicPhoneDBHost    = "postgres16-rw.database.svc.cluster.local"
	publicPhoneDBPort    = 5432
	publicPhoneDBName    = "dev_env_approvals"
	publicPhoneDBUser    = "dev_env_approvals_runtime"
	privatePhoneDBName   = "dev_env_approval_private"
)

var errPhoneRuntime = errors.New("phone approval configuration unavailable")

type phoneRuntimeMode bool

const (
	privatePhoneMode phoneRuntimeMode = false
	publicPhoneMode  phoneRuntimeMode = true
)

type phoneRuntime struct {
	handler http.Handler
	phone   *phoneHTTP
	tls     *tls.Config
	store   *PostgresStore
	address string
	network string
}

type phoneRuntimeConfig struct {
	Origin         string `json:"origin"`
	Issuer         string `json:"issuer"`
	Subject        string `json:"subject"`
	ClientID       string `json:"clientId"`
	OperatorOrigin string `json:"operatorOrigin"`
	DatabasePort   int    `json:"databasePort"`
}

func privateApprovalURL(raw string) (*url.URL, error) {
	u, err := configuredURL(raw)
	// This source slice runs only against loopback fixtures with reserved DNS
	// names. Accepting a reviewed real hostname requires a future source change.
	if err != nil || !strings.HasSuffix(u.Hostname(), ".test") || u.Port() == "" ||
		u.Hostname() != strings.ToLower(u.Hostname()) {
		return nil, errPhoneRuntime
	}
	return u, nil
}

func (mode phoneRuntimeMode) topology(raw []byte) (phoneRuntimeConfig, error) {
	required := []string{"subject", "clientId"}
	if mode == privatePhoneMode {
		required = append(required, "origin", "issuer", "operatorOrigin", "databasePort")
	}
	fields, ok := askObject(raw, required)
	if !ok {
		return phoneRuntimeConfig{}, errPhoneRuntime
	}
	c := phoneRuntimeConfig{Origin: publicPhoneOrigin, Issuer: publicPhoneIssuer,
		OperatorOrigin: publicPhoneOperator, DatabasePort: publicPhoneDBPort}
	c.Subject, _ = jsonString(fields["subject"])
	c.ClientID, _ = jsonString(fields["clientId"])
	if !identityText(c.Subject) || !identityText(c.ClientID) {
		return phoneRuntimeConfig{}, errPhoneRuntime
	}
	if mode == publicPhoneMode {
		return c, nil
	}
	c.Origin, _ = jsonString(fields["origin"])
	c.Issuer, _ = jsonString(fields["issuer"])
	c.OperatorOrigin, _ = jsonString(fields["operatorOrigin"])
	c.DatabasePort, _ = jsonInt(fields["databasePort"])
	origin, err := privateApprovalURL(c.Origin)
	issuer, issuerErr := privateApprovalURL(c.Issuer)
	operator, operatorErr := privateApprovalURL(c.OperatorOrigin)
	if err != nil || issuerErr != nil || operatorErr != nil || origin.Path != "" || operator.Path != "" ||
		!phoneIssuerPath(issuer.Path) || origin.Hostname() == issuer.Hostname() || origin.Hostname() == operator.Hostname() ||
		issuer.Hostname() == operator.Hostname() || c.DatabasePort < 1 || c.DatabasePort > 65535 {
		return phoneRuntimeConfig{}, errPhoneRuntime
	}
	return c, nil
}

func (mode phoneRuntimeMode) dial(port string) func(context.Context, string, string) (net.Conn, error) {
	if mode == privatePhoneMode {
		return phoneLoopbackDial(port)
	}
	return nil
}

func (mode phoneRuntimeMode) database(port int, password string, roots *x509.CertPool) (*pgxpool.Config, error) {
	host, name, user, application := publicPhoneDBHost, publicPhoneDBName, publicPhoneDBUser, "dev-env-approval"
	if mode == privatePhoneMode {
		host, name, user, application = "localhost", privatePhoneDBName, privatePhoneDBName, "dev-env-approval-private"
	}
	config, err := postgresPoolConfig(host, user, password, roots)
	if err != nil {
		return nil, err
	}
	config.ConnConfig.Database = name
	config.ConnConfig.Port = uint16(port)
	config.ConnConfig.RuntimeParams["application_name"] = application
	if mode == privatePhoneMode {
		config.ConnConfig.DialFunc = mode.dial(strconv.Itoa(port))
		config.ConnConfig.LookupFunc = func(context.Context, string) ([]string, error) {
			return []string{"127.0.0.1"}, nil
		}
	} else {
		// pgx can take both settings from the environment while parsing.
		config.ConnConfig.SSLNegotiation = "postgres"
		config.ConnConfig.ChannelBinding = "prefer"
	}
	return config, nil
}

func loadPhoneRuntime(ctx context.Context, mode phoneRuntimeMode, root string, otherRoots ...string) (phoneRuntime, error) {
	for _, other := range otherRoots {
		if _, err := os.Lstat(other); !errors.Is(err, os.ErrNotExist) {
			return phoneRuntime{}, errPhoneRuntime
		}
	}
	mount, dataDir, err := loadPhoneConfigMount(root)
	if err != nil {
		return phoneRuntime{}, err
	}
	config := func(name string) ([]byte, error) { return readMountedBytes(dataDir, name, 64<<10) }
	secret := func(name string) (string, error) { return readMountedText(dataDir, name, 4096) }
	raw, err := config("config.json")
	if err != nil {
		return phoneRuntime{}, errPhoneRuntime
	}
	c, err := mode.topology(raw)
	if err != nil {
		return phoneRuntime{}, errPhoneRuntime
	}
	origin, _ := configuredURL(c.Origin)
	issuer, _ := configuredURL(c.Issuer)
	operator, _ := configuredURL(c.OperatorOrigin)

	certPEM, certErr := config("tls.crt")
	tlsKey, tlsKeyErr := config("tls.key")
	cert, err := tls.X509KeyPair(certPEM, tlsKey)
	if certErr != nil || tlsKeyErr != nil || err != nil || len(cert.Certificate) == 0 {
		return phoneRuntime{}, errPhoneRuntime
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	now := time.Now()
	if err != nil || !sanMatch(leaf, origin.Hostname()) || now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		return phoneRuntime{}, errPhoneRuntime
	}

	issuerCA, issuerErr := config("issuer-ca.crt")
	operatorCA, operatorErr := config("operator-ca.crt")
	dbCA, dbErr := config("db-ca.crt")
	clientSecret, secretErr := secret("oidc-secret")
	dbPassword, passwordErr := secret("db-password")
	key, keyErr := secret("phone-key")
	generation, genErr := secret("phone-generation")
	if issuerErr != nil || operatorErr != nil || dbErr != nil || secretErr != nil || passwordErr != nil ||
		keyErr != nil || genErr != nil || !bearerText(dbPassword) {
		return phoneRuntime{}, errPhoneRuntime
	}
	if _, err := operatorCredential(filepath.Join(dataDir, "operator-token"), now); err != nil {
		return phoneRuntime{}, errPhoneRuntime
	}

	person := portal.Principal{Issuer: c.Issuer, Subject: c.Subject}
	issuerBase, err := pinnedClient(issuerCA, issuer.Hostname(), phoneProviderTimeout, mode.dial(issuer.Port()))
	if err != nil {
		return phoneRuntime{}, errPhoneRuntime
	}
	provider, err := newPhoneAuthentik(person, c.ClientID, clientSecret, c.Origin, issuerBase.Transport, time.Now)
	if err != nil {
		return phoneRuntime{}, errPhoneRuntime
	}
	jwksURL := c.Issuer + "jwks/"
	keys, err := NewIssuerHTTPClient(c.Issuer, map[string]string{jwksURL: http.MethodGet},
		issuerBase.Transport, phoneProviderTimeout, phoneProviderLimit)
	if err != nil {
		return phoneRuntime{}, errPhoneRuntime
	}
	verifier, err := NewRemoteTokenVerifier(VerifierConfig{
		Issuer: c.Issuer, ClientID: c.ClientID, Algorithms: []string{oidc.RS256}, Now: time.Now,
	}, jwksURL, keys)
	if err != nil {
		return phoneRuntime{}, errPhoneRuntime
	}
	ops, err := pinnedClient(operatorCA, operator.Hostname(), phoneOperatorTimeout, mode.dial(operator.Port()))
	if err != nil {
		return phoneRuntime{}, errPhoneRuntime
	}
	asks := phoneAsks{mount: mount, source: AsksSource{client: ops, now: time.Now, privateOrigin: c.OperatorOrigin}}

	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(dbCA) {
		return phoneRuntime{}, errPhoneRuntime
	}
	poolConfig, err := mode.database(c.DatabasePort, dbPassword, roots)
	if err != nil {
		return phoneRuntime{}, errPhoneRuntime
	}

	db, err := newPostgresStore(PostgresConfig{Key: key, Generation: generation, Now: time.Now, Timeout: 9 * time.Second})
	if err != nil {
		return phoneRuntime{}, errPhoneRuntime
	}
	mainPoolConfig := poolConfig.Copy()
	mainPoolConfig.MaxConns = phoneWorkConnections + 1
	db.pool, err = pgxpool.NewWithConfig(ctx, mainPoolConfig)
	if err != nil {
		return phoneRuntime{}, errPhoneRuntime
	}
	removalPool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		db.Close()
		return phoneRuntime{}, errPhoneRuntime
	}
	allowRoot, network, address := publicPhoneAllowRoot, "tcp", publicPhoneListen
	if mode == privatePhoneMode {
		allowRoot = filepath.Join(filepath.Dir(root), phoneAllowMount)
		network, address = "tcp4", net.JoinHostPort("127.0.0.1", origin.Port())
	}
	store := phoneStore{
		db: db, person: person, removalPool: removalPool,
		allow: newPhoneAllowFiles(allowRoot, key, generation), cookies: newPhoneSessionCookies(key, generation, mode),
	}
	handler, err := newPhoneHTTP(store, provider, verifier, asks, c.Origin)
	if err != nil {
		removalPool.Close()
		db.Close()
		return phoneRuntime{}, errPhoneRuntime
	}
	return phoneRuntime{
		handler: phoneRuntimeGate(handler, origin.Host), phone: handler, network: network, address: address, store: db,
		tls: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}},
	}, nil
}

func phoneRuntimeGate(next http.Handler, host string) http.Handler {
	gate := productionGate(next, host)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
		gate.ServeHTTP(phoneNoTransform{w}, r)
	})
}

// The installed gate initializes Cache-Control, so finalize it at the point
// the phone response headers are sent, including implicit 200s from assets.
type phoneNoTransform struct{ http.ResponseWriter }

func (w phoneNoTransform) WriteHeader(status int) {
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.ResponseWriter.WriteHeader(status)
}

func (w phoneNoTransform) Write(body []byte) (int, error) {
	w.Header().Set("Cache-Control", "no-store, no-transform")
	return w.ResponseWriter.Write(body)
}

func phoneLoopbackDial(port string) func(context.Context, string, string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: phoneProviderTimeout}
	address := net.JoinHostPort("127.0.0.1", port)
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "tcp4", address)
	}
}

// ServePhoneApproval runs only on explicit command selection. Every backend
// dial and the TLS listener stay on loopback, even if DNS changes.
func ServePhoneApproval(ctx context.Context, root string) error {
	return servePhoneRuntime(ctx, privatePhoneMode, root, ProductionRoot, publicPhoneRoot)
}

// ServePublicPhoneApproval runs the fixed public-mode listener and clients.
func ServePublicPhoneApproval(ctx context.Context) error {
	return servePhoneRuntime(ctx, publicPhoneMode, publicPhoneRoot, ProductionRoot, PhoneApprovalRoot)
}

func servePhoneRuntime(ctx context.Context, mode phoneRuntimeMode, root string, otherRoots ...string) error {
	runtime, err := loadPhoneRuntime(ctx, mode, root, otherRoots...)
	if err != nil {
		return err
	}
	defer runtime.store.Close()
	defer runtime.phone.gate.store.removalPool.Close()
	listener, err := net.Listen(runtime.network, runtime.address)
	if err != nil {
		return errPhoneRuntime
	}
	defer func() { _ = listener.Close() }()
	server := &http.Server{
		Handler: runtime.handler, TLSConfig: runtime.tls, ErrorLog: log.New(logWriter{}, "", 0),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 20 * time.Second, WriteTimeout: 25 * time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	retryCtx, stopRetries := context.WithCancel(ctx)
	retriesDone := make(chan struct{})
	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		runtime.phone.gate.cleanupSetups(retryCtx)
	}()
	go func() {
		defer close(retriesDone)
		runtime.phone.gate.retryRemovals(retryCtx)
	}()
	defer func() {
		stopRetries()
		<-retriesDone
		<-cleanupDone
	}()
	serverErr := make(chan error, 1)
	go func() { serverErr <- server.Serve(tls.NewListener(listener, runtime.tls)) }()
	select {
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
		return nil
	case err := <-serverErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return errPhoneRuntime
	}
}
