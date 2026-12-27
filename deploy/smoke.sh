#!/usr/bin/env bash
set -euo pipefail

COMPOSE_FILE="${COMPOSE_FILE:-deploy/docker-compose.yaml}"
COMPOSE_FILES="${COMPOSE_FILES:-$COMPOSE_FILE}"
API_URL="${API_URL:-http://localhost:8080}"
RUN_ID="${RUN_ID:-$(date +%s)-$$}"
SMOKE_REAL_JUDGE="${SMOKE_REAL_JUDGE:-0}"

need() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "missing required command: $1" >&2
    exit 1
  fi
}

compose() {
  local args=()
  local files=()
  IFS=':' read -r -a files <<< "$COMPOSE_FILES"
  for file in "${files[@]}"; do
    args+=(-f "$file")
  done
  docker compose "${args[@]}" "$@"
}

wait_http() {
  local url="$1"
  for _ in $(seq 1 30); do
    if curl -fsS "$url" >/dev/null; then
      return 0
    fi
    sleep 1
  done
  curl -fsS "$url" >/dev/null
}

require_metric() {
  local url="$1"
  local metric="$2"
  local body
  if ! body="$(curl -fsS "$url/metrics")" || ! grep -q "$metric" <<<"$body"; then
    echo "metric $metric was not found at $url/metrics" >&2
    exit 1
  fi
}

api_json() {
  local method="$1"
  local path="$2"
  local body="${3:-}"
  if [[ -n "$body" ]]; then
    curl -fsS -X "$method" "$API_URL$path" \
      -H "authorization: Bearer $TOKEN" \
      -H "content-type: application/json" \
      -d "$body"
  else
    curl -fsS -X "$method" "$API_URL$path" \
      -H "authorization: Bearer $TOKEN"
  fi
}

need curl
need docker
need grep
need jq
need zip
need openssl

wait_http "$API_URL/readyz"
wait_http "${WORKER_URL:-http://localhost:8081}/readyz"
wait_http "${JUDGE_AGENT_URL:-http://localhost:8082}/readyz"
require_metric "$API_URL" "soj_http_requests_total"
require_metric "${JUDGE_AGENT_URL:-http://localhost:8082}" "soj_http_requests_total"

LANG_ID="$(compose exec -T postgres psql -U soj -d soj -Atc "select id from languages where slug = 'go' and is_enabled;")"
if [[ -z "$LANG_ID" ]]; then
  echo "Go is missing from the API language catalog" >&2
  exit 1
fi
if [[ "$SMOKE_REAL_JUDGE" == "1" ]]; then
  SOURCE_CODE="$(cat <<'SRC'
package main

import "fmt"

func main() {
	var a, b int
	fmt.Scan(&a, &b)
	fmt.Println(a + b)
}
SRC
)"
  WRONG_SOURCE_CODE="$(cat <<'SRC'
package main

import "fmt"

func main() {
	fmt.Println(0)
}
SRC
)"
else
  SOURCE_CODE="print(2)"
  WRONG_SOURCE_CODE="print(0)"
fi

register_account() {
  local name="$1"
  curl -fsS -X POST "$API_URL/api/v1/auth/register" \
    -H "content-type: application/json" \
    -d "{\"email\":\"$name@example.com\",\"username\":\"$name\",\"password\":\"$(openssl rand -hex 16)\"}"
}
REGISTER_RESPONSE="$(register_account "smoke-$RUN_ID")"
jq -e '.data | has("access_token") and (.expires_in > 0) and (has("refresh_token") | not)' <<<"$REGISTER_RESPONSE" >/dev/null
TOKEN="$(jq -r '.data.access_token' <<<"$REGISTER_RESPONSE")"
if [[ -z "$TOKEN" || "$TOKEN" == "null" ]]; then
  echo "failed to get access token" >&2
  exit 1
fi
USER_ID="$(jq -r '.data.user.id' <<<"$REGISTER_RESPONSE")"
if [[ ! "$USER_ID" =~ ^[1-9][0-9]*$ ]]; then
  echo "failed to get registered user id" >&2
  exit 1
fi

# The smoke database has no bootstrap account, so grant the test actor root
# directly before exercising the authoring and review workflow.
compose exec -T postgres psql -U soj -d soj -v ON_ERROR_STOP=1 -v smoke_user_id="$USER_ID" <<'SQL'
WITH granted AS (
  INSERT INTO role_assignments (user_id, role_id)
  SELECT :smoke_user_id, id FROM roles WHERE code = 'root' AND scope = 1
  ON CONFLICT DO NOTHING
  RETURNING user_id
)
INSERT INTO audit_events (actor_user_id, action, object_type, object_id, reason, metadata)
SELECT NULL, 'user.role.granted', 1, user_id, 'smoke bootstrap root', jsonb_build_object('role', 'root')
FROM granted;
SQL

PROBLEM_RESPONSE="$(api_json POST /api/v1/problems "{\"title\":\"Smoke A+B $RUN_ID\",\"difficulty\":\"easy\",\"visibility\":\"public\",\"time_limit_ms\":1000,\"memory_limit_kb\":65536}")"
PROBLEM_ID="$(jq -r '.data.id' <<<"$PROBLEM_RESPONSE")"

api_json POST "/api/v1/problems/$PROBLEM_ID/statement" '{"content":"Add two numbers. Input two integers and output their sum.","samples":[{"input":"1 1\n","output":"2\n"}]}' >/dev/null

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT
printf '1 1\n' > "$TMP_DIR/1.in"
printf '2\n' > "$TMP_DIR/1.ans"
(cd "$TMP_DIR" && zip -q cases.zip 1.in 1.ans)

curl -fsS -X POST "$API_URL/api/v1/problems/$PROBLEM_ID/testcase-sets" \
  -H "authorization: Bearer $TOKEN" \
  -F "archive=@$TMP_DIR/cases.zip;type=application/zip" >/dev/null

CHECK_RESPONSE="$(api_json POST "/api/v1/problems/$PROBLEM_ID/checks" '{}')"
CHECK_VALID="$(jq -r '.data.summary.valid' <<<"$CHECK_RESPONSE")"
if [[ "$CHECK_VALID" != "true" ]]; then
  echo "problem check did not validate current testcase set: $CHECK_RESPONSE" >&2
  exit 1
fi

api_json POST "/api/v1/problems/$PROBLEM_ID/review" >/dev/null
api_json POST "/api/v1/problems/$PROBLEM_ID/review/decision" '{"decision":"approve","comment":"smoke approval"}' >/dev/null

# Scratch runs use the language profile without writing an official submission.
RUN_PAYLOAD="$(jq -cn --argjson language_id "$LANG_ID" --arg source "$SOURCE_CODE" '{language_id:$language_id,source_code:$source,stdin:"1 1\n"}')"
SCRATCH_ID="$(api_json POST /api/v1/runs "$RUN_PAYLOAD" | jq -er '.data.id')"
for _ in $(seq 1 30); do
  RUN_STATUS="$(api_json GET "/api/v1/runs/$SCRATCH_ID" | jq -er '.data.status')"
  [[ "$RUN_STATUS" == "accepted" ]] && break
  sleep 1
done
[[ "$RUN_STATUS" == "accepted" ]] || { echo "self-run ended with $RUN_STATUS" >&2; exit 1; }
[[ "$(compose exec -T postgres psql -U soj -d soj -Atc "select count(*) from submissions where user_id = $USER_ID")" == "0" ]]

SUBMISSION_PAYLOAD="$(jq -cn --argjson problem_id "$PROBLEM_ID" --argjson language_id "$LANG_ID" --arg source "$SOURCE_CODE" '{problem_id:$problem_id,language_id:$language_id,source_code:$source}')"
SUBMISSION_RESPONSE="$(api_json POST /api/v1/submissions "$SUBMISSION_PAYLOAD")"
SUBMISSION_ID="$(jq -r '.data.id' <<<"$SUBMISSION_RESPONSE")"

STATUS=""
for _ in $(seq 1 30); do
  STATUS="$(api_json GET "/api/v1/submissions/$SUBMISSION_ID" | jq -r '.data.status')"
  [[ "$STATUS" == "accepted" ]] && break
  sleep 1
done
if [[ "$STATUS" != "accepted" ]]; then
  echo "submission $SUBMISSION_ID ended with status $STATUS" >&2
  exit 1
fi

ORIGINAL_ATTEMPT_ID="$(compose exec -T postgres psql -U soj -d soj -Atc "select max(id) from judge_attempts where submission_id = $SUBMISSION_ID;" | tr -d '\r[:space:]')"
REJUDGE_RESPONSE="$(api_json POST /api/v1/rejudge-batches "{\"problem_id\":$PROBLEM_ID,\"reason\":\"smoke rejudge\"}")"
REJUDGE_BATCH_ID="$(jq -r '.data.id' <<<"$REJUDGE_RESPONSE")"
REJUDGE_STATUS=""
for _ in $(seq 1 30); do
  REJUDGE_STATUS="$(api_json GET "/api/v1/rejudge-batches/$REJUDGE_BATCH_ID" | jq -r '.data.batch.status')"
  [[ "$REJUDGE_STATUS" == "completed" ]] && break
  sleep 1
done
if [[ "$REJUDGE_STATUS" != "completed" ]]; then
  echo "rejudge batch $REJUDGE_BATCH_ID ended with status $REJUDGE_STATUS" >&2
  exit 1
fi

REJUDGE_DB_ROWS="$(compose exec -T postgres psql -U soj -d soj -Atc "
select count(*)
from judge_attempts ja
where ja.rejudge_batch_id = $REJUDGE_BATCH_ID
  and ja.submission_id = $SUBMISSION_ID
  and ja.status = 3 and ja.verdict = 1
  and ja.id > $ORIGINAL_ATTEMPT_ID;
" | tr -d '\r[:space:]')"
if [[ "$REJUDGE_DB_ROWS" != "1" ]]; then
  echo "rejudge DB state rows = $REJUDGE_DB_ROWS, want 1" >&2
  exit 1
fi

compose stop worker >/dev/null
CANCEL_REJUDGE_RESPONSE="$(api_json POST /api/v1/rejudge-batches "{\"problem_id\":$PROBLEM_ID,\"reason\":\"smoke cancel\"}")"
CANCEL_REJUDGE_BATCH_ID="$(jq -r '.data.id' <<<"$CANCEL_REJUDGE_RESPONSE")"
api_json POST "/api/v1/rejudge-batches/$CANCEL_REJUDGE_BATCH_ID/cancel" '{"reason":"smoke cancel before dispatch"}' >/dev/null
CANCELED_DB_ROWS="$(compose exec -T postgres psql -U soj -d soj -Atc "
select count(*)
from judge_attempts canceled
where canceled.rejudge_batch_id = $CANCEL_REJUDGE_BATCH_ID
  and canceled.submission_id = $SUBMISSION_ID
  and canceled.status = 5 and canceled.verdict is null
  and canceled.dispatched_at is null
  and (select verdict from judge_attempts a
       where a.submission_id = canceled.submission_id and a.status = 3
       order by a.finished_at desc, a.id desc limit 1) = 1;
" | tr -d '\r[:space:]')"
if [[ "$CANCELED_DB_ROWS" != "1" ]]; then
  echo "canceled rejudge DB state rows = $CANCELED_DB_ROWS, want 1" >&2
  exit 1
fi
compose start worker >/dev/null
wait_http "${WORKER_URL:-http://localhost:8081}/readyz"

if [[ "$SMOKE_REAL_JUDGE" == "1" ]]; then
  WRONG_PAYLOAD="$(jq -cn --argjson problem_id "$PROBLEM_ID" --argjson language_id "$LANG_ID" --arg source "$WRONG_SOURCE_CODE" '{problem_id:$problem_id,language_id:$language_id,source_code:$source}')"
  WRONG_RESPONSE="$(api_json POST /api/v1/submissions "$WRONG_PAYLOAD")"
  WRONG_SUBMISSION_ID="$(jq -r '.data.id' <<<"$WRONG_RESPONSE")"
  WRONG_STATUS=""
  for _ in $(seq 1 30); do
    WRONG_STATUS="$(api_json GET "/api/v1/submissions/$WRONG_SUBMISSION_ID" | jq -r '.data.status')"
    [[ "$WRONG_STATUS" == "wrong_answer" ]] && break
    sleep 1
  done
  if [[ "$WRONG_STATUS" != "wrong_answer" ]]; then
    echo "wrong-answer submission $WRONG_SUBMISSION_ID ended with status $WRONG_STATUS" >&2
    exit 1
  fi
fi

# Register a different, unprivileged account. It can enter a private contest
# by invitation and read its problem only in the active contest workspace.
PLAYER_RESPONSE="$(register_account "player-$RUN_ID")"
PLAYER_TOKEN="$(jq -er '.data.access_token' <<<"$PLAYER_RESPONSE")"
PLAYER_ID="$(jq -er '.data.user.id | select(type=="number" and .>0)' <<<"$PLAYER_RESPONSE")"
INVITE_CODE="$(openssl rand -hex 10)"
api_json PATCH "/api/v1/problems/$PROBLEM_ID" '{"visibility":"contest_only"}' >/dev/null
CONTEST_PAYLOAD="$(jq -cn --arg run "$RUN_ID" --arg code "$INVITE_CODE" --argjson problem "$PROBLEM_ID" '{
  title:("Smoke Contest "+$run),visibility:"private",invite_code:$code,status:"published",
  start_at:(now+3600|todate),freeze_at:(now+7200|todate),end_at:(now+10800|todate),
  problems:[{problem_id:$problem,label:"A"}]
}')"
CONTEST_RESPONSE="$(api_json POST /api/v1/contests "$CONTEST_PAYLOAD")"
CONTEST_ID="$(jq -er '.data.id' <<<"$CONTEST_RESPONSE")"
expect_player_status() {
  local want="$1" path="$2" actual
  actual="$(curl -sS -o /dev/null -w '%{http_code}' "$API_URL$path" -H "Authorization: Bearer $PLAYER_TOKEN")"
  if [[ "$actual" != "$want" ]]; then
    echo "GET $path returned $actual, expected $want" >&2
    return 1
  fi
}
expect_player_status 403 "/api/v1/contests/$CONTEST_ID"
TOKEN="$PLAYER_TOKEN" api_json POST "/api/v1/contests/$CONTEST_ID/registrations" \
  "$(jq -cn --arg player "player-$RUN_ID" --arg code "$INVITE_CODE" '{display_name:$player,invite_code:$code}')" >/dev/null
WORKSPACE="/api/v1/problems/$PROBLEM_ID/statement?contest_id=$CONTEST_ID"
expect_player_status 403 "$WORKSPACE"
api_json PATCH "/api/v1/contests/$CONTEST_ID" "$(jq -cn '{start_at:(now-60|todate)}')" >/dev/null
expect_player_status 404 "/api/v1/problems/$PROBLEM_ID/statement"
expect_player_status 200 "/api/v1/problems/$PROBLEM_ID?contest_id=$CONTEST_ID"
TOKEN="$PLAYER_TOKEN" api_json GET "$WORKSPACE" | jq -e '.data.content | startswith("Add two numbers")' >/dev/null

CONTEST_SUBMISSION_PAYLOAD="$(jq -cn --argjson problem_id "$PROBLEM_ID" --argjson contest_id "$CONTEST_ID" --argjson language_id "$LANG_ID" --arg source "$SOURCE_CODE" '{problem_id:$problem_id,contest_id:$contest_id,language_id:$language_id,source_code:$source}')"
CONTEST_SUBMISSION_RESPONSE="$(TOKEN="$PLAYER_TOKEN" api_json POST /api/v1/submissions "$CONTEST_SUBMISSION_PAYLOAD")"
CONTEST_SUBMISSION_ID="$(jq -r '.data.id' <<<"$CONTEST_SUBMISSION_RESPONSE")"

CONTEST_STATUS=""
for _ in $(seq 1 30); do
  CONTEST_STATUS="$(TOKEN="$PLAYER_TOKEN" api_json GET "/api/v1/submissions/$CONTEST_SUBMISSION_ID" | jq -r '.data.status')"
  [[ "$CONTEST_STATUS" == "accepted" ]] && break
  sleep 1
done
if [[ "$CONTEST_STATUS" != "accepted" ]]; then
  echo "contest submission $CONTEST_SUBMISSION_ID ended with status $CONTEST_STATUS" >&2
  exit 1
fi
require_metric "${WORKER_URL:-http://localhost:8081}" "soj_worker_judge_task_dispatch_total"

# Acknowledgement removes private payloads. Inspect counters and committed
# outcomes, not retained stream entries.
ASYNC_DB_ROWS="$(compose exec -T postgres psql -U soj -d soj -Atc "
select count(distinct submission_id)
from judge_attempts
where submission_id in ($SUBMISSION_ID, $CONTEST_SUBMISSION_ID)
  and status = 3 and verdict = 1 and finished_at is not null;
" | tr -d '\r[:space:]')"
if [[ "$ASYNC_DB_ROWS" != "2" ]]; then
  echo "async judge DB state rows = $ASYNC_DB_ROWS, want 2" >&2
  exit 1
fi

CASE_RESULT_ROWS="$(compose exec -T postgres psql -U soj -d soj -Atc "
select count(*)
from test_case_results jcr
join judge_attempts ja on ja.id = jcr.judge_attempt_id
where ja.submission_id in ($SUBMISSION_ID, $CONTEST_SUBMISSION_ID);
" | tr -d '\r[:space:]')"

SCOREBOARD="$(api_json GET "/api/v1/contests/$CONTEST_ID/scoreboard?view=live")"
SOLVED_COUNT="$(jq -r '.data.rows[0].solved_count' <<<"$SCOREBOARD")"
if [[ "$SOLVED_COUNT" != "1" ]]; then
  echo "scoreboard solved_count = $SOLVED_COUNT, want 1" >&2
  exit 1
fi

api_json PATCH "/api/v1/contests/$CONTEST_ID" "$(jq -cn '{end_at:(now|todate)}')" >/dev/null
expect_player_status 403 "$WORKSPACE"
wait_final() {
  local previous="$1" current=""
  for _ in $(seq 1 65); do
    current="$(compose exec -T postgres psql -U soj -d soj -Atc "
      select extract(epoch from c.standings_finalized_at)
      from contests c join contest_frozen_standings f on f.contest_id = c.id
      where c.id = $CONTEST_ID and f.user_id = $PLAYER_ID and f.solved_count = 1
        and c.frozen_standings_published_at is not null
        and c.standings_finalized_at is not null;")"
    if [[ -n "$current" && "$current" != "$previous" ]]; then
      printf '%s\n' "$current"
      return
    fi
    sleep 1
  done
  echo "contest standings not finalized" >&2
  return 1
}
FINAL_TIME="$(wait_final "")"
api_json GET "/api/v1/contests/$CONTEST_ID/scoreboard?view=frozen" | jq -e '.data.rows[0].solved_count==1' >/dev/null
FROZEN_BEFORE="$(compose exec -T postgres psql -U soj -d soj -Atc "select row_to_json(f) from contest_frozen_standings f where contest_id = $CONTEST_ID")"

CONTEST_REJUDGE_RESPONSE="$(api_json POST /api/v1/rejudge-batches "{\"contest_id\":$CONTEST_ID,\"reason\":\"smoke contest rejudge\"}")"
CONTEST_REJUDGE_BATCH_ID="$(jq -r '.data.id' <<<"$CONTEST_REJUDGE_RESPONSE")"
CONTEST_REJUDGE_STATUS=""
for _ in $(seq 1 30); do
  CONTEST_REJUDGE_STATUS="$(api_json GET "/api/v1/rejudge-batches/$CONTEST_REJUDGE_BATCH_ID" | jq -r '.data.batch.status')"
  [[ "$CONTEST_REJUDGE_STATUS" == "completed" ]] && break
  sleep 1
done
if [[ "$CONTEST_REJUDGE_STATUS" != "completed" ]]; then
  echo "contest rejudge batch $CONTEST_REJUDGE_BATCH_ID ended with status $CONTEST_REJUDGE_STATUS" >&2
  exit 1
fi

wait_final "$FINAL_TIME" >/dev/null
api_json GET "/api/v1/contests/$CONTEST_ID/scoreboard?view=final" | jq -e '.data.rows[0].solved_count==1' >/dev/null
FROZEN_AFTER="$(compose exec -T postgres psql -U soj -d soj -Atc "select row_to_json(f) from contest_frozen_standings f where contest_id = $CONTEST_ID")"
[[ "$FROZEN_BEFORE" == "$FROZEN_AFTER" ]] || { echo "rejudge changed frozen standings" >&2; exit 1; }
if [[ "$CASE_RESULT_ROWS" -lt 3 ]]; then
  echo "missing test case outcomes" >&2
  exit 1
fi
echo "smoke ok: problem=$PROBLEM_ID submission=$SUBMISSION_ID rejudge_batch=$REJUDGE_BATCH_ID canceled_rejudge_batch=$CANCEL_REJUDGE_BATCH_ID contest=$CONTEST_ID contest_submission=$CONTEST_SUBMISSION_ID contest_rejudge_batch=$CONTEST_REJUDGE_BATCH_ID async_rows=$ASYNC_DB_ROWS case_results=$CASE_RESULT_ROWS"
