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
)

var errPhoneRuntime = errors.New("private phone approval configuration unavailable")

type phoneRuntime struct {
	handler http.Handler
	phone   *phoneHTTP
	tls     *tls.Config
	store   *PostgresStore
	port    string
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

func loadPhoneRuntime(ctx context.Context, root, installedRoot string) (phoneRuntime, error) {
	if _, err := os.Lstat(installedRoot); !errors.Is(err, os.ErrNotExist) {
		return phoneRuntime{}, errPhoneRuntime
	}
	dir, err := os.ReadDir(root)
	if err != nil {
		return phoneRuntime{}, errPhoneRuntime
	}
	allowed := map[string]bool{
		"config.json": true, "issuer-ca.crt": true, "operator-ca.crt": true, "db-ca.crt": true,
		"tls.crt": true, "tls.key": true, "oidc-secret": true, "operator-token": true,
		"db-password": true, "phone-key": true, "phone-generation": true,
	}
	for _, file := range dir {
		if !allowed[file.Name()] || file.IsDir() {
			return phoneRuntime{}, errPhoneRuntime
		}
	}
	if len(dir) != len(allowed) {
		return phoneRuntime{}, errPhoneRuntime
	}

	config := func(name string) ([]byte, error) { return readMountedBytes(root, name, 64<<10) }
	secret := func(name string) (string, error) { return readMountedText(root, name, 4096) }
	raw, err := config("config.json")
	fields, ok := askObject(raw, []string{"origin", "issuer", "subject", "clientId", "operatorOrigin", "databasePort"})
	if err != nil || !ok {
		return phoneRuntime{}, errPhoneRuntime
	}
	var c phoneRuntimeConfig
	c.Origin, _ = jsonString(fields["origin"])
	c.Issuer, _ = jsonString(fields["issuer"])
	c.Subject, _ = jsonString(fields["subject"])
	c.ClientID, _ = jsonString(fields["clientId"])
	c.OperatorOrigin, _ = jsonString(fields["operatorOrigin"])
	c.DatabasePort, _ = jsonInt(fields["databasePort"])
	origin, err := privateApprovalURL(c.Origin)
	issuer, issuerErr := privateApprovalURL(c.Issuer)
	operator, operatorErr := privateApprovalURL(c.OperatorOrigin)
	if err != nil || issuerErr != nil || operatorErr != nil || origin.Path != "" || operator.Path != "" ||
		!phoneIssuerPath(issuer.Path) || origin.Hostname() == issuer.Hostname() || origin.Hostname() == operator.Hostname() ||
		issuer.Hostname() == operator.Hostname() || c.DatabasePort < 1 || c.DatabasePort > 65535 ||
		!identityText(c.Subject) || !identityText(c.ClientID) {
		return phoneRuntime{}, errPhoneRuntime
	}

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
	tokenPath := filepath.Join(root, "operator-token")
	if issuerErr != nil || operatorErr != nil || dbErr != nil || secretErr != nil || passwordErr != nil ||
		keyErr != nil || genErr != nil || !bearerText(dbPassword) {
		return phoneRuntime{}, errPhoneRuntime
	}
	if _, err := operatorCredential(tokenPath, now); err != nil {
		return phoneRuntime{}, errPhoneRuntime
	}

	person := portal.Principal{Issuer: c.Issuer, Subject: c.Subject}
	issuerBase, err := pinnedClient(issuerCA, issuer.Hostname(), phoneProviderTimeout, phoneLoopbackDial(issuer.Port()))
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
	ops, err := pinnedClient(operatorCA, operator.Hostname(), 2*time.Second, phoneLoopbackDial(operator.Port()))
	if err != nil {
		return phoneRuntime{}, errPhoneRuntime
	}
	asks := phoneAsks{&AsksSource{path: tokenPath, client: ops, now: time.Now, privateOrigin: c.OperatorOrigin}}

	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(dbCA) {
		return phoneRuntime{}, errPhoneRuntime
	}
	const dbName = "dev_env_approval_private"
	poolConfig, err := postgresPoolConfig("localhost", dbName, dbPassword, roots)
	if err != nil {
		return phoneRuntime{}, errPhoneRuntime
	}
	poolConfig.ConnConfig.Database = dbName
	poolConfig.ConnConfig.Port = uint16(c.DatabasePort)
	poolConfig.ConnConfig.DialFunc = phoneLoopbackDial(strconv.Itoa(c.DatabasePort))
	poolConfig.ConnConfig.LookupFunc = func(context.Context, string) ([]string, error) {
		return []string{"127.0.0.1"}, nil
	}
	poolConfig.ConnConfig.RuntimeParams["application_name"] = "dev-env-approval-private"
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
	allow := newPhoneAllowFiles(filepath.Join(filepath.Dir(root), phoneAllowMount), key, generation)
	handler, err := newPhoneHTTP(phoneStore{db: db, person: person, removalPool: removalPool, allow: allow}, provider, verifier, asks, c.Origin)
	if err != nil {
		removalPool.Close()
		db.Close()
		return phoneRuntime{}, errPhoneRuntime
	}
	return phoneRuntime{
		handler: phonePrivateGate(handler, origin.Host), phone: handler, port: origin.Port(), store: db,
		tls: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}},
	}, nil
}

func phonePrivateGate(next http.Handler, host string) http.Handler {
	gate := productionGate(next, host)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
		gate.ServeHTTP(w, r)
	})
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
	runtime, err := loadPhoneRuntime(ctx, root, ProductionRoot)
	if err != nil {
		return err
	}
	defer runtime.store.Close()
	defer runtime.phone.gate.store.removalPool.Close()
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", runtime.port))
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
