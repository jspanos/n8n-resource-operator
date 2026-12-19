#!/usr/bin/env bash
# Set up a fresh, throwaway local n8n (owner account + API key) for the
# integration test, and print the API key on stdout.
#
#   podman run -d --name n8n-test -p 127.0.0.1:25678:5678 \
#     -e N8N_SECURE_COOKIE=false docker.io/n8nio/n8n:2.50.16
#   N8N_URL=http://127.0.0.1:25678 \
#   N8N_API_KEY=$(scripts/n8n-local-apikey.sh http://127.0.0.1:25678) \
#     go test -tags integration ./internal/n8n/ -run Integration -v
#
# Only for local test instances: the owner password is random and thrown away.
set -euo pipefail

url="${1:?usage: $0 http://127.0.0.1:PORT}"
case "$url" in
  http://127.0.0.1:* | http://localhost:*) ;;
  *) echo "refusing: $url is not a local test instance" >&2; exit 1 ;;
esac

jar="$(mktemp)"
trap 'rm -f "$jar"' EXIT
email="owner@n8n.test"
password="Aa1$(openssl rand -hex 12)"

for _ in $(seq 1 60); do
  # /healthz answers before the REST API is mounted; wait for the API itself.
  # /rest/settings can answer while startup is still finishing; readiness says done.
  curl -fsS "$url/rest/settings" >/dev/null 2>&1 &&
    curl -fsS "$url/healthz/readiness" >/dev/null 2>&1 && break
  sleep 2
done
sleep 2

curl -fsS -c "$jar" -H 'Content-Type: application/json' "$url/rest/owner/setup" \
  -d "{\"email\":\"$email\",\"firstName\":\"Test\",\"lastName\":\"Owner\",\"password\":\"$password\"}" >/dev/null

# Newer versions require scopes; ask the instance which ones the owner can grant.
scopes="$(curl -fsS -b "$jar" "$url/rest/api-keys/scopes" 2>/dev/null | jq -c '.data // []' || echo '[]')"

curl -fsS -b "$jar" -H 'Content-Type: application/json' "$url/rest/api-keys" \
  -d "{\"label\":\"integration-test\",\"expiresAt\":null,\"scopes\":$scopes}" |
  jq -r '.data.rawApiKey // .data.apiKey'
