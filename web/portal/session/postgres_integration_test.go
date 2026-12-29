package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/web/portal"
)

// The hosted go-test step sets PORTAL_REQUIRE_DISPOSABLE_PROOF. A missing
// database then fails that process. A local run without that variable still
// skips. This suite refuses non-loopback DBs and uses disposable identities.
// A skip is not DB evidence.
func integrationPools(t *testing.T) (*pgxpool.Pool, *PostgresStore, *PostgresStore) {
	t.Helper()
	dsn := os.Getenv("PORTAL_TEST_DATABASE_URL")
	requireHostedProof(t, dsn == "", "disposable PostgreSQL not configured; no DB proof")
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme != "postgres" || u.Hostname() != "localhost" || u.Path != "/dev_env_v2_portal" || u.Query().Get("sslmode") != "verify-full" {
		t.Fatal("integration DB must be disposable loopback with verified TLS")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal("fixture admin connection configuration failed")
	}
	t.Cleanup(admin.Close)
	if admin.Ping(ctx) != nil {
		t.Fatal("disposable PostgreSQL unavailable")
	}
	bootstrap := `CREATE ROLE dev_env_v2_portal_migrator NOLOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
CREATE ROLE dev_env_v2_portal_runtime LOGIN PASSWORD 'synthetic-ci-only-password' NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
REVOKE ALL ON DATABASE dev_env_v2_portal FROM PUBLIC;
GRANT CONNECT ON DATABASE dev_env_v2_portal TO dev_env_v2_portal_runtime;
REVOKE ALL ON SCHEMA public FROM PUBLIC;
CREATE SCHEMA portal AUTHORIZATION dev_env_v2_portal_migrator;
CREATE TABLE public.fixture_private (value text);
SET ROLE dev_env_v2_portal_migrator;`
	conn, err := admin.Acquire(ctx)
	if err != nil {
		t.Fatal("fixture admin acquire failed")
	}
	defer conn.Release()
	if _, err = conn.Exec(ctx, bootstrap); err != nil {
		t.Fatal("fixture bootstrap failed")
	}
	migration, err := os.ReadFile("migrations/001_sessions.sql")
	if err != nil {
		t.Fatal("migration fixture absent")
	}
	if _, err = conn.Exec(ctx, string(migration)); err != nil {
		t.Fatal("fixture migration failed")
	}
	if _, err = conn.Exec(ctx, `RESET ROLE; REVOKE ALL ON SCHEMA portal FROM PUBLIC;
GRANT USAGE ON SCHEMA portal TO dev_env_v2_portal_runtime;
GRANT SELECT,INSERT,DELETE ON portal.pending_logins,portal.sessions TO dev_env_v2_portal_runtime;`); err != nil {
		t.Fatal("fixture grant failed")
	}
	newReplica := func() *PostgresStore {
		s := fixtureStore(t)
		c := integrationRuntimeConfig(t)
		pool, err := pgxpool.NewWithConfig(ctx, c)
		if err != nil {
			t.Fatal("fixture runtime pool failed")
		}
		s.pool = pool
		t.Cleanup(s.Close)
		return s
	}
	return admin, newReplica(), newReplica()
}

func integrationRuntimeConfig(t *testing.T) *pgxpool.Config {
	t.Helper()
	u, err := url.Parse(os.Getenv("PORTAL_TEST_DATABASE_URL"))
	if err != nil || u.Hostname() != "localhost" {
		t.Fatal("fixture config must be loopback")
	}
	ca, err := os.ReadFile(u.Query().Get("sslrootcert"))
	if err != nil {
		t.Fatal("fixture CA missing")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("fixture CA invalid")
	}
	c, err := postgresPoolConfig("localhost", "dev_env_v2_portal_runtime", "synthetic-ci-only-password", roots)
	if err != nil {
		t.Fatal("production pool config failed")
	}
	return c
}

func requireSQLState(t *testing.T, err error, want string) {
	t.Helper()
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != want {
		t.Fatalf("expected SQLSTATE %s (error type %T)", want, err)
	}
}

func TestPostgresIntegration(t *testing.T) {
	admin, a, b := integrationPools(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	login := Login{State: strings.Repeat("s", 43), Nonce: strings.Repeat("n", 43), Verifier: strings.Repeat("v", 43), ExpiresAt: now.Add(time.Minute)}
	record := Record{Principal: portal.Principal{Issuer: "https://issuer.example/portal/", Subject: "synthetic-subject"}, CSRF: strings.Repeat("c", 43), CreatedAt: now.Add(-time.Second), IdleExpiresAt: now.Add(time.Minute), ExpiresAt: now.Add(time.Minute), accessToken: "SYNTHETIC-TOKEN-CANARY", tokenExpiresAt: now.Add(time.Hour)}
	handle := func(label string) Handle { return sha256.Sum256([]byte(label)) }

	t.Run("aggregate-login-admission", func(t *testing.T) { testSharedLoginAdmission(t, admin, a, b) })

	t.Run("wrong-state-does-not-consume-and-two-pools-take-once", func(t *testing.T) {
		h := handle("atomic-login")
		if a.PutLogin(ctx, h, login) != nil {
			t.Fatal("insert login failed")
		}
		if _, err := b.TakeLogin(ctx, h, strings.Repeat("x", 43), now); !errors.Is(err, portal.ErrDenied) {
			t.Fatal("wrong state accepted")
		}
		if !errors.Is(b.PutLogin(ctx, h, login), portal.ErrDenied) {
			t.Fatal("collision replaced login")
		}
		start := make(chan struct{})
		results := make(chan error, 2)
		for _, store := range []*PostgresStore{a, b} {
			go func(s *PostgresStore) { <-start; _, err := s.TakeLogin(ctx, h, login.State, now); results <- err }(store)
		}
		close(start)
		ok, denied := 0, 0
		for i := 0; i < 2; i++ {
			err := <-results
			if err == nil {
				ok++
			} else if errors.Is(err, portal.ErrDenied) {
				denied++
			} else {
				t.Fatal("database atomic consumption failed")
			}
		}
		if ok != 1 || denied != 1 {
			t.Fatal("cross-pool transaction consumed more than once")
		}
	})

	t.Run("insert-only-session-and-cross-pool-revoke", func(t *testing.T) {
		h := handle("session-revoke")
		if a.PutSession(ctx, h, record) != nil {
			t.Fatal("session insert failed")
		}
		changed := record
		changed.accessToken = "replacement-canary"
		if !errors.Is(b.PutSession(ctx, h, changed), portal.ErrDenied) {
			t.Fatal("collision replaced session")
		}
		got, err := b.GetSession(ctx, h)
		if err != nil || got.accessToken != record.accessToken {
			t.Fatal("fresh replica read lost exact session credential")
		}
		if b.RevokeSession(ctx, h) != nil {
			t.Fatal("durable revoke failed")
		}
		if _, err := a.GetSession(ctx, h); !errors.Is(err, portal.ErrDenied) {
			t.Fatal("other replica authorized revoked session")
		}
	})

	t.Run("database-expiry-and-encryption", func(t *testing.T) {
		h := handle("encryption")
		if a.PutSession(ctx, h, record) != nil {
			t.Fatal("insert failed")
		}
		var payload, storedHandle []byte
		if admin.QueryRow(ctx, "SELECT handle,payload FROM portal.sessions WHERE handle=$1", h[:]).Scan(&storedHandle, &payload) != nil {
			t.Fatal("fixture row read failed")
		}
		for _, secret := range []string{record.accessToken, record.CSRF, record.Principal.Subject} {
			if bytes.Contains(payload, []byte(secret)) {
				t.Fatal("plaintext secret in database")
			}
		}
		if !bytes.Equal(storedHandle, h[:]) {
			t.Fatal("handle digest not stored")
		}
		payload[len(payload)-1] ^= 1
		if _, err := admin.Exec(ctx, "UPDATE portal.sessions SET payload=$2 WHERE handle=$1", h[:], payload); err != nil {
			t.Fatal("fixture tamper failed")
		}
		if _, err := b.GetSession(ctx, h); !errors.Is(err, portal.ErrUnavailable) {
			t.Fatal("tampered ciphertext authorized")
		}
		l := login
		// Independent of how long earlier SQL subtests took on the hosted runner.
		l.ExpiresAt = time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond)
		l.ReturnTarget = AsksPath + "?ask=ask-0123456789abcdef"
		lh := handle("expired-login")
		if a.PutLogin(ctx, lh, l) != nil {
			t.Fatal("expiry fixture insert failed")
		}
		want := Login{ReturnTarget: l.ReturnTarget}
		if got, err := b.TakeLogin(ctx, lh, l.State, l.ExpiresAt); !errors.Is(err, portal.ErrDenied) || got != want {
			t.Fatal("expired transaction did not return only its retry target")
		}
		if got, err := a.TakeLogin(ctx, lh, l.State, l.ExpiresAt); !errors.Is(err, portal.ErrDenied) || got != (Login{}) {
			t.Fatal("another replica recovered a consumed transaction")
		}
	})

	t.Run("database-clock-overrides-lagging-application-clock", func(t *testing.T) {
		h := handle("db-clock")
		if a.PutSession(ctx, h, record) != nil {
			t.Fatal("clock fixture insert failed")
		}
		if _, err := admin.Exec(ctx, "UPDATE portal.sessions SET expires_at=clock_timestamp()-interval '1 second' WHERE handle=$1", h[:]); err != nil {
			t.Fatal("clock fixture failed")
		}
		a.now = func() time.Time { return now.Add(-time.Hour) }
		defer func() { a.now = time.Now }()
		if _, err := a.GetSession(ctx, h); !errors.Is(err, portal.ErrDenied) {
			t.Fatal("lagging app clock bypassed database expiry")
		}
		l := login
		l.ExpiresAt = now.Add(-time.Minute)
		l.ReturnTarget = AsksPath
		lh := handle("db-clock-login")
		if err := a.PutLogin(ctx, lh, l); err != nil {
			t.Fatal("clock fixture login insert failed")
		}
		if got, err := b.TakeLogin(ctx, lh, l.State, a.now()); !errors.Is(err, portal.ErrDenied) || got != (Login{ReturnTarget: AsksPath}) {
			t.Fatal("database expiry did not restrict the matched login to recovery")
		}
	})

	t.Run("restore-is-denied-only-by-generation-rotation", func(t *testing.T) {
		h, lh := handle("restored-session"), handle("restored-login")
		if a.PutSession(ctx, h, record) != nil || a.PutLogin(ctx, lh, login) != nil {
			t.Fatal("restore fixtures failed")
		}
		var sessionCipher, loginCipher []byte
		if admin.QueryRow(ctx, "SELECT payload FROM portal.sessions WHERE handle=$1", h[:]).Scan(&sessionCipher) != nil || admin.QueryRow(ctx, "SELECT payload FROM portal.pending_logins WHERE handle=$1", lh[:]).Scan(&loginCipher) != nil {
			t.Fatal("snapshot fixture read failed")
		}
		if b.RevokeSession(ctx, h) != nil {
			t.Fatal("fixture revoke failed")
		}
		if _, err := b.TakeLogin(ctx, lh, login.State, now); err != nil {
			t.Fatal("fixture consume failed")
		}
		// Simulate restored pre-revocation/consumption rows with real SQL.
		if _, err := admin.Exec(ctx, "INSERT INTO portal.sessions (handle,generation,version,expires_at,payload) VALUES ($1,$2,1,$3,$4)", h[:], a.generation, record.ExpiresAt, sessionCipher); err != nil {
			t.Fatal("restore fixture failed")
		}
		state := sha256.Sum256([]byte(login.State))
		if _, err := admin.Exec(ctx, "INSERT INTO portal.pending_logins (handle,generation,version,state_digest,expires_at,payload) VALUES ($1,$2,1,$3,$4,$5)", lh[:], a.generation, state[:], login.ExpiresAt, loginCipher); err != nil {
			t.Fatal("restore fixture failed")
		}
		// Rotating SESSION_GENERATION invalidates every restored row.
		oldGeneration := b.generation
		b.generation = strings.Repeat("h", 32)
		if _, err := b.GetSession(ctx, h); !errors.Is(err, portal.ErrDenied) {
			t.Fatal("rotated generation authorized a restored session")
		}
		if _, err := b.TakeLogin(ctx, lh, login.State, now); !errors.Is(err, portal.ErrDenied) {
			t.Fatal("rotated generation consumed a restored login")
		}
		b.generation = oldGeneration
		// Accepted residual risk (Tom, 2026-10-26): without rotation, a restored
		// revoked session authenticates again until it expires.
		if _, err := a.GetSession(ctx, h); err != nil {
			t.Fatal("restored session differs from the accepted residual risk")
		}
	})

	t.Run("actual-parallel-callback-and-cross-replica-logout", func(t *testing.T) {
		f := setupAuth(t)
		f.now = now
		f.e.config.Store = a
		f.begin(t)
		other := *f.e
		other.config = f.e.config
		other.config.Store = b
		responses := make(chan *httptest.ResponseRecorder, 2)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, engine := range []*Engine{f.e, &other} {
			wg.Add(1)
			go func(e *Engine) {
				defer wg.Done()
				<-start
				w := httptest.NewRecorder()
				e.ServeHTTP(w, f.callback.Clone(ctx))
				responses <- w
			}(engine)
		}
		close(start)
		wg.Wait()
		close(responses)
		success := 0
		for w := range responses {
			if w.Code == 303 {
				success++
				f.session = findCookie(t, w, sessionCookie)
			} else if w.Code != 403 {
				t.Fatal("parallel callback failed unexpectedly")
			}
		}
		if success != 1 || f.exchanges != 1 {
			t.Fatal("parallel callbacks exchanged twice")
		}
		r := f.request("GET", LandingPath, "")
		h, _ := requestHandle(r, sessionCookie)
		stored, err := b.GetSession(ctx, h)
		if err != nil {
			t.Fatal("second replica did not read session")
		}
		logout := f.request("POST", "/auth/logout", "csrf="+stored.CSRF)
		logout.Header.Set("Origin", "https://portal.example")
		logout.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		other.ServeHTTP(w, logout)
		if w.Code != 200 {
			t.Fatal("second replica logout failed")
		}
		if _, err := f.e.Authenticate(r); !errors.Is(err, portal.ErrDenied) {
			t.Fatal("first replica accepted cross-replica logout")
		}
	})

	t.Run("least-privilege-and-TLS-HBA-negatives", func(t *testing.T) {
		for _, sql := range []string{"UPDATE portal.sessions SET expires_at=expires_at", "UPDATE portal.pending_logins SET expires_at=expires_at", "CREATE TABLE portal.forbidden (v int)", "CREATE SCHEMA forbidden", "CREATE TEMP TABLE forbidden (v int)", "CREATE ROLE forbidden", "SELECT * FROM public.fixture_private", "SET ROLE dev_env_v2_portal_migrator", "TRUNCATE portal.sessions", "TRUNCATE portal.pending_logins"} {
			_, err := a.pool.Exec(ctx, sql)
			requireSQLState(t, err, "42501")
		}
		for _, mode := range []string{"other-database", "plaintext", "wrong-hostname", "untrusted-CA"} {
			c := integrationRuntimeConfig(t)
			switch mode {
			case "other-database":
				c.ConnConfig.Database = "postgres"
			case "plaintext":
				c.ConnConfig.TLSConfig = nil
				c.ConnConfig.Fallbacks = nil
			case "wrong-hostname":
				c.ConnConfig.TLSConfig.ServerName = "wrong.example"
			case "untrusted-CA":
				c.ConnConfig.TLSConfig.RootCAs = nil
			}
			pool, err := pgxpool.NewWithConfig(ctx, c)
			if err != nil {
				t.Fatal("negative pool config invalid before network proof")
			}
			err = pool.Ping(ctx)
			pool.Close()
			if err == nil {
				t.Fatalf("%s connection accepted", mode)
			}
			switch mode {
			case "other-database", "plaintext":
				requireSQLState(t, err, "28000")
			case "wrong-hostname":
				var hostname x509.HostnameError
				if !errors.As(err, &hostname) {
					t.Fatalf("expected x509 hostname failure, got %T", err)
				}
			case "untrusted-CA":
				var authority x509.UnknownAuthorityError
				if !errors.As(err, &authority) {
					t.Fatalf("expected x509 CA failure, got %T", err)
				}
			}
		}
	})

	t.Run("shared-insert-ceiling-and-bounded-expiry-cleanup", func(t *testing.T) {
		// This sequential subtest owns a fresh pending-login fixture. Remove
		// earlier rows so cleanup's arbitrary LIMIT cannot depend on their age.
		if _, err := admin.Exec(ctx, "DELETE FROM portal.pending_logins"); err != nil {
			t.Fatal("pending fixture reset failed")
		}
		fresh := time.Now().UTC().Truncate(time.Microsecond)
		l := login
		l.ExpiresAt = fresh.Add(time.Minute)
		// A finite 256-row capacity fixture, not a load/stress test. No concurrent loop.
		_, err := admin.Exec(ctx, `INSERT INTO portal.pending_logins(handle,generation,version,state_digest,expires_at,payload)
   SELECT decode(lpad(to_hex(i),64,'0'),'hex'),$1,1,$2,$3,$4 FROM generate_series(1000,1255) AS i`, a.generation, make([]byte, 32), l.ExpiresAt, make([]byte, 28))
		if err != nil {
			t.Fatal("bounded capacity fixture failed")
		}
		defer func() { _, _ = admin.Exec(ctx, "DELETE FROM portal.pending_logins WHERE payload=$1", make([]byte, 28)) }()
		if !errors.Is(a.PutLogin(ctx, Handle{199}, l), portal.ErrUnavailable) {
			t.Fatal("shared pending-login cardinality bound bypassed")
		}
		if _, err := admin.Exec(ctx, "UPDATE portal.pending_logins SET expires_at=clock_timestamp()-interval '1 second' WHERE payload=$1", make([]byte, 28)); err != nil {
			t.Fatal("cleanup fixture failed")
		}
		if b.PutLogin(ctx, Handle{200}, l) != nil {
			t.Fatal("bounded cleanup failed to admit legitimate login")
		}
		var remaining int
		if admin.QueryRow(ctx, "SELECT count(*) FROM portal.pending_logins WHERE payload=$1", make([]byte, 28)).Scan(&remaining) != nil || remaining != 224 {
			t.Fatal("cleanup did not remove exactly 32 expired rows")
		}
	})

	t.Run("paused-insert-admission-does-not-block-revoke-or-callback", func(t *testing.T) { testInsertDoesNotBlockRevocation(t, a, b, record) })

	t.Run("overlapping-legitimate-inserts-wait-and-both-complete", func(t *testing.T) { testOverlappingLegitimateInserts(t, admin, a, b, record) })

	t.Run("actual-lost-commit-response-discards-write-result-and-read-payload", func(t *testing.T) { testActualLostCommitResponse(t, admin, record) })

	t.Run("physical-failover-needs-no-human-action", func(t *testing.T) { testDisposableFailover(t, a) })

	t.Run("immutable-command-reservations", func(t *testing.T) { testImmutableCommandReservations(t, admin, a, b, record) })
	t.Run("command-capacity-backpressure", func(t *testing.T) { testCommandCapacityBackpressure(t, admin, a, b, record) })
	t.Run("command-lost-commit-response", func(t *testing.T) { testCommandLostCommitResponse(t, admin, a, b, record) })

	t.Run("outage-has-no-fallback", func(t *testing.T) {
		a.Close()
		if _, err := a.GetSession(ctx, handle("outage")); !errors.Is(err, portal.ErrUnavailable) {
			t.Fatal("closed primary store fell back")
		}
	})
}

func hostedProofDisposition(requireProof, missing bool) string {
	if !missing {
		return "run"
	}
	if requireProof {
		return "fail"
	}
	return "skip"
}

func hostedFailoverInputMissing() bool {
	return os.Getenv("GITHUB_ACTIONS") != "true" || os.Getenv("PORTAL_POSTGRES_CONTAINER") == ""
}

func requireHostedProof(t *testing.T, missing bool, reason string) {
	t.Helper()
	switch hostedProofDisposition(os.Getenv("PORTAL_REQUIRE_DISPOSABLE_PROOF") == "1", missing) {
	case "run":
		return
	case "fail":
		t.Fatalf("required hosted proof missing: %s", reason)
	default:
		t.Skip(reason)
	}
}

func TestHostedProofMissingInputFailsOnlyWhenRequired(t *testing.T) {
	if hostedProofDisposition(false, true) != "skip" || hostedProofDisposition(true, true) != "fail" || hostedProofDisposition(true, false) != "run" || hostedProofDisposition(false, false) != "run" {
		t.Fatal("hosted proof missing-input disposition changed")
	}
}

// These checks run against the existing restricted runtime role, two pools and
// the original migration. A missing disposable DB is a skip, not evidence.
func testImmutableCommandReservations(t *testing.T, admin *pgxpool.Pool, a, b *PostgresStore, record Record) {
	ctx := context.Background()
	h := sha256.Sum256([]byte("immutable-command-auth"))
	if err := a.PutSession(ctx, h, record); err != nil {
		t.Fatal("auth session insert failed")
	}
	defer func() {
		_, _ = admin.Exec(ctx, "DELETE FROM portal.sessions WHERE handle=$1 OR handle=$2 OR handle=$3", h[:], commandKeyBytes(h, "command-request-001", "reservation"), commandKeyBytes(h, "command-request-001", "terminal"))
	}()
	wanted := commandReservation{RequestID: "command-request-001", SessionName: "agent-a", SessionUID: "uid-a", Digest: sha256.Sum256([]byte("synthetic text"))}
	start := make(chan struct{})
	type result struct {
		created bool
		err     error
	}
	results := make(chan result, 2)
	for _, s := range []*PostgresStore{a, b} {
		go func(s *PostgresStore) { <-start; c, e := s.reserveCommand(ctx, h, wanted); results <- result{c, e} }(s)
	}
	close(start)
	created := 0
	for i := 0; i < 2; i++ {
		r := <-results
		if r.err != nil {
			t.Fatal("concurrent reservation failed")
		}
		if r.created {
			created++
		}
	}
	if created != 1 {
		t.Fatal("reservation was not unique")
	}
	reservation, terminal, err := b.readCommand(ctx, h, wanted.RequestID)
	if err != nil || terminal != nil || reservation.Digest != wanted.Digest {
		t.Fatal("pending reservation was not preserved")
	}
	conflict := wanted
	conflict.Digest = sha256.Sum256([]byte("other text"))
	if _, err = b.reserveCommand(ctx, h, conflict); !errors.Is(err, portal.ErrDenied) {
		t.Fatal("changed payload accepted")
	}
	for _, purpose := range []string{"reservation", "terminal"} {
		if _, err := a.GetSession(ctx, commandKey(h, wanted.RequestID, purpose)); err == nil {
			t.Fatal("command key authenticated as session")
		}
	}
	receipt := apiv1.PortalMessageReceipt{RequestID: wanted.RequestID, SessionName: wanted.SessionName, SessionUID: wanted.SessionUID, ResolvedPodUID: "pod-a", ObservedAt: time.Now().UTC().Truncate(time.Microsecond), TransportStatus: apiv1.PortalTransportDelivered, Reason: "delivered"}
	if err = b.finishCommand(ctx, h, reservation, receipt); err != nil {
		t.Fatal("terminal insert failed")
	}
	_, terminal, err = a.readCommand(ctx, h, wanted.RequestID)
	if err != nil || terminal == nil || *terminal != receipt {
		t.Fatal("terminal not shared across replicas")
	}
	if _, err = b.GetSession(ctx, commandKey(h, wanted.RequestID, "terminal")); err == nil {
		t.Fatal("terminal authenticated as session")
	}
	if c, err := a.reserveCommand(ctx, h, wanted); err != nil || c {
		t.Fatal("terminal replay admitted")
	}
	if err = b.RevokeSession(ctx, h); err != nil {
		t.Fatal("revoke failed")
	}
	if _, _, err = a.readCommand(ctx, h, wanted.RequestID); !errors.Is(err, portal.ErrDenied) {
		t.Fatal("revoked session read accepted")
	}
	if _, err = a.reserveCommand(ctx, h, wanted); !errors.Is(err, portal.ErrDenied) {
		t.Fatal("revoked session reservation accepted")
	}
	if _, err = b.GetSession(ctx, h); !errors.Is(err, portal.ErrDenied) {
		t.Fatal("auth row resurrected")
	}
}

func commandKeyBytes(h Handle, id, purpose string) []byte {
	key := commandKey(h, id, purpose)
	return key[:]
}

func testCommandCapacityBackpressure(t *testing.T, admin *pgxpool.Pool, a, b *PostgresStore, record Record) {
	ctx := context.Background()
	h := sha256.Sum256([]byte("command-capacity-auth"))
	id := "command-capacity-001"
	if a.PutSession(ctx, h, record) != nil {
		t.Fatal("auth insert failed")
	}
	defer func() {
		_, _ = admin.Exec(ctx, "DELETE FROM portal.sessions WHERE handle=$1 OR handle=$2 OR payload=$3", h[:], commandKeyBytes(h, id, "reservation"), make([]byte, 28))
	}()
	wanted := commandReservation{RequestID: id, SessionName: "agent-a", SessionUID: "uid-a", Digest: sha256.Sum256([]byte("fixture"))}
	if created, err := a.reserveCommand(ctx, h, wanted); err != nil || !created {
		t.Fatal("reservation failed")
	}
	reservation, _, err := b.readCommand(ctx, h, id)
	if err != nil {
		t.Fatal("read failed")
	}
	var count int
	if admin.QueryRow(ctx, "SELECT count(*) FROM portal.sessions").Scan(&count) != nil || count >= 256 {
		t.Fatal("fixture capacity unavailable")
	}
	_, err = admin.Exec(ctx, `INSERT INTO portal.sessions(handle,generation,version,expires_at,payload)
 SELECT decode(lpad(to_hex(n),64,'0'),'hex'),$1,1,clock_timestamp()+interval '10 minutes',$2
 FROM generate_series(1000,1000+$3-1) n`, a.generation, make([]byte, 28), 256-count)
	if err != nil {
		t.Fatal("capacity fixture failed")
	}
	receipt := apiv1.PortalMessageReceipt{RequestID: id, SessionName: wanted.SessionName, SessionUID: wanted.SessionUID, ObservedAt: time.Now().UTC(), TransportStatus: apiv1.PortalTransportUnknown, Reason: "unknown"}
	if !errors.Is(a.finishCommand(ctx, h, reservation, receipt), portal.ErrUnavailable) {
		t.Fatal("terminal bypassed shared cap")
	}
	if _, terminal, err := b.readCommand(ctx, h, id); err != nil || terminal != nil {
		t.Fatal("unrecorded terminal did not remain unknown")
	}
	if created, err := b.reserveCommand(ctx, h, wanted); err != nil || created {
		t.Fatal("saturation allowed replay")
	}
	if !errors.Is(a.PutSession(ctx, sha256.Sum256([]byte("login-under-command-pressure")), record), portal.ErrUnavailable) {
		t.Fatal("login pressure not enforced")
	}
}

func testCommandLostCommitResponse(t *testing.T, admin *pgxpool.Pool, a, b *PostgresStore, record Record) {
	ctx := context.Background()
	h := sha256.Sum256([]byte("command-commit-loss-auth"))
	id := "command-commitloss-001"
	if a.PutSession(ctx, h, record) != nil {
		t.Fatal("auth fixture failed")
	}
	defer func() {
		_, _ = admin.Exec(ctx, "DELETE FROM portal.sessions WHERE handle=$1 OR handle=$2", h[:], commandKeyBytes(h, id, "reservation"))
	}()
	s := fixtureStore(t)
	pool, result := commitLossPool(t)
	s.pool = pool
	wanted := commandReservation{RequestID: id, SessionName: "agent-a", SessionUID: "uid-a", Digest: sha256.Sum256([]byte("fixture"))}
	if created, err := s.reserveCommand(ctx, h, wanted); created || !errors.Is(err, portal.ErrUnavailable) {
		t.Fatal("ambiguous commit admitted execution")
	}
	if <-result != 1 {
		t.Fatal("fixture did not suppress commit response")
	}
	_, terminal, err := b.readCommand(ctx, h, id)
	if err != nil || terminal != nil {
		t.Fatal("committed reservation missing or not unknown")
	}
	if created, err := a.reserveCommand(ctx, h, wanted); err != nil || created {
		t.Fatal("ambiguous commit allowed re-execution")
	}
}

func TestCommandReceiptDomainsAndBounds(t *testing.T) {
	h := sha256.Sum256([]byte("browser session"))
	reservation := commandKey(h, "request-0000000001", "reservation")
	if reservation == h || reservation == commandKey(h, "request-0000000001", "terminal") || reservation == commandKey(h, "request-0000000002", "reservation") {
		t.Fatal("command key domain collision")
	}
	for _, id := range []string{"request-0000000001", strings.Repeat("A", 128)} {
		if !validCommandID(id) {
			t.Fatal("valid ID rejected")
		}
	}
	for _, id := range []string{"short", strings.Repeat("A", 129), "request-with space"} {
		if validCommandID(id) {
			t.Fatal("invalid ID accepted")
		}
	}
	s := fixtureStore(t)
	expiry := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	data, err := s.encrypt(s.row("portal_command_reservation", reservation, expiry, [32]byte{}), commandReservation{RequestID: "request-0000000001"})
	if err != nil {
		t.Fatal("reservation encrypt failed")
	}
	var auth sessionPayload
	if s.decrypt(s.row("session", reservation, expiry, [32]byte{}), data, &auth) == nil {
		t.Fatal("command ciphertext accepted as authentication")
	}
	if !validCommandReason(apiv1.PortalTransportDelivered, "delivered") || validCommandReason(apiv1.PortalTransportDelivered, "SYNTHETIC-SECRET") {
		t.Fatal("receipt reason is not bounded to static codes")
	}
}
