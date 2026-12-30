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

blueprint_sha=bd1454bdafb6926421b18b856da7c7ddf7671c485ac5fc95fbc3b10fc11f3f78
cd "$fixture"
printf '%s  %s\n' "$blueprint_sha" 100-dev-env-duet-oidc.yaml | sha256sum --check
printf '%s  %s\n' 96a64a3ddb563794531fb622591d75348293313fb9b00cc21451534790b1580a 100-dev-env-duet-oidc-remove.yaml | sha256sum --check
echo 'Blueprint source commit cd8de80c9bbcfa0ac72b48c08dd1353c814f7662, with zeros for the owner hash'

openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj '/CN=Duet fixture' \
  -addext 'subjectAltName=IP:127.0.0.1' -keyout "$scratch/tls.key" \
  -out "$scratch/tls.crt" >/dev/null 2>&1

# Duet's signing key, laid out as Kubernetes mounts a Secret. The worker runs as another
# user, so the disposable key is readable.
mkdir -p "$PROOF_SIGNING_DIR/..data-1"
openssl req -x509 -newkey rsa:3072 -nodes -days 1 -subj '/CN=dev-env-duet-signing' \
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
