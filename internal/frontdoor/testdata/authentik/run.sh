#!/usr/bin/env bash
set -euo pipefail
umask 077

fixture=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
scratch=$(mktemp -d "${RUNNER_TEMP:?}/frontdoor-authentik.XXXXXXXX")
export DOCKER_CONFIG="$scratch/docker"
export PROOF_AUTHENTIK_KEY
PROOF_AUTHENTIK_KEY=$(openssl rand -hex 32)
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

blueprint_sha=4253458397a8fab0d18bccb021b6d87e7a0bbc9083968eb962ad4e7a52e8295f
cd "$fixture"
printf '%s  %s\n' "$blueprint_sha" 100-dev-env-duet-oidc.yaml | sha256sum --check
echo 'Blueprint source commit 97a0a4787910472c44370df46d624ea5c8c0ab83, with zeros for the owner hash'

openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj '/CN=Duet fixture' \
  -addext 'subjectAltName=IP:127.0.0.1' -keyout "$scratch/tls.key" \
  -out "$scratch/tls.crt" >/dev/null 2>&1

"${compose[@]}" up -d
server=$("${compose[@]}" ps -q server)
upstream=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$server")
python3 -I -B "$fixture/proof.py" "$1" "$scratch" "$upstream" "${compose[@]}"
