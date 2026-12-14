#!/bin/sh
# Build the actual CLI for the pinned Envoy container. No host ports or credentials.
set -eu
cd "$(dirname "$0")"
case "${DOCKER_HOST:-}:$(docker context inspect --format '{{.Endpoints.docker.Host}}')" in
  :unix://*) ;;
  *) echo "Use a local Unix-socket Docker context." >&2; exit 1 ;;
esac
FIXTURE=$(mktemp -d); export FIXTURE
project=migrate-envoy-$$
cleanup() {
  docker compose -p "$project" down -v >/dev/null
  rm -rf "$FIXTURE"
}
trap cleanup EXIT
case $(docker info --format '{{.Architecture}}') in
  aarch64|arm64) arch=arm64 ;;
  x86_64|amd64) arch=amd64 ;;
  *) echo "Unsupported Docker architecture" >&2; exit 1 ;;
esac
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o "$FIXTURE/migrate" ../../cmd/migrate
mkdir -m 700 "$FIXTURE/control"
(
  cd "$FIXTURE"
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=fixture-ca -keyout ca.key -out ca.crt 2>/dev/null
  for cert in good wrong; do
    case $cert in good) san=DNS:target.test,IP:127.0.0.1 ;; wrong) san=DNS:wrong.invalid ;; esac
    printf 'subjectAltName=%s\n' "$san" > ext
    openssl req -new -newkey rsa:2048 -nodes -subj "/CN=$cert" -keyout "$cert.key" -out req 2>/dev/null
    openssl x509 -req -in req -CA ca.crt -CAkey ca.key -CAcreateserial -days 1 -extfile ext -out "$cert.crt" 2>/dev/null
  done
  rm ca.key
)
docker compose -p "$project" up --abort-on-container-exit --exit-code-from probe --attach probe || {
  docker compose -p "$project" logs --tail 15 envoy >&2
  exit 1
}
