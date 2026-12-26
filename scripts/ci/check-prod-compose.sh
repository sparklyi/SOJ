#!/usr/bin/env bash
# 生产 compose「渲染结果」断言。
#
# Validate the effective production Compose configuration without starting it.
# Never print the rendered environment.
set -euo pipefail

cd "$(dirname "$0")/../.."

export SOJ_ENV="${SOJ_ENV:-prod}"
export SOJ_POSTGRES_PASSWORD="${SOJ_POSTGRES_PASSWORD:-ci-postgres-password}"
export SOJ_DATABASE_DSN="${SOJ_DATABASE_DSN:-postgres://soj:ci-postgres-password@postgres:5432/soj?sslmode=disable}"
export SOJ_STORAGE_ACCESS_KEY="${SOJ_STORAGE_ACCESS_KEY:-ci-storage-user}"
export SOJ_STORAGE_SECRET_KEY="${SOJ_STORAGE_SECRET_KEY:-ci-storage-secret}"
export SOJ_JWT_SECRET="${SOJ_JWT_SECRET:-ci-jwt-secret}"

fail() {
  echo "check-prod-compose: $1" >&2
  exit 1
}

rendered="$(docker compose \
  -f deploy/docker-compose.yaml \
  -f deploy/docker-compose.prod.yaml config)"

# Only the API imports language profiles. No process may seed a fake language.
if grep -Eq '^  seed:|SOJ_SEED_FAKE_LANGUAGE|Fake Accepted' <<<"$rendered"; then
  fail "production must not insert synthetic languages"
fi
grep -Eq 'SOJ_JUDGE_ENDPOINT: *"?agent://local"?' <<<"$rendered" || fail "missing remote judge endpoint"
grep -Eq 'SOJ_JUDGE_SANDBOX_BACKEND: *"?docker"?' <<<"$rendered" || fail "missing Docker sandbox"
grep -Eq 'SOJ_DOCKER_RUNNER_RUNTIME: *"?runsc"?' <<<"$rendered" || fail "missing runsc runtime"
worker="$(awk '/^  worker:/{found=1; next} found && /^  [a-z]/{exit} found' <<<"$rendered")"
[[ -n "$worker" ]] || fail "missing worker"
if grep -Eq 'SOJ_STORAGE_(ACCESS|SECRET)_KEY|SOJ_JWT_SECRET' <<<"$worker"; then
  fail "worker must not receive signing or object-storage keys"
fi
echo "check-prod-compose: ok"
