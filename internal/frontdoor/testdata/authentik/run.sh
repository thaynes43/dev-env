#!/usr/bin/env bash
set -euo pipefail
umask 077

fixture=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
scratch=$(mktemp -d "${RUNNER_TEMP:?}/frontdoor-authentik.XXXXXXXX")
export DOCKER_CONFIG="$scratch/docker"
export PROOF_AUTHENTIK_KEY
PROOF_AUTHENTIK_KEY=$(openssl rand -hex 32)
export PROOF_SIGNING_DIR="$scratch/signing"
mkdir "$DOCKER_CONFIG"
project="duet-proof-${scratch##*.}"
compose=(docker compose --env-file /dev/null -f "$fixture/compose.yaml" -p "${project,,}")

cleanup() {
  local status=$?
  if ! "${compose[@]}" down --volumes --timeout 5 >/dev/null 2>&1; then
    echo 'Could not remove the disposable Authentik stack' >&2
    status=1
  fi
  rm -rf -- "$scratch"
  exit "$status"
}
trap cleanup EXIT

blueprint_sha=282d6ccd17562d70003285fb9d6bbfdfd804c26da055c48da093827e07e18905
cd "$fixture"
printf '%s  %s\n' "$blueprint_sha" 100-dev-env-duet-oidc.yaml | sha256sum --check
printf '%s  %s\n' a3c9822be89bad13163cf89fda42e480d4fe852136e03e580182526a9f8c1610 100-dev-env-duet-oidc-remove.yaml | sha256sum --check
echo 'Blueprint source commit b818d9d350b50d6cfaaa66f1623efb753540d9b4, with zeros for the owner hash'

openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj '/CN=Duet fixture' \
  -addext 'subjectAltName=IP:127.0.0.1' -keyout "$scratch/tls.key" \
  -out "$scratch/tls.crt" >/dev/null 2>&1

# Duet's signing key, laid out as Kubernetes mounts a Secret. The worker runs as another
# user, so the disposable key is readable.
mkdir -p "$PROOF_SIGNING_DIR/..data-1"
openssl req -x509 -newkey rsa:3072 -nodes -days 1 -subj '/CN=dev-env-duet-signing-1' \
  -keyout "$PROOF_SIGNING_DIR/..data-1/tls.key" -out "$PROOF_SIGNING_DIR/..data-1/tls.crt" >/dev/null 2>&1
ln -s ..data-1 "$PROOF_SIGNING_DIR/..data"
ln -s ..data/tls.key "$PROOF_SIGNING_DIR/tls.key"
ln -s ..data/tls.crt "$PROOF_SIGNING_DIR/tls.crt"
chmod 755 "$PROOF_SIGNING_DIR" "$PROOF_SIGNING_DIR/..data-1"
chmod 644 "$PROOF_SIGNING_DIR/..data-1/tls.key" "$PROOF_SIGNING_DIR/..data-1/tls.crt"

"${compose[@]}" up -d
server=$("${compose[@]}" ps -q server)
upstream=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$server")
python3 -I -B "$fixture/proof.py" "$1" "$scratch" "$upstream" "${compose[@]}"
