#!/usr/bin/env bash
set -euo pipefail
umask 077
unset KUBECONFIG "${!KUBERNETES_@}"
export GOMAXPROCS=2 CGO_ENABLED=0 GOTOOLCHAIN=local

cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
fixture=$(pwd)
repo=$(git rev-parse --show-toplevel)
export WALK_MODE=${WALK_MODE:-private}
project="approval-walk-${WALK_MODE}-${GITHUB_RUN_ID:?}-${GITHUB_RUN_ATTEMPT:?}"
export WALK_SCRATCH="${RUNNER_TEMP:?}/$project"
export DOCKER_CONFIG="$WALK_SCRATCH/docker"
export APPROVAL_AUTHENTIK_IMAGE APPROVAL_AUTHENTIK_KEY APPROVAL_DATABASE_PASSWORD WALK_DB_ADMIN
compose=(docker compose --env-file /dev/null --file compose.yaml --file compose.walk.yaml)
export WALK_DB_NAME WALK_REPLICA_GID
WALK_REPLICA_GID=$(id -g)
case "$WALK_MODE" in
  private)
    app_host=app.approval.test identity_host=identity.approval.test operator_host=operator.approval.test db_host=localhost
    WALK_DB_NAME=dev_env_approval_private db_role=dev_env_approval_private
    ;;
  public)
    app_host=approve.haynesnetwork.com identity_host=authentik.haynesnetwork.com
    operator_host=dev-env-operator.dev-env-system.svc.cluster.local db_host=postgres16-rw.database.svc.cluster.local
    WALK_DB_NAME=dev_env_approvals db_role=dev_env_approvals_runtime
    compose+=(--file compose.public.yaml)
    ;;
  *) echo 'FAIL unknown approval walk mode' >&2; exit 1 ;;
esac
compose+=(--project-name "$project")

cleanup() {
  if ! "${compose[@]}" down --volumes --timeout 8 >/dev/null 2>&1; then
    echo 'FAIL remove disposable portal walk stack' >&2
    return 1
  fi
  rm -rf -- "$WALK_SCRATCH"
}

if [[ "${1:-}" == cleanup ]]; then
  if [[ -d "$WALK_SCRATCH" ]]; then
    export APPROVAL_AUTHENTIK_KEY=cleanup APPROVAL_DATABASE_PASSWORD=cleanup WALK_DB_ADMIN=cleanup
    cleanup
  fi
  exit
fi

export WALK_DB_PASSWORD
APPROVAL_AUTHENTIK_KEY=$(openssl rand -hex 32)
APPROVAL_DATABASE_PASSWORD=$(openssl rand -hex 32)
WALK_DB_ADMIN=$(openssl rand -hex 32)
WALK_DB_PASSWORD=$(openssl rand -hex 32)
mkdir -p "$WALK_SCRATCH"/{bin,docker,wire,runtime,db,phones}
mkdir -p "$WALK_SHOTS"
trap 'status=$?; cleanup || status=1; exit "$status"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

cert() {
  local host=$1 output=$2
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=$host" \
    -addext "subjectAltName=DNS:$host" -keyout "$output.key" -out "$output.crt"
}

{
  cert "$identity_host" "$WALK_SCRATCH/wire/identity"
  cert "$operator_host" "$WALK_SCRATCH/wire/operator"
  cert "$app_host" "$WALK_SCRATCH/wire/app"
  cert "$db_host" "$WALK_SCRATCH/db/server"
} >"$WALK_SCRATCH/cert-build" 2>&1
cp "$WALK_SCRATCH/wire/app.crt" "$WALK_SCRATCH/runtime/tls.crt"
cp "$WALK_SCRATCH/wire/app.key" "$WALK_SCRATCH/runtime/tls.key"
cp "$WALK_SCRATCH/wire/identity.crt" "$WALK_SCRATCH/runtime/issuer-ca.crt"
cp "$WALK_SCRATCH/wire/operator.crt" "$WALK_SCRATCH/runtime/operator-ca.crt"
cp "$WALK_SCRATCH/db/server.crt" "$WALK_SCRATCH/runtime/db-ca.crt"

export WALK_FIXTURE_SOURCE="$fixture/walk_db_test.go"
export WALK_OVERLAY_TARGET="$repo/web/portal/session/zz_walk_db_test.go"
python3 - <<'PY' >"$WALK_SCRATCH/overlay.json"
import json
import os
print(json.dumps({"Replace": {os.environ["WALK_OVERLAY_TARGET"]: os.environ["WALK_FIXTURE_SOURCE"]}}))
PY
if ! (
  cd "$repo"
  if [[ "$WALK_MODE" == private ]]; then
    go build -p 2 -o "$WALK_SCRATCH/bin/dev-env-portal" ./cmd/dev-env-portal || exit 1
  fi
  go build -p 2 -o "$WALK_SCRATCH/bin/wire" "$fixture/wire.go" &&
    go test -p 2 -c -overlay "$WALK_SCRATCH/overlay.json" -o "$WALK_SCRATCH/bin/walk-db" ./web/portal/session
) >"$WALK_SCRATCH/go-build" 2>&1; then
  # These builds use source files only, with no configured credentials.
  cat "$WALK_SCRATCH/go-build" >&2
  exit 1
fi
if [[ "$WALK_MODE" == public ]]; then
  chmod 0750 "$WALK_SCRATCH/bin" "$WALK_SCRATCH/bin/wire"
fi
cd "$fixture"

if ! "${compose[@]}" up --detach --wait database server worker approval-db >"$WALK_SCRATCH/compose-up" 2>&1; then
  echo 'FAIL could not start the disposable databases and Authentik' >&2
  exit 1
fi

db=$("${compose[@]}" ps --quiet approval-db)
if ! {
  docker cp "$WALK_SCRATCH/db/." "$db:/tmp/proof-tls" &&
    docker exec -u root -e WALK_DB_NAME "$db" sh -eu -c '
      install -o postgres -g postgres -m 0600 /tmp/proof-tls/server.key "$PGDATA/server.key"
      install -o postgres -g postgres -m 0644 /tmp/proof-tls/server.crt "$PGDATA/server.crt"
      printf "\nssl = on\n" >> "$PGDATA/postgresql.conf"
      psql -U postgres -d "$WALK_DB_NAME" -qAtc "SELECT pg_reload_conf()"
    ' &&
    {
      cat <<SQL
CREATE ROLE $db_role LOGIN PASSWORD '$WALK_DB_PASSWORD' NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
REVOKE ALL ON DATABASE $WALK_DB_NAME FROM PUBLIC;
GRANT CONNECT ON DATABASE $WALK_DB_NAME TO $db_role;
REVOKE ALL ON SCHEMA public FROM PUBLIC;
CREATE SCHEMA portal;
CREATE SCHEMA fixture;
SQL
      cat "$fixture"/../../migrations/{001_sessions,002_phone_approvals}.sql
      cat <<SQL
GRANT USAGE ON SCHEMA portal TO $db_role;
GRANT SELECT, INSERT, DELETE ON portal.sessions, portal.approval_challenges TO $db_role;
GRANT SELECT, INSERT, UPDATE ON portal.approval_phones TO $db_role;
CREATE TABLE fixture.backups AS SELECT ''::text AS label, p.* FROM portal.approval_phones p WITH NO DATA;
ALTER TABLE fixture.backups ADD PRIMARY KEY (label);
SQL
    } | "${compose[@]}" exec -T approval-db psql -q -v ON_ERROR_STOP=1 -U postgres -d "$WALK_DB_NAME"
} >"$WALK_SCRATCH/db-setup" 2>&1; then
  echo 'FAIL could not initialize the TLS approval database' >&2
  exit 1
fi

echo 'Starting the browser walk with the pinned patched Authentik and disposable PostgreSQL'
timeout --kill-after=10s 13m node walk.mjs "$WALK_SCRATCH" "$project"
