#!/usr/bin/env bash
set -euo pipefail
umask 077
unset KUBECONFIG "${!KUBERNETES_@}"

cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
project="approval-proof-${GITHUB_RUN_ID:?}-${GITHUB_RUN_ATTEMPT:?}"
scratch="${RUNNER_TEMP:?}/$project"
export DOCKER_CONFIG="$scratch/docker"
export APPROVAL_AUTHENTIK_IMAGE="${APPROVAL_AUTHENTIK_IMAGE:-ghcr.io/goauthentik/server:2026.8.5@sha256:602227a86455d6772e3d16b7d852713c4f864f40df5df894abd1285bb53979a5}"
compose=(docker compose --env-file /dev/null --file compose.yaml --project-name "$project")

remove_stack() {
  if ! "${compose[@]}" down --volumes --timeout 5 >/dev/null 2>&1; then
    echo 'FAIL remove disposable Authentik stack' >&2
    return 1
  fi
  rm -rf -- "$scratch"
}

if [[ "${1:-}" == cleanup ]]; then
  if [[ -d "$scratch" ]]; then
    # Compose interpolates these variables even for down. The running containers
    # already have their generated values.
    export APPROVAL_AUTHENTIK_KEY=cleanup APPROVAL_DATABASE_PASSWORD=cleanup
    remove_stack
  fi
  exit
fi

mkdir -p -- "$DOCKER_CONFIG"
cleanup() {
  local status=$?
  remove_stack || status=1
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

export APPROVAL_AUTHENTIK_KEY APPROVAL_DATABASE_PASSWORD
APPROVAL_AUTHENTIK_KEY=$(openssl rand -hex 32)
APPROVAL_DATABASE_PASSWORD=$(openssl rand -hex 32)
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj '/CN=Approval fixture' \
  -addext 'subjectAltName=DNS:localhost' -keyout "$scratch/tls.key" \
  -out "$scratch/tls.crt" >/dev/null 2>&1

echo 'Starting the pinned Authentik and PostgreSQL containers'
if ! "${compose[@]}" up --detach >"$scratch/compose-up" 2>&1; then
  echo 'FAIL Docker Compose could not start the disposable stack' >&2
  exit 1
fi
server=$("${compose[@]}" ps --quiet server)
printf 'Authentik image: %s\n' "$APPROVAL_AUTHENTIK_IMAGE"
upstream=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$server")
timeout --kill-after=10s 11m node proof.mjs "$scratch" "$upstream" "$project"
