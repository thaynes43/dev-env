// Loaded into package session by go's overlay for the disposable walk only.
package session

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/thaynes43/dev-env/web/portal"
)

// Keep a copy of the actual enrolled row. The age operation uses the same
// encoder and key as the runtime, changing just its authenticated setup time.
func TestWalkDatabaseControl(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	read := func(name string) []byte {
		t.Helper()
		raw, err := os.ReadFile("/walk/runtime/" + name)
		if err != nil {
			t.Fatalf("read fixture file %s", name)
		}
		return raw
	}
	mode := phoneRuntimeMode(os.Getenv("WALK_MODE") == "public")
	config, err := mode.topology(read("config.json"))
	if err != nil {
		t.Fatal("read fixture config")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(read("db-ca.crt")) {
		t.Fatal("read fixture database CA")
	}
	dbHost, tlsHost, dbName := "approval-db", "localhost", privatePhoneDBName
	if mode == publicPhoneMode {
		dbHost, tlsHost, dbName = publicPhoneDBHost, publicPhoneDBHost, publicPhoneDBName
	}
	connConfig, err := pgx.ParseConfig(fmt.Sprintf("postgres://postgres@%s:5432/%s?sslmode=verify-full", dbHost, dbName))
	if err != nil {
		t.Fatal("configure fixture database control")
	}
	connConfig.TLSConfig = &tls.Config{RootCAs: roots, ServerName: tlsHost, MinVersion: tls.VersionTLS12}
	connConfig.Password = os.Getenv("WALK_DB_ADMIN")
	if connConfig.Password == "" {
		t.Fatal("missing fixture database control password")
	}
	conn, err := pgx.ConnectConfig(ctx, connConfig)
	if err != nil {
		t.Fatal("connect to fixture database")
	}
	defer func() { _ = conn.Close(ctx) }()
	key := os.Getenv("WALK_ROW")
	if key != "up" && key != "outage" && key != "expiry" && key != "outage-pending" {
		t.Fatal("unknown fixture row label")
	}
	var state string
	switch os.Getenv("WALK_DB_ACTION") {
	case "backup":
		_, err = conn.Exec(ctx, `INSERT INTO fixture.backups
			SELECT $1, p.* FROM portal.approval_phones p
			WHERE NOT removed ORDER BY expires_at DESC LIMIT 1`, key)
		if err == nil {
			state = "saved"
		}
	case "save-pending":
		var tag pgconn.CommandTag
		tag, err = conn.Exec(ctx, `INSERT INTO fixture.backups
			SELECT 'outage-pending', p.* FROM portal.approval_phones p
			JOIN fixture.backups b USING(phone_id)
			WHERE b.label=$1 AND p.removed AND NOT p.revoked`, key)
		if err == nil && tag.RowsAffected() == 1 {
			state = "saved"
		}
	case "status":
		err = conn.QueryRow(ctx, `SELECT CASE WHEN p.revoked THEN 'revoked' WHEN p.removed THEN 'pending' ELSE 'active' END
			FROM portal.approval_phones p JOIN fixture.backups b USING(phone_id) WHERE b.label=$1`, key).Scan(&state)
	case "restore":
		_, err = conn.Exec(ctx, `UPDATE portal.approval_phones p SET removed=b.removed, revoked=b.revoked, payload=b.payload,
			expires_at=b.expires_at FROM fixture.backups b WHERE b.label=$1 AND p.phone_id=b.phone_id`, key)
		if err == nil {
			state = "restored"
		}
	case "age":
		db, createErr := newPostgresStore(PostgresConfig{Key: string(read("phone-key")), Generation: string(read("phone-generation")),
			Now: time.Now, Timeout: 5 * time.Second})
		if createErr != nil {
			t.Fatal("configure fixture row codec")
		}
		store := phoneStore{db: db, person: portal.Principal{Issuer: config.Issuer, Subject: config.Subject}}
		var id Handle
		var raw []byte
		err = conn.QueryRow(ctx, "SELECT phone_id FROM fixture.backups WHERE label=$1", key).Scan(&raw)
		if err != nil || len(raw) != len(id) {
			t.Fatal("find enrolled fixture row")
		}
		copy(id[:], raw)
		p, readErr := store.readPhone(ctx, conn, id, "")
		if readErr != nil || p.Removed {
			t.Fatal("open enrolled fixture row")
		}
		p.SetupAt = time.Now().UTC().Truncate(time.Microsecond).Add(-phoneLifetime - time.Second)
		expiry, ciphertext, encodeErr := store.encodePhone(id, p)
		if encodeErr != nil {
			t.Fatal("reseal the enrolled fixture row")
		}
		_, err = conn.Exec(ctx, "UPDATE portal.approval_phones SET expires_at=$1,payload=$2 WHERE phone_id=$3", expiry, ciphertext, id[:])
		if err == nil {
			state = "aged"
		}
	default:
		t.Fatal("unknown fixture database operation")
	}
	if err != nil {
		t.Fatal("fixture database operation failed")
	}
	fmt.Println("WALK_DB_STATE", state)
}
