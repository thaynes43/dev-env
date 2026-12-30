#!/usr/bin/env bash
# Run on the isolated CI runner after building the baseline and draft images.
set -euo pipefail
unset KUBECONFIG "${!KUBERNETES_@}"
umask 077
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"

baseline=$1
draft=$2
migration=${3:?pass migration 001 from the main checkout}
[[ "$migration" = /* && -r "$migration" ]] || { echo 'FAIL missing main baseline migration 001'; exit 1; }
scratch=$(mktemp -d "${RUNNER_TEMP:?}/installed-portal.XXXXXXXX")
network="installed-portal-${GITHUB_RUN_ID:?}-${GITHUB_RUN_ATTEMPT:?}"
db="$network-db"
app="$network-app"
filesystem="$network-files"
mount="$scratch/mount"
portal_host=dev-env-v2.haynesops.com
db_host=postgres16-rw.database.svc.cluster.local
issuer=https://authentik.haynesnetwork.com/application/o

cleanup() {
  docker rm -fv "$app" "$db" "$filesystem" >/dev/null 2>&1 || true
  docker network rm "$network" >/dev/null 2>&1 || true
  rm -rf -- "$scratch"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'echo "FAIL installed portal fixture at line $LINENO"' ERR
# Keep raw responses, fixture credentials, and command errors private.
exec 2>"$scratch/errors"
die() { echo "FAIL installed portal: $*"; exit 1; }

mkdir -p "$mount"/{config,secrets,ca,tls} "$scratch/db"
cert() {
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=$1" \
    -addext "subjectAltName=DNS:$1" -keyout "$2.key" -out "$2.crt" >/dev/null 2>&1
}
cert "$portal_host" "$mount/tls/tls" && cert "$db_host" "$scratch/db/server" || die 'generate disposable certificates'
cp "$scratch/db/server.crt" "$mount/ca/ca.crt"
for name in issuer openproject operator; do
  cp "$mount/tls/tls.crt" "$mount/ca/$name-ca.crt"
done

write() { printf '%s\n' "$2" > "$mount/$1"; }
write config/origin "https://$portal_host"
write config/issuer "$issuer/dev-env-v2-portal/"
write config/authorization-url "$issuer/authorize/"
write config/token-url "$issuer/token/"
write config/userinfo-url "$issuer/userinfo/"
write config/jwks-url "$issuer/dev-env-v2-portal/jwks/"
write config/openproject-base-url https://openproject-web.frontend.svc.cluster.local:8443
write config/operator-api-url https://dev-env-operator.dev-env-system.svc.cluster.local:8443
write config/auth-style header
write config/login-ttl 1m
write config/idle-ttl 30m
write config/absolute-ttl 1h
write config/fresh-for 1m
write config/clock-skew 0s
write secrets/OIDC_CLIENT_ID dev-env-v2-portal-internal
write secrets/OIDC_CLIENT_SECRET "$(openssl rand -hex 32)"
write secrets/DB_USERNAME dev_env_v2_portal_runtime
runtime_password=$(openssl rand -hex 32)
write secrets/DB_PASSWORD "$runtime_password"
write secrets/SESSION_AEAD_KEY "$(openssl rand -base64 32)"
write secrets/SESSION_GENERATION "$(openssl rand -hex 24)"
# Only Docker and the runner can traverse the enclosing private temporary directory.
chmod -R a+rX "$mount"

POSTGRES_PASSWORD=$(openssl rand -hex 32)
export POSTGRES_PASSWORD
docker network create --internal "$network" >/dev/null || die 'create isolated network'
docker run -d --name "$db" --network "$network" --network-alias "$db_host" --cpus 1 --log-driver none \
  -e POSTGRES_PASSWORD -e POSTGRES_DB=dev_env_v2_portal \
  postgres:16-alpine@sha256:e7642ac3e515e24afb33f63eb6a21f3326e4c0ae6110129f5ef206ee48502c93 \
  >/dev/null || die 'start disposable PostgreSQL'
unset POSTGRES_PASSWORD
pg() { docker exec -i "$db" psql -U postgres -d dev_env_v2_portal -qAt -v ON_ERROR_STOP=1 "$@"; }
timeout 45 bash -c 'until docker exec "$1" pg_isready -q -h 127.0.0.1 -U postgres -d dev_env_v2_portal; do sleep 1; done' _ "$db" ||
  die 'wait for disposable PostgreSQL'
if ! {
  docker cp "$scratch/db/." "$db:/tmp/installed-tls" &&
    docker exec -u root "$db" sh -eu -c '
      install -o postgres -g postgres -m 0600 /tmp/installed-tls/server.key "$PGDATA/server.key"
      install -o postgres -g postgres -m 0644 /tmp/installed-tls/server.crt "$PGDATA/server.crt"
      printf "\nssl = on\n" >> "$PGDATA/postgresql.conf"
    ' &&
    pg -c 'SELECT pg_reload_conf()' &&
    {
      cat <<SQL &&
CREATE ROLE dev_env_v2_portal_runtime LOGIN PASSWORD '$runtime_password' NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
REVOKE ALL ON DATABASE dev_env_v2_portal FROM PUBLIC;
GRANT CONNECT ON DATABASE dev_env_v2_portal TO dev_env_v2_portal_runtime;
REVOKE ALL ON SCHEMA public FROM PUBLIC;
CREATE SCHEMA portal;
SQL
      cat "$migration" &&
      cat <<'SQL'
GRANT USAGE ON SCHEMA portal TO dev_env_v2_portal_runtime;
GRANT SELECT, INSERT, DELETE ON portal.pending_logins, portal.sessions TO dev_env_v2_portal_runtime;
SQL
    } | pg
} >"$scratch/database"; then
  die 'load only migration 001 with the installed role'
fi

options=(--network "$network" --cpus 1 --log-driver none --mount "type=bind,src=$mount,dst=/etc/dev-env-portal,readonly")
for label in baseline draft; do
  image=${!label}
  docker run --rm "${options[@]}" "$image" db-check >"$scratch/db-check" &&
    grep -qx PASS "$scratch/db-check" || die "$label db-check on migration 001"
  docker run -d --name "$app" "${options[@]}" "$image" >/dev/null || die "$label startup"
  ip=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$app")
  [[ "$ip" =~ ^(10\.|172\.(1[6-9]|2[0-9]|3[01])\.|192\.168\.)[0-9.]+$ ]] || die 'resolve the isolated portal container'
  probe=(curl --silent --show-error --noproxy '*' --retry 4 --retry-connrefused --max-time 5
    --cacert "$mount/tls/tls.crt" --connect-to "$portal_host:8443:$ip:8443")
  url="https://$portal_host:8443"
  [[ $("${probe[@]}" --header "Host: $portal_host" "$url/readyz") == ok ]] || die "$label readiness"
  for route in / /healthz /readyz /auth/bootstrap /auth/callback /auth/logout \
    /portal/projects/dev-env/environments/internal/{sessions,tasks,pages,asks} \
    /phone/{this,setup,app.js,app.webmanifest,icon-192.png,icon-512.png}; do
    "${probe[@]}" --include --header "Host: $portal_host" "$url$route" |
      sed '/^[Dd]ate:/d' >> "$scratch/$label-responses" ||
      die "$label GET $route"
  done
  status=$("${probe[@]}" --dump-header "$scratch/login-headers" --output /dev/null --write-out '%{http_code}' \
    --header "Host: $portal_host" "$url/auth/login")
  [[ "$status" == 303 ]] || die "$label installed login returned HTTP $status"
  sed -E '/^[Dd]ate:/d; s/((state|nonce|code_challenge)=)[^&[:space:]]+/\1<random>/g;
    s/^([Ss]et-[Cc]ookie: [^=]+=)[^;]+/\1<random>/; s/; Expires=[^;]+/; Expires=<time>/' \
    "$scratch/login-headers" >> "$scratch/$label-responses"
  [[ $(pg -c 'SELECT count(*) FROM portal.pending_logins') == 1 ]] || die "$label did not write the migration 001 login row"
  pg -c 'TRUNCATE portal.pending_logins, portal.sessions'
  [[ $(pg -c "SELECT string_agg(tablename, ',' ORDER BY tablename) FROM pg_tables WHERE schemaname='portal'") == pending_logins,sessions ]] ||
    die "$label changed the installed schema"
  docker cp "$app:/usr/local/bin/dev-env-portal" "$scratch/$label-binary"
  # Capture the built image's paths without the runtime mount.
  docker create --name "$filesystem" "$image" >/dev/null
  docker export "$filesystem" | tar -tf - | LC_ALL=C sort > "$scratch/$label-files"
  docker rm -fv "$filesystem" "$app" >/dev/null
  printf '%s: default TLS listener, installed login (303), and db-check PASS with 001 only.\n' "$label"
done

cmp -s "$scratch/baseline-responses" "$scratch/draft-responses" ||
  die 'response status, stable headers or bodies differ from main'
echo 'Default portal route probes returned matching statuses, stable headers and bodies.'
printf 'Uncompressed Docker image size: main %s bytes, draft %s bytes.\n' \
  "$(docker image inspect --format '{{.Size}}' "$baseline")" "$(docker image inspect --format '{{.Size}}' "$draft")"
printf 'Portal binary size: main %s bytes, draft %s bytes.\n' \
  "$(stat -c %s "$scratch/baseline-binary")" "$(stat -c %s "$scratch/draft-binary")"
echo 'Files added to the draft image:'
LC_ALL=C comm -13 "$scratch/baseline-files" "$scratch/draft-files"
echo 'Files removed from the draft image:'
LC_ALL=C comm -23 "$scratch/baseline-files" "$scratch/draft-files"
