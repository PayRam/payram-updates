#!/usr/bin/env bash
# End-to-end test of payram-updater against real PayRam containers.
#
# It runs PayRam (real released images) in a container named payram-e2e on
# 127.0.0.1:18080, drives the updater built from this checkout through
# updates that succeed, fail at each step, get killed or stopped midway, and
# through restores, and after every scenario checks the promise: exactly one
# PayRam container running and answering, with its restart policy, nothing
# else able to start on its own, and the database's marker row intact.
#
# Test-only images (a version whose API never answers, one that exits) are
# built locally under $IMAGE_REPO; nothing touches payramapp/payram
# tags or any other container. Needs Docker, Go, curl, python3, ~8 GB disk.
#
# Usage: test/e2e/run.sh [scenario ...]   (default: all, in order)
#   E2E_WORK_DIR   working directory (default: $TMPDIR/payram-updater-e2e)
#   E2E_OLD/E2E_NEW  released versions to test (default 3.8.1 / 3.10.0)
#   E2E_KEYS_VERSION  a release that keeps its keys in files (v3.14 or later);
#                     the keys_in_file scenario is skipped without it
#   E2E_KEYS_NEXT     optional: a later such release for the update step
set -uo pipefail

REPO="$(cd "$(dirname "$0")/../.." && pwd)"
E="${E2E_WORK_DIR:-${TMPDIR:-/tmp}/payram-updater-e2e}"
mkdir -p "$E"
E="$(cd "$E" && pwd)"
BIN="$E/payram-updater"
NAME="${E2E_NAME:-payram-e2e}"
IMAGE_REPO="${E2E_IMAGE_REPO:-payram-e2e/payram}"
# E2E_PORT_SHIFT moves every port, so runs with their own E2E_NAME,
# E2E_IMAGE_REPO and E2E_WORK_DIR can go side by side.
SHIFT="${E2E_PORT_SHIFT:-0}"
UPORT=$((25670 + SHIFT))
HPORT=$((18080 + SHIFT))
SPORT=$((18443 + SHIFT))
DPORT=$((15432 + SHIFT))
AES=6b1f0e1d2c3b4a5968778695a4b3c2d1e0f1a2b3c4d5e6f708192a3b4c5d6e7f
HEALTH_URL="http://127.0.0.1:$HPORT"
REAL_DOCKER="${REAL_DOCKER:-$(command -v docker)}"
export REAL_DOCKER
OLD="${E2E_OLD:-3.8.1}"
NEW="${E2E_NEW:-3.10.0}"
KEYS_VERSION="${E2E_KEYS_VERSION:-}"
KEYS_NEXT="${E2E_KEYS_NEXT:-}"
case "$(uname -m)" in arm64|aarch64) ARCH="-arm64" ;; *) ARCH="" ;; esac
export E2E_FAIL_DIR="$E/fail"
export E2E_ARGV_LOG="$E/docker-argv.log"
: > "$E2E_ARGV_LOG"
mkdir -p "$E2E_FAIL_DIR" "$E/state" "$E/backups"
cp "$REPO/test/e2e/docker-shim.sh" "$E/docker" && chmod 755 "$E/docker"
# A key pair of this run signs its policies; its public half is built in.
[ -f "$E/policy-key.pem" ] || openssl genpkey -algorithm ed25519 -out "$E/policy-key.pem" 2>/dev/null
POLICY_KEY="$(openssl pkey -in "$E/policy-key.pem" -pubout -outform DER | tail -c 32 | openssl base64 -A)"
(cd "$REPO" && go build -ldflags "-X github.com/payram/payram-updater/internal/policy.SigningPublicKey=$POLICY_KEY" -o "$BIN" ./cmd/payram-updater) || { echo "build failed"; exit 1; }

log() { printf '\n[%s] %s\n' "$(date +%H:%M:%S)" "$*"; }
pass() { printf '  PASS %s\n' "$*"; }
fail() { printf '  FAIL %s\n' "$*"; FAILURES=$((FAILURES + 1)); }
FAILURES=0

write_config() {
  # 99.0.x are the test-only versions: 99.0.1 never answers its health
  # check, 99.0.2 exits on start, 99.0.9 does not exist anywhere.
  cat > "$E/policy.json" <<JSON
{"schema_version":1,"latest":"$NEW","updater_api_init_version":"1.9.6","arch_support":{"arm64":"1.9.1"},"breakpoints":[],
 "releases":["99.0.9","99.0.3","99.0.2","99.0.1","$NEW","$OLD"]}
JSON
  cat > "$E/manifest.json" <<'JSON'
{"image":{"repo":"payramapp/payram"},"health_check":{"endpoint":"/api/v1/health"}}
JSON
}

health() { curl -sk -m 3 "$HEALTH_URL/api/v1/health"; }

wait_payram_healthy() {
  local deadline=$((SECONDS + ${1:-600}))
  while [ $SECONDS -lt $deadline ]; do
    health | grep -q '"status":"ok"' && return 0
    sleep 3
  done
  return 1
}

# make_certs: a self-signed certificate where PayRam's nginx looks for one
# (SSL_CERT_PATH/fullchain.pem and privkey.pem), as Let's Encrypt leaves it.
make_certs() {
  [ -f "$E/certs/fullchain.pem" ] && return 0
  mkdir -p "$E/certs"
  openssl req -x509 -newkey rsa:2048 -nodes -days 30 -subj /CN=localhost \
    -keyout "$E/certs/privkey.pem" -out "$E/certs/fullchain.pem" >/dev/null 2>&1
}

# fresh_payram VERSION [LAYOUT] starts PayRam the way an install does:
#   default     named volumes; port 80 on 127.0.0.1:$HPORT and the database
#               port published (as installs before 28 May 2026 did)
#   setup       as setup_payram.sh runs it on a server with a certificate:
#               host folders for /root/payram and the logs, the certificate
#               folder read-only, ports 80 and 443, SSL_CERT_PATH set
#   https       like setup, with only 443 published (PayRam answers on HTTPS
#               only, with a certificate that does not name 127.0.0.1)
#   autoremove  started with --rm, as the DigitalOcean image's systemd unit does
# and KEY says how the install key reaches it:
#   env         -e AES_KEY, as installs before v3.14 do
#   file        keys/install.key written into the data folder before the start
#               and no AES_KEY, as setup_payram.sh installs v3.14 and later
fresh_payram() {
  local version="$1" layout="${2:-default}" key="${3:-env}"
  log "Fresh PayRam $version ($layout layout, key in $key)"
  $REAL_DOCKER rm -f $NAME $NAME-next $NAME-previous $NAME-failed >/dev/null 2>&1
  $REAL_DOCKER ps -a --format '{{.Names}}' | grep "^$NAME-previous-" | xargs -r $REAL_DOCKER rm -f >/dev/null 2>&1
  $REAL_DOCKER volume rm $NAME-core $NAME-log $NAME-db >/dev/null 2>&1
  rm -rf "$E/state" "$E/backups" "$E/host"; mkdir -p "$E/state" "$E/backups"
  local opts=() ssl="" data=$NAME-core
  case "$layout" in
    default)
      opts=(--restart unless-stopped -p "127.0.0.1:$HPORT:80" -p "127.0.0.1:$DPORT:5432"
            -v $NAME-core:/root/payram -v $NAME-log:/var/log)
      HEALTH_URL="http://127.0.0.1:$HPORT" ;;
    setup|https)
      make_certs; mkdir -p "$E/host/core" "$E/host/log"; ssl=/etc/letsencrypt; data="$E/host/core"
      opts=(--restart unless-stopped -v "$E/host/core:/root/payram" -v "$E/host/log:/var/log" -v "$E/certs:/etc/letsencrypt:ro")
      if [ "$layout" = setup ]; then
        opts+=(-p "127.0.0.1:$HPORT:80" -p "127.0.0.1:$SPORT:443" -p "127.0.0.1:$DPORT:5432")
      else
        opts+=(-p "127.0.0.1:$SPORT:443")
      fi
      HEALTH_URL="https://127.0.0.1:$SPORT" ;;
    autoremove)
      opts=(--rm -p "127.0.0.1:$HPORT:80" -v $NAME-core:/root/payram -v $NAME-log:/var/log)
      HEALTH_URL="http://127.0.0.1:$HPORT" ;;
  esac
  local key_env=(-e "AES_KEY=$AES")
  if [ "$key" = file ]; then
    # The key goes in on stdin, so it is on no command line.
    printf '%s' "$AES" | $REAL_DOCKER run --rm -i --entrypoint sh -v "$data:/root/payram" $IMAGE_REPO:$version \
      -c 'mkdir -p /root/payram/keys && cat > /root/payram/keys/install.key && chmod 0400 /root/payram/keys/install.key' \
      || { fail "could not write keys/install.key for PayRam $version"; return 1; }
    key_env=()
  fi
  $REAL_DOCKER run -d --name $NAME "${opts[@]}" ${key_env[@]+"${key_env[@]}"} \
    -e BLOCKCHAIN_NETWORK_TYPE=testnet -e SERVER=DEVELOPMENT -e POSTGRES_SSLMODE=disable \
    -e POSTGRES_HOST=localhost -e POSTGRES_PORT=5432 -e POSTGRES_DATABASE=payram \
    -e POSTGRES_USERNAME=payram -e POSTGRES_PASSWORD=payram123 -e SSL_CERT_PATH=$ssl \
    -e PAYMENTS_APP_SERVER_URL=https://x.payram.com -e PAYRAM_E2E_EMPTY= \
    -v $NAME-db:/var/lib/payram/db/postgres \
    $IMAGE_REPO:$version >/dev/null || { fail "could not start PayRam $version"; return 1; }
  if wait_payram_healthy 600; then pass "PayRam $version healthy"; else fail "PayRam $version never healthy"; return 1; fi
  sql "create table if not exists e2e_marker(id int); insert into e2e_marker values (42);" >/dev/null
}

# sql runs a statement as the postgres OS user over the local socket (how
# v3.14 is reached: it has no password to give); a release that does not
# accept that login is reached with the password, as before.
sql() {
  local out
  if out=$($REAL_DOCKER exec -u postgres $NAME psql -d payram -Atc "$1" 2>&1); then printf '%s\n' "$out"; return 0; fi
  $REAL_DOCKER exec -e PGPASSWORD=payram123 $NAME psql -h 127.0.0.1 -U payram -d payram -Atc "$1" 2>&1
}

# seed_secrets makes what an install keeps encrypted, through PayRam's own API:
# an owner, a hot wallet and an API key. check_secrets proves they still open:
# the API key is accepted, the owner signs in, and every stored secret is byte
# for byte what this version wrote (another version's format would not be).
SECRETS_SQL="select md5(string_agg(v, ',' order by v)) from (select 'w'||id||private_key v from wallets union all select 'k'||id||key from api_keys union all select 'c'||id||config_value||coalesce(override_config_value,'') from configurations where config_key like '%secret%') s"
api() { curl -sk -m 10 -H 'Content-Type: application/json' "$@"; }
seed_secrets() {
  local base="$HEALTH_URL/api/v1" token
  OWNER='{"email":"owner@example.com","password":"Test-Only-1234!"}'
  token=$(api -X POST "$base/signup" -d "$OWNER" | field accessToken)
  api -o /dev/null -X POST "$base/external-platform" -H "Authorization: Bearer $token" -d '{"name":"shop","website":"https://x.payram.com"}'
  api -o /dev/null -X POST "$base/wallets/hot/eoa/blockchain_family/ETH_Family" -H "Authorization: Bearer $token" -d "{\"name\":\"hot\",\"privateKey\":\"$(openssl rand -hex 32)\"}"
  API_KEY=$(api -X POST "$base/external-platform/1/api-key" -H "Authorization: Bearer $token" -d '{"roleName":"platform_admin","description":"e2e"}' | field key)
  SECRETS=$(sql "$SECRETS_SQL"); [ ${#SECRETS} = 32 ] || fail "the secrets could not be read: $SECRETS"
  [ -n "$API_KEY" ] && [ "$(sql "select count(*) from wallets where private_key <> ''")" = 1 ] && pass "a hot wallet and an API key exist" || fail "could not make the secrets"
  API_KEY_ANSWER=$(api -o /dev/null -w '%{http_code}' "$base/currency" -H "API-Key: $API_KEY")
}
check_secrets() { # [converted]: another version may have stored them again
  local base="$HEALTH_URL/api/v1" answer
  if [ "${1:-}" != converted ]; then
    [ "$(sql "$SECRETS_SQL")" = "$SECRETS" ] && pass "the hot wallet key, API key and settings are stored as $OLD wrote them" \
      || fail "stored secrets changed: $(sql "select 'wallet '||left(private_key,4) from wallets union all select 'API key '||left(key,4) from api_keys" | tr '\n' ' ')"
  fi
  answer=$(api -o /dev/null -w '%{http_code}' "$base/currency" -H "API-Key: $API_KEY")
  [ "$answer" = "$API_KEY_ANSWER" ] && pass "PayRam accepts the API key as before ($answer)" || fail "the API key gets $answer, before the update $API_KEY_ANSWER"
  [ -n "$(api -X POST "$base/signin" -d "$OWNER" | field accessToken)" ] && pass "the owner signs in" || fail "the owner cannot sign in"
}

updater_env() {
  exec env -i PATH="$PATH" HOME="$HOME" \
      DOCKER_BIN="$E/docker" REAL_DOCKER="$REAL_DOCKER" E2E_FAIL_DIR="$E2E_FAIL_DIR" E2E_ARGV_LOG="$E2E_ARGV_LOG" \
      STATE_DIR="$E/state" BACKUP_DIR="$E/backups" \
      POLICY_URL="$E/policy.json" RUNTIME_MANIFEST_URL="$E/manifest.json" \
      IMAGE_REPO_OVERRIDE=$IMAGE_REPO UPDATER_PORT=$UPORT \
      EXECUTION_MODE=execute HEALTH_CHECK_TIMEOUT_SECONDS="${HC:-600}" FETCH_TIMEOUT_SECONDS=10 "$@"
}

start_updater() {
  stop_updater
  if [ ! -f "$E/state/updater-config.json" ]; then
    ( cd "$E" && updater_env "$BIN" init --no-autoupdate >>"$E/updater.log" 2>&1 ) || fail "payram-updater init failed (see updater.log)"
  fi
  log "Starting updater (health timeout ${HC:-600}s)"
  if lsof -nP -iTCP:$UPORT -sTCP:LISTEN >/dev/null 2>&1; then fail "port $UPORT is already taken"; return 1; fi
  cd "$E" || return 1
  ( updater_env "$BIN" serve >>"$E/updater.log" 2>&1 ) &
  echo $! > "$E/updater.pid"
  cd - >/dev/null || return 1
  for _ in $(seq 1 50); do
    kill -0 "$(cat "$E/updater.pid")" 2>/dev/null || { fail "updater exited at start (see updater.log)"; return 1; }
    curl -s -m 1 "http://127.0.0.1:$UPORT/health" | grep -q ok && { pass "updater answers /health (pid $(cat "$E/updater.pid"))"; return 0; }
    sleep 0.2
  done
  fail "updater did not answer /health within 10s"
}

stop_updater() {
  [ -f "$E/updater.pid" ] || return 0
  local pid; pid=$(cat "$E/updater.pid")
  kill -TERM "$pid" 2>/dev/null && for _ in $(seq 1 900); do kill -0 "$pid" 2>/dev/null || break; sleep 1; done
  rm -f "$E/updater.pid"
}

kill_updater() {
  local pid; pid=$(cat "$E/updater.pid"); kill -KILL "$pid"; rm -f "$E/updater.pid"; log "Updater killed (SIGKILL)"
}

status() { curl -s -m 5 "http://127.0.0.1:$UPORT/upgrade/status"; }
field() { python3 -c 'import json,sys; d=json.load(sys.stdin); print(d.get(sys.argv[1]) or "")' "$1"; }

run_update() {
  log "Update to $1"
  curl -s -m 60 -X POST "http://127.0.0.1:$UPORT/upgrade/run" -H 'Content-Type: application/json' \
    -d "{\"requestedTarget\":\"$1\"}"
  echo
}

wait_job_done() {
  local deadline=$((SECONDS + ${1:-1200})) state
  while [ $SECONDS -lt $deadline ]; do
    state=$(status | field state)
    case "$state" in READY|FAILED) break ;; esac
    sleep 3
  done
  status > "$E/last-status.json"
  python3 - "$E/last-status.json" <<'PY'
import json,sys
d=json.load(open(sys.argv[1]))
print("  state=%s failureCode=%s causeCode=%s stage=%s" % (d.get("state"), d.get("failureCode"), d.get("causeCode"), d.get("switchStage")))
print("  message=%s" % d.get("message"))
PY
}

wait_job_state() {
  local want="$1" deadline=$((SECONDS + ${2:-600}))
  while [ $SECONDS -lt $deadline ]; do
    [ "$(status | field state)" = "$want" ] && return 0
    sleep 1
  done
  return 1
}

expect_job() {
  local state code cause
  state=$(field state < "$E/last-status.json"); code=$(field failureCode < "$E/last-status.json"); cause=$(field causeCode < "$E/last-status.json")
  [ "$state" = "$1" ] && [ "$code" = "${2:-}" ] && [ "$cause" = "${3:-}" ] \
    && pass "job $1 ${2:-} ${3:-}" || fail "job is $state/$code/$cause, want $1/${2:-}/${3:-}"
}

# The promise: one PayRam container named payram-e2e, running image, healthy,
# restart policy unless-stopped; no other payram-e2e* container running or able
# to restart on its own; the marker row survives.
expect_payram() {
  local image="$IMAGE_REPO:$1"
  local got
  got=$($REAL_DOCKER inspect -f '{{.Config.Image}}|{{.State.Running}}|{{.HostConfig.RestartPolicy.Name}}' $NAME 2>/dev/null)
  [ "$got" = "$image|true|unless-stopped" ] && pass "$NAME runs $1 (restart unless-stopped)" || fail "$NAME is '$got', want $image|true|unless-stopped"
  health | grep -q '"status":"ok"' && pass "PayRam answers its health check" || fail "PayRam does not answer: $(health)"
  while read -r other; do
    [ -z "$other" ] && continue
    info=$($REAL_DOCKER inspect -f '{{.State.Running}}|{{.HostConfig.RestartPolicy.Name}}' "$other")
    case "$info" in
      false\|no) pass "$other kept stopped with restart=no" ;;
      *) fail "$other is $info (must be stopped with restart=no)" ;;
    esac
  done < <($REAL_DOCKER ps -a --format '{{.Names}}' | grep "^$NAME-")
  [ "$(sql 'select id from e2e_marker limit 1')" = "42" ] && pass "database marker row intact" || fail "marker row: $(sql 'select id from e2e_marker')"
}

expect_container() { # name exists?
  if $REAL_DOCKER inspect "$1" >/dev/null 2>&1; then [ "$2" = yes ] && pass "$1 exists" || fail "$1 exists"; else [ "$2" = no ] && pass "$1 absent" || fail "$1 absent"; fi
}

# The failed new version migrated the database and moved no money: the
# updater restores the pre-update backup, then switches back, so $OLD runs on
# the database it knows (audit H1: it used to run on the migrated one).
scenario_rollback_after_migrations() {
  fresh_payram ${OLD}${ARCH} || return
  seed_secrets
  local before; before=$(sql "select string_agg(id, ',' order by id) from migrations")
  HC=180 start_updater
  run_update 99.0.1
  wait_job_done 1500
  expect_job FAILED UPGRADE_ROLLED_BACK_RESTORED HEALTHCHECK_FAILED
  expect_payram ${OLD}${ARCH}
  expect_container $NAME-failed yes
  expect_container $NAME-previous no
  [ "$(sql "select string_agg(id, ',' order by id) from migrations")" = "$before" ] \
    && pass "the database has $OLD's migrations again (the backup was restored)" || fail "migrations differ from before the update"
  ls "$E"/backups/*pre-restore-safety* >/dev/null 2>&1 && pass "the migrated database was saved before the restore" || fail "no safety backup of the migrated database"
  grep -q "restored the backup taken at" "$E/last-status.json" && pass "message says the backup was restored" || fail "message: $(field message < "$E/last-status.json")"
  check_secrets
}

# A build that exits at once: its database is started on its own, found
# unchanged, and PayRam is switched back.
scenario_container_exits() {
  HC=600 start_updater
  local start=$SECONDS
  run_update 99.0.2
  wait_job_done 900
  expect_job FAILED UPGRADE_ROLLED_BACK DOCKER_ERROR
  [ $((SECONDS - start)) -lt 420 ] && pass "an exiting container fails fast ($((SECONDS - start))s, not the 600s timeout)" || fail "took $((SECONDS - start))s"
  expect_container $NAME-updater-dbcheck no
  expect_payram ${OLD}${ARCH}
}

# A build that starts, migrates the database and then dies, database and all:
# the backup is restored through the database alone, and PayRam is back.
scenario_exits_after_migrating() {
  fresh_payram ${OLD}${ARCH} || return
  seed_secrets
  local before; before=$(sql "select string_agg(id, ',' order by id) from migrations")
  HC=600 start_updater
  run_update 99.0.3
  wait_job_done 1500
  expect_job FAILED UPGRADE_ROLLED_BACK_RESTORED DOCKER_ERROR
  expect_container $NAME-updater-dbcheck no
  expect_payram ${OLD}${ARCH}
  [ "$(sql "select string_agg(id, ',' order by id) from migrations")" = "$before" ] \
    && pass "the database has $OLD's migrations again" || fail "migrations differ from before the update"
  check_secrets
}

# The power fails right after the backup was restored, before anything else is
# made to fit OLD: the updater finishes the way back when the server is on again.
scenario_power_cut_after_restore() {
  fresh_payram ${OLD}${ARCH} || return
  seed_secrets
  HC=60 start_updater
  rm -f "$E2E_FAIL_DIR/was-cut"
  run_update 99.0.1
  wait_job_state VERIFYING 600 || { fail "never reached VERIFYING"; return; }
  # The first call after the restore: the container that makes the database fit
  # a version from before v3.14, else the switch back itself.
  local at=rename; case "$OLD" in 3.[0-9].*|3.1[0-3].*) at=--network ;; esac; case "$NEW" in 3.[0-9].*|3.1[0-3].*) at=rename ;; esac
  echo "$NAME $E/updater.pid" > "$E2E_FAIL_DIR/cut-$at"
  for _ in $(seq 1 300); do [ -f "$E2E_FAIL_DIR/was-cut" ] && break; sleep 1; done
  [ -f "$E2E_FAIL_DIR/was-cut" ] && grep -q "Restore committed" "$E/updater.log" && pass "the power failed after the restore" || { fail "no power cut after the restore"; rm -f "$E2E_FAIL_DIR"/cut-*; return; }
  rm -f "$E/updater.pid"
  HC=60 start_updater
  wait_job_done 900
  expect_job FAILED UPGRADE_ROLLED_BACK_RESTORED UPGRADE_INTERRUPTED
  expect_container $NAME-updater-dbcheck no
  expect_payram ${OLD}${ARCH}
  check_secrets
}

# An update of two steps whose second fails goes back to the step in between
# (NEW), with the backup taken before the first: NEW converts OLD's data again.
scenario_second_step_fails() {
  fresh_payram ${OLD}${ARCH} || return
  seed_secrets
  auto_policy 1 99.0.1 allowed 99.0.1
  HC=90 start_updater
  run_update latest
  wait_job_done 1500
  expect_job FAILED UPGRADE_ROLLED_BACK_RESTORED HEALTHCHECK_FAILED
  expect_container $NAME-updater-dbcheck no
  expect_payram ${NEW}${ARCH}
  check_secrets converted
}

# The same across v3.14 (OLD before it, NEW not): a version that stopped without
# migrating may have changed the login and secrets, so nothing is started.
scenario_exits_across_v314() {
  fresh_payram ${OLD}${ARCH} || return
  HC=600 start_updater
  run_update 99.0.2
  wait_job_done 900
  expect_job FAILED ROLLBACK_PREPARE_REFUSED DOCKER_ERROR
  expect_container $NAME-updater-dbcheck no
  [ "$($REAL_DOCKER inspect -f '{{.State.Running}}' $NAME $NAME-previous | sort -u)" = false ] \
    && pass "neither version runs" || fail "a version runs on a database it may not fit"
}

scenario_pull_fails() {
  HC=600 start_updater
  local id; id=$($REAL_DOCKER inspect -f '{{.Id}}' $NAME)
  run_update 99.0.9
  wait_job_done 300
  expect_job FAILED DOCKER_PULL_FAILED
  [ "$($REAL_DOCKER inspect -f '{{.Id}}' $NAME)" = "$id" ] && pass "PayRam's container was not touched" || fail "container changed"
  grep -q "Nothing was changed\|was not changed" "$E/last-status.json" && pass "message says nothing changed" || fail "message: $(field message < "$E/last-status.json")"
  expect_payram ${OLD}${ARCH}
}

scenario_concurrent_click() {
  HC=60 start_updater
  run_update 99.0.1 >/dev/null
  local second; second=$(curl -s -o /dev/null -w '%{http_code}' -X POST "http://127.0.0.1:$UPORT/upgrade/run" -d '{"requestedTarget":"99.0.1"}')
  [ "$second" = 409 ] && pass "second Update click refused (409)" || fail "second click got $second"
  wait_job_done 900
  expect_payram ${OLD}${ARCH}
}

scenario_happy_upgrade() {
  HC=600 start_updater
  run_update "$NEW"
  wait_job_done 1500
  expect_job READY
  expect_payram ${NEW}${ARCH}
  expect_container $NAME-previous no
  ports=$($REAL_DOCKER port $NAME)
  echo "$ports" | grep -q "80/tcp -> 127.0.0.1:$HPORT" && pass "loopback-only host port kept" || fail "ports: $ports"
  echo "$ports" | grep -q "5432" && fail "database port still published: $ports" || pass "database port no longer published"
  mounts=$($REAL_DOCKER inspect -f '{{range .Mounts}}{{.Type}}:{{.Name}}->{{.Destination}} {{end}}' $NAME)
  echo "$mounts" | grep -q "volume:$NAME-db->/var/lib/payram/db/postgres" && pass "data volume mounted by name" || fail "mounts: $mounts"
  $REAL_DOCKER image inspect $IMAGE_REPO:${OLD}${ARCH} >/dev/null 2>&1 && pass "previous image kept for a manual rollback" || fail "previous image pruned"
  ls "$E/backups" | head -3
  perms=$(python3 -c 'import os,sys; print(" ".join(sorted({oct(os.stat(f).st_mode & 0o777)[2:] for f in sys.argv[1:]})))' "$E/backups"/*)
  [ "$perms" = 600 ] && pass "backups are readable by their owner only (mode 600)" || fail "backup modes: $perms"
}

scenario_killed_mid_update() {
  HC=600 start_updater
  run_update 99.0.1
  if wait_job_state VERIFYING 900; then sleep 20; kill_updater; else fail "never reached VERIFYING"; return; fi
  $REAL_DOCKER ps -a --format '{{.Names}} {{.Image}} {{.Status}}' | grep "^$NAME"
  HC=600 start_updater
  wait_job_done 1200
  expect_job FAILED UPGRADE_ROLLED_BACK UPGRADE_INTERRUPTED
  expect_payram ${NEW}${ARCH}
}

scenario_sigterm_mid_update() {
  HC=90 start_updater
  run_update 99.0.1
  if wait_job_state VERIFYING 900; then sleep 5; else fail "never reached VERIFYING"; return; fi
  log "SIGTERM to the updater during verification"
  local pid; pid=$(cat "$E/updater.pid"); kill -TERM "$pid"
  for _ in $(seq 1 900); do kill -0 "$pid" 2>/dev/null || break; sleep 1; done
  rm -f "$E/updater.pid"
  grep -q "Waiting up to" "$E/updater.log" && pass "updater waited for the update before exiting" || fail "updater did not wait"
  python3 - "$E/state/jobs/latest/status.json" <<'PY'
import json,sys; d=json.load(open(sys.argv[1])); print("  job after shutdown: state=%s code=%s cause=%s" % (d["state"], d.get("failureCode"), d.get("causeCode")))
PY
  [ "$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["state"])' "$E/state/jobs/latest/status.json")" = FAILED ] && pass "job finished (switched back) before the updater exited" || fail "job left active"
  expect_payram ${NEW}${ARCH}
}

scenario_start_fails() {
  HC=600 start_updater
  touch "$E2E_FAIL_DIR/start-$NAME"
  run_update "$NEW"
  wait_job_done 900
  expect_job FAILED UPGRADE_ROLLED_BACK DOCKER_ERROR
  expect_payram ${NEW}${ARCH}
}

scenario_manual_mode_token() {
  HC=600 start_updater
  local code
  code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "http://127.0.0.1:$UPORT/upgrade/plan" -H 'Content-Type: application/json' \
    -d "{\"mode\":\"MANUAL\",\"source\":\"CLI\",\"requestedTarget\":\"$NEW\"}")
  [ "$code" = 403 ] && pass "manual mode refused to a program without root's token (403)" || fail "manual mode without the token got $code"
  cli dry-run --mode manual --to "$NEW" > "$E/dry-run.log" 2>&1 && grep -q '"mode": "MANUAL"' "$E/dry-run.log" \
    && pass "payram-updater dry-run --mode manual works with the token" || fail "CLI manual dry-run: $(tail -3 "$E/dry-run.log")"
  [ "$(python3 -c 'import os,sys; print(oct(os.stat(sys.argv[1]).st_mode & 0o777)[2:])' "$E/state/cli-token")" = 600 ] \
    && pass "CLI token is readable by its owner only" || fail "cli-token mode"
}

scenario_backup_fails() {
  HC=600 start_updater
  # The dump itself fails (all 3 attempts), after PayRam's programs were stopped.
  echo 3 > "$E2E_FAIL_DIR/arg--Fc"
  run_update "$NEW"
  wait_job_done 900
  rm -f "$E2E_FAIL_DIR/arg--Fc"
  expect_job FAILED BACKUP_FAILED_AFTER_QUIESCE
  grep -q "was not changed" "$E/last-status.json" && pass "message says PayRam was not changed" || fail "message: $(field message < "$E/last-status.json")"
  local stopped; stopped=$($REAL_DOCKER exec $NAME supervisorctl status 2>/dev/null | grep -v -E 'postgres|redis' | grep -c -E 'STOPPED|EXITED')
  [ "$stopped" = 0 ] && pass "every program stopped for the backup runs again" || fail "$stopped programs still stopped: $($REAL_DOCKER exec $NAME supervisorctl status | grep -E 'STOPPED|EXITED')"
  expect_container $NAME-next no
  expect_payram ${OLD}${ARCH}
}

# A job left active by an updater from before the container switch (v0.2.3):
# it stopped PayRam's programs for the backup and died. The new updater, on
# start, starts them again and ends the job, and the next update works.
scenario_interrupted_old_updater_job() {
  fresh_payram ${OLD}${ARCH} || return
  HC=600 start_updater
  stop_updater
  $REAL_DOCKER exec $NAME supervisorctl stop payram-core webhook-processor deposit-processor >/dev/null 2>&1
  mkdir -p "$E/state/jobs/latest"
  cat > "$E/state/jobs/latest/status.json" <<JSON
{"jobId":"job-v023","mode":"DASHBOARD","requestedTarget":"$NEW","resolvedTarget":"$NEW","state":"BACKING_UP","failureCode":"","message":"Creating database backup","createdAt":"2026-10-20T10:00:00Z","updatedAt":"2026-10-20T10:01:00Z"}
JSON
  HC=600 start_updater
  wait_job_done 900
  expect_job FAILED UPGRADE_INTERRUPTED
  local stopped; stopped=$($REAL_DOCKER exec $NAME supervisorctl status 2>/dev/null | grep -c -E '^(payram-core|webhook-processor|deposit-processor) .*(STOPPED|EXITED)')
  [ "$stopped" = 0 ] && pass "programs the old updater stopped run again" || fail "programs still stopped"
  expect_payram ${OLD}${ARCH}
  run_update "$NEW"
  wait_job_done 1500
  expect_job READY
  expect_payram ${NEW}${ARCH}
}

# PayRam set up the way setup_payram.sh does it on a server with a
# certificate. The update must keep every host folder (the certificate one
# read-only), both web ports and every setting, an empty one included.
scenario_setup_script_install() {
  fresh_payram ${OLD}${ARCH} setup || return
  HC=600 start_updater
  run_update "$NEW"
  wait_job_done 1500
  expect_job READY
  expect_payram ${NEW}${ARCH}
  local mounts env ports
  mounts=$($REAL_DOCKER inspect -f '{{range .Mounts}}{{.Type}}:{{.Source}}->{{.Destination}}:{{.RW}} {{end}}' $NAME)
  echo "$mounts" | grep -q "bind:[^ ]*/host/core->/root/payram:true" && pass "host folder for /root/payram kept" || fail "mounts: $mounts"
  echo "$mounts" | grep -q "bind:[^ ]*/certs->/etc/letsencrypt:false" && pass "certificate folder kept, read-only" || fail "mounts: $mounts"
  env=$($REAL_DOCKER inspect -f '{{range .Config.Env}}{{println .}}{{end}}' $NAME)
  echo "$env" | grep -qx "AES_KEY=$AES" && pass "AES key carried over unchanged" || fail "AES_KEY not carried over"
  echo "$env" | grep -qx "SSL_CERT_PATH=/etc/letsencrypt" && pass "SSL_CERT_PATH kept" || fail "SSL_CERT_PATH: $(echo "$env" | grep SSL_CERT_PATH)"
  echo "$env" | grep -qx "PAYRAM_E2E_EMPTY=" && pass "a setting with an empty value is kept, empty" || fail "PAYRAM_E2E_EMPTY: '$(echo "$env" | grep PAYRAM_E2E_EMPTY)'"
  ports=$($REAL_DOCKER port $NAME)
  echo "$ports" | grep -q "443/tcp -> 127.0.0.1:$SPORT" && echo "$ports" | grep -q "80/tcp -> 127.0.0.1:$HPORT" \
    && pass "both web ports kept" || fail "ports: $ports"
  echo "$ports" | grep -q 5432 && fail "database port still published" || pass "database port no longer published"
}

# PayRam answers on HTTPS only (443), the case of the merchant whose update
# was reported failed: the updater must find it there and check it over TLS.
scenario_https_only_install() {
  fresh_payram ${OLD}${ARCH} https || return
  HC=600 start_updater
  run_update "$NEW"
  wait_job_done 1500
  expect_job READY
  grep -q "PayRam answers at https://127.0.0.1:$SPORT" "$E/state/jobs/latest/logs.txt" \
    && pass "updater found PayRam on https://127.0.0.1:$SPORT" || fail "log: $(grep -i 'answers at\|CORE_BASE_URL\|not answering' "$E/state/jobs/latest/logs.txt" | tail -2)"
  expect_payram ${NEW}${ARCH}
}

# A container started with --rm is deleted by Docker when it stops, so the
# updater could never switch back: it must refuse before touching anything.
scenario_auto_remove_refused() {
  fresh_payram ${OLD}${ARCH} autoremove || return
  HC=600 start_updater
  local id; id=$($REAL_DOCKER inspect -f '{{.Id}}' $NAME)
  run_update "$NEW"
  wait_job_done 300
  expect_job FAILED CONTAINER_NOT_REPLACEABLE
  [ "$($REAL_DOCKER inspect -f '{{.Id}} {{.State.Running}}' $NAME 2>/dev/null)" = "$id true" ] \
    && pass "PayRam's container was not touched and still runs" || fail "container changed or stopped"
  health | grep -q '"status":"ok"' && pass "PayRam answers its health check" || fail "PayRam does not answer"
  expect_container $NAME-next no
  $REAL_DOCKER rm -f $NAME >/dev/null 2>&1
}

# A sweep the failed new version started (the lock row PayRam writes before it
# broadcasts one) does not stop the way back: the blockchain has it.
scenario_sweep_is_restored() {
  fresh_payram ${OLD}${ARCH} || return
  HC=60 start_updater
  run_update 99.0.1
  if wait_job_state VERIFYING 900; then sleep 20; else fail "never reached VERIFYING"; return; fi
  sql "insert into generic_data_stores (created_at, updated_at, type, valid_till, data, status) values (now(), now(), 'sweep_initiated', now() + interval '9 hours', '{\"address\":\"0xe2e\",\"txHash\":\"0xe2e\"}', 'active')" >/dev/null \
    && pass "a sweep was started by the new version (simulated)" || fail "could not insert the sweep lock: $(sql 'select 1')"
  wait_job_done 900
  expect_job FAILED UPGRADE_ROLLED_BACK_RESTORED HEALTHCHECK_FAILED
  expect_payram ${OLD}${ARCH}
}

# The failed new version migrated the database AND sent gas to a deposit
# address while it ran: restoring would forget it, so the updater neither restores nor switches back. PayRam stays
# on the new version; the old one stays aside, stopped.
scenario_money_moved_not_restored() {
  fresh_payram ${OLD}${ARCH} || return
  HC=120 start_updater
  run_update 99.0.1
  if wait_job_state VERIFYING 900; then sleep 20; else fail "never reached VERIFYING"; return; fi
  sql "insert into internal_blockchain_transactions (created_at, updated_at, blockchain_code, tx_hash, unique_tx_hash, blockchain_id) select now(), now(), code, '0xe2e', '0xe2e', id from blockchains limit 1" >/dev/null \
    && pass "gas was sent by the new version (simulated)" || fail "could not insert the gas transfer: $(sql 'select 1')"
  wait_job_done 1500
  expect_job FAILED UPGRADE_MONEY_MOVED_NOT_RESTORED HEALTHCHECK_FAILED
  [ "$($REAL_DOCKER inspect -f '{{.Config.Image}}|{{.State.Running}}' $NAME)" = "$IMAGE_REPO:99.0.1${ARCH}|true" ] \
    && pass "$NAME was left on the new version, running" || fail "$NAME: $($REAL_DOCKER inspect -f '{{.Config.Image}}|{{.State.Status}}' $NAME)"
  [ "$($REAL_DOCKER inspect -f '{{.State.Running}}|{{.HostConfig.RestartPolicy.Name}}' $NAME-previous)" = "false|no" ] \
    && pass "$NAME-previous kept stopped with restart=no" || fail "$NAME-previous: $($REAL_DOCKER inspect -f '{{.State.Status}}|{{.HostConfig.RestartPolicy.Name}}' $NAME-previous)"
  [ "$(sql "select count(*) from internal_blockchain_transactions where tx_hash = '0xe2e'")" = 1 ] && pass "the gas transfer was not restored away" || fail "gas transfer gone"
  [ "$(sql 'select id from e2e_marker limit 1')" = "42" ] && pass "database marker row intact" || fail "marker row"
  local stopped; stopped=$($REAL_DOCKER exec $NAME supervisorctl status 2>/dev/null | grep -v -E 'postgres|redis' | grep -c -E 'STOPPED')
  [ "$stopped" = 0 ] && pass "the new version's programs run again (left as it was)" || fail "$stopped programs still stopped"
  grep -q "Do not restore the backup" "$E/last-status.json" && pass "message warns against restoring" || fail "message: $(field message < "$E/last-status.json")"
  $REAL_DOCKER rm -f $NAME $NAME-previous >/dev/null 2>&1
}

# Over the whole run, no docker command the updater ran carried the AES key or
# the database password: anyone on the server can read a command line.
check_no_secrets_on_command_lines() {
  log "=== no secrets on docker command lines ==="
  local calls; calls=$(wc -l < "$E2E_ARGV_LOG" | tr -d ' ')
  local secrets=(-e "$AES" -e payram123)
  # The install key a v3.14 container keeps in its file.
  [ -s "$E/install-key.seen" ] && secrets+=(-e "$(cat "$E/install-key.seen")")
  if grep -q "${secrets[@]}" "$E2E_ARGV_LOG"; then
    fail "a secret reached a docker command line: $(grep "${secrets[@]}" "$E2E_ARGV_LOG" | head -2 | cut -c1-200)"
  else
    pass "none of the updater's $calls docker commands carried the AES key, the install key or the database password"
  fi
  # Every dump the updater took ran as the postgres user (none, when no
  # scenario took one, is not a failure).
  if grep -q 'pg_dump' "$E2E_ARGV_LOG" && grep 'pg_dump' "$E2E_ARGV_LOG" | grep -v -e '-u postgres' | grep -q .; then
    fail "a pg_dump ran with a password login: $(grep 'pg_dump' "$E2E_ARGV_LOG" | grep -v -e '-u postgres' | head -1 | cut -c1-200)"
  else
    pass "every database dump ran as the postgres user over the local socket"
  fi
}

ensure_test_images() {
  for v in "$OLD" "$NEW"; do
    $REAL_DOCKER image inspect "payramapp/payram:${v}${ARCH}" >/dev/null 2>&1 || $REAL_DOCKER pull -q "payramapp/payram:${v}${ARCH}" >/dev/null
  done
  $REAL_DOCKER image inspect $IMAGE_REPO:${OLD}${ARCH} >/dev/null 2>&1 || $REAL_DOCKER tag payramapp/payram:${OLD}${ARCH} $IMAGE_REPO:${OLD}${ARCH}
  $REAL_DOCKER image inspect $IMAGE_REPO:${NEW}${ARCH} >/dev/null 2>&1 || $REAL_DOCKER tag payramapp/payram:${NEW}${ARCH} $IMAGE_REPO:${NEW}${ARCH}
  # Built from the new release: 99.0.1 runs its migrations but the API is
  # unreachable through nginx; 99.0.2 exits as soon as it starts.
  $REAL_DOCKER image inspect $IMAGE_REPO:99.0.1${ARCH} >/dev/null 2>&1 || printf '%s\n' "FROM payramapp/payram:${NEW}${ARCH}" 'RUN sed -i "s#location /api/v1/ {#location /api/v1-disabled/ {#" /etc/nginx/payram-locations.conf' | $REAL_DOCKER build -q -t $IMAGE_REPO:99.0.1${ARCH} - >/dev/null
  # 99.0.3 answers no health check, migrates, and is killed 25 s after its start.
  $REAL_DOCKER image inspect $IMAGE_REPO:99.0.3${ARCH} >/dev/null 2>&1 || printf '%s\n' "FROM payramapp/payram:${NEW}${ARCH}" 'RUN sed -i "s#location /api/v1/ {#location /api/v1-disabled/ {#" /etc/nginx/payram-locations.conf' 'ENTRYPOINT ["sh", "-c", "/startup.sh & sleep 25; kill -9 -1; exit 3"]' | $REAL_DOCKER build -q -t $IMAGE_REPO:99.0.3${ARCH} - >/dev/null
  $REAL_DOCKER image inspect $IMAGE_REPO:99.0.2${ARCH} >/dev/null 2>&1 || printf '%s\n' "FROM payramapp/payram:${NEW}${ARCH}" 'ENTRYPOINT ["sh", "-c", "echo broken build; exit 3"]' | $REAL_DOCKER build -q -t $IMAGE_REPO:99.0.2${ARCH} - >/dev/null
}

cli() { ( cd "$E" && updater_env "$BIN" "$@" ); }

scenario_db_only_restore() {
  local backup; backup=$(ls -t "$E"/backups/payram-backup-*-${OLD}-to-${NEW}*.dump 2>/dev/null | head -1)
  [ -n "$backup" ] || { fail "no pre-upgrade backup to restore"; return; }
  sql "insert into e2e_marker values (99);" >/dev/null
  log "Database-only restore of $(basename "$backup") into the running $NEW"
  cli backup restore --file "$backup" --mode db-only --yes > "$E/restore.log" 2>&1 && pass "restore command succeeded" || { fail "restore failed: $(tail -5 "$E/restore.log")"; return; }
  [ -z "$(sql 'select id from e2e_marker where id = 99')" ] && pass "row written after the backup is gone (the restore really restored)" || fail "marker 99 still there"
  wait_payram_healthy 600 && pass "PayRam healthy after the restore" || fail "PayRam not healthy after restore"
  expect_payram ${NEW}${ARCH}
  ls "$E"/backups/*pre-restore-safety* >/dev/null 2>&1 && pass "safety backup of the replaced database exists" || fail "no safety backup"
}

scenario_full_recovery() {
  local backup; backup=$(ls -t "$E"/backups/payram-backup-*-${OLD}-to-${NEW}*.dump 2>/dev/null | head -1)
  [ -n "$backup" ] || { fail "no pre-upgrade backup to restore"; return; }
  sql "insert into e2e_marker values (77);" >/dev/null
  log "Full recovery to $OLD with $(basename "$backup")"
  cli backup restore --file "$backup" --mode full --yes > "$E/restore.log" 2>&1 && pass "full recovery command succeeded" || { fail "full recovery failed: $(tail -8 "$E/restore.log")"; return; }
  wait_payram_healthy 600 && pass "PayRam healthy after full recovery" || fail "PayRam not healthy"
  expect_payram ${OLD}${ARCH}
  [ -z "$(sql 'select id from e2e_marker where id = 77')" ] && pass "database is the pre-update backup" || fail "marker 77 still there"
  echo "  migrations now: $(sql 'select count(*) from migrations')"
  expect_container $NAME-previous no
}

# A release that keeps its keys in files (v3.14 and later). Needs
# E2E_KEYS_VERSION. A backup is two files, the keys one next to the dump and
# mode 600; restoring puts both back; an update to E2E_KEYS_NEXT starts a
# container that has no AES_KEY in its environment; going back below v3.14
# first asks the running container to prepare (prepare-rollback).
scenario_keys_in_file() {
  [ -n "$KEYS_VERSION" ] || { log "skipped: set E2E_KEYS_VERSION to a v3.14+ release"; return; }
  ensure_keys_images
  fresh_payram ${KEYS_VERSION}${ARCH} default file || return
  local keys=/root/payram/keys
  $REAL_DOCKER exec $NAME test -f $keys/.install-key-in-file && pass "the install key is in a file (marker present)" || { fail "no $keys/.install-key-in-file marker"; return; }
  $REAL_DOCKER exec $NAME cat $keys/install.key > "$E/install-key.seen" 2>/dev/null
  $REAL_DOCKER inspect -f '{{range .Config.Env}}{{println .}}{{end}}' $NAME | grep -q '^AES_KEY=' \
    && fail "the container still has AES_KEY in its environment" || pass "no AES_KEY in the container's environment"

  rm -f "$E"/backups/*
  cli backup create > "$E/backup-create.log" 2>&1 && pass "backup create succeeded" || { fail "backup create failed: $(tail -5 "$E/backup-create.log")"; return; }
  local dump keysfile
  dump=$(ls -t "$E"/backups/*.dump 2>/dev/null | head -1)
  keysfile="${dump%.dump}.keys.tar"
  [ -f "$keysfile" ] && pass "the keys are backed up as their own file next to the dump" || { fail "no keys archive next to $dump"; return; }
  [ "$(python3 -c 'import os,sys; print(oct(os.stat(sys.argv[1]).st_mode & 0o777)[2:])' "$keysfile")" = 600 ] \
    && pass "keys archive mode 600" || fail "keys archive mode"
  grep -q -F -f "$E/install-key.seen" "$dump" && fail "the install key is inside the database dump" || pass "the dump does not hold the install key"
  tar -tf "$keysfile" | grep -q 'install.key' && pass "keys archive holds install.key" || fail "install.key missing from the archive"
  grep -qi 'keys archive\|keys' "$E/backup-create.log" && pass "backup create names the keys archive and warns about it" || fail "no keys archive line in the output"

  sql "create table if not exists e2e_marker(id int); insert into e2e_marker values (31);" >/dev/null
  $REAL_DOCKER exec $NAME rm -f $keys/install.key
  cli backup restore --file "$dump" --mode db-only --yes > "$E/restore.log" 2>&1 && pass "restore succeeded" || { fail "restore failed: $(tail -5 "$E/restore.log")"; return; }
  $REAL_DOCKER exec $NAME cat $keys/install.key 2>/dev/null | cmp -s - "$E/install-key.seen" \
    && pass "restore put the keys back" || fail "keys not restored"
  wait_payram_healthy 600 && pass "PayRam healthy after the restore" || fail "PayRam not healthy after restore"

  [ -n "$KEYS_NEXT" ] || return
  sed -i.bak "s#\"latest\":\"[^\"]*\"#\"latest\":\"$KEYS_NEXT\"#; s#\"releases\":\[#\"releases\":[\"$KEYS_NEXT\",\"$KEYS_VERSION\",#" "$E/policy.json"
  HC=600 start_updater
  run_update "$KEYS_NEXT"
  wait_job_done 1500
  expect_job READY
  expect_payram ${KEYS_NEXT}${ARCH}
  $REAL_DOCKER inspect -f '{{range .Config.Env}}{{println .}}{{end}}' $NAME | grep -q '^AES_KEY=' \
    && fail "the new container got AES_KEY in its environment" || pass "the new container starts without AES_KEY in its environment"
  $REAL_DOCKER exec $NAME cat $keys/install.key 2>/dev/null | cmp -s - "$E/install-key.seen" \
    && pass "the install key is unchanged" || fail "the install key changed"
}

ensure_keys_images() {
  for v in "$KEYS_VERSION" "$KEYS_NEXT"; do
    [ -n "$v" ] || continue
    $REAL_DOCKER image inspect "payramapp/payram:${v}${ARCH}" >/dev/null 2>&1 || $REAL_DOCKER pull -q "payramapp/payram:${v}${ARCH}" >/dev/null
    $REAL_DOCKER image inspect $IMAGE_REPO:${v}${ARCH} >/dev/null 2>&1 || $REAL_DOCKER tag payramapp/payram:${v}${ARCH} $IMAGE_REPO:${v}${ARCH}
  done
}

# auto_policy SEQUENCE LATEST MARK: a signed policy whose newest release is
# LATEST, with every release after $OLD marked MARK, and an optional breakpoint.
auto_policy() { # SEQUENCE LATEST MARK [BREAKPOINT]
  python3 - "$E/policy.json" "$1" "$2" "$3" "$OLD" "$NEW" "${4:-}" <<'PY'
import json,sys
path,sequence,latest,mark,old,new,breakpoint=sys.argv[1:]
info={v:{"auto_update":mark,"manual_reason":"Read this first.","summary":"What is new in "+v+"."} for v in (new,latest)}
json.dump({"schema_version":1,"sequence":int(sequence),"latest":latest,"updater_api_init_version":"1.9.6","arch_support":{"arm64":"1.9.1"},
  "breakpoints":[{"version":breakpoint,"reason":"test"}] if breakpoint else [],"releases":list(dict.fromkeys([latest,new,old])),"release_info":info},open(path,"w"))
PY
  { printf 'payram-update-policy v1\n'; cat "$E/policy.json"; } > "$E/policy.message"
  openssl pkeyutl -sign -inkey "$E/policy-key.pem" -rawin -in "$E/policy.message" -out "$E/policy.signature"
  openssl base64 -A -in "$E/policy.signature" > "$E/policy.json.sig"
}

auto_status() { curl -s -m 60 "http://127.0.0.1:$UPORT/auto-update"; }

expect_auto() { # STATUS [TARGET]
  local answer; answer=$(auto_status)
  [ "$(field status <<<"$answer")" = "$1" ] && [ "$(field target <<<"$answer")" = "${2:-}" ] \
    && pass "automatic updates: $1 ${2:-}" || fail "automatic updates: $answer, want $1 ${2:-}"
}

# two_days_pass moves what the updater remembers back: the wait is over.
two_days_pass() {
  python3 - "$E/state" <<'PY'
import datetime,json,os,sys
def back(path,key):
    if not os.path.exists(path): return
    d=json.load(open(path)); at=datetime.datetime.fromisoformat(d[key][:19])-datetime.timedelta(days=2)
    d[key]=at.strftime("%Y-%m-%dT%H:%M:%SZ"); json.dump(d,open(path,"w"))
back(sys.argv[1]+"/auto-update-state.json","allowedSince")
PY
}

# From $OLD to $NEW with nobody clicking: it waits, a restart does not hurry
# it, a manual mark or an unsigned policy stops it, and then it installs once.
scenario_automatic_update() {
  fresh_payram ${OLD}${ARCH} setup || return
  auto_policy 1 "$NEW" allowed
  HC=600 start_updater
  expect_auto off
  local answer; answer=$(cli auto-update on)
  grep -q "Automatic updates: on" <<<"$answer" && pass "payram-updater auto-update on" || fail "auto-update on: $answer"
  expect_auto waiting "$NEW"
  local id; id=$($REAL_DOCKER inspect -f '{{.Id}}' $NAME)

  stop_updater; two_days_pass; auto_policy 2 "$NEW" manual
  HC=600 start_updater; sleep 5
  expect_auto manual_required "$NEW"
  stop_updater; auto_policy 3 "$NEW" allowed; echo >> "$E/policy.json"
  HC=600 start_updater; sleep 5
  expect_auto untrusted_policy
  stop_updater; auto_policy 1 "$NEW" allowed
  HC=600 start_updater; sleep 5
  expect_auto untrusted_policy
  stop_updater; auto_policy 4 "$NEW" allowed
  HC=600 start_updater; sleep 5
  expect_auto waiting "$NEW"
  [ "$($REAL_DOCKER inspect -f '{{.Id}}' $NAME)" = "$id" ] && pass "PayRam's container was not touched so far" || fail "container changed"

  # The installer was cut off while it moved the data back.
  mkdir -p "$E/host/.payraminfo"; echo /backup > "$E/host/.payraminfo/.putting-data-back"
  stop_updater; two_days_pass
  HC=600 start_updater; sleep 5
  expect_auto check_failed
  [ "$($REAL_DOCKER inspect -f '{{.Id}}' $NAME)" = "$id" ] && pass "nothing starts while the data is being put back" || fail "container changed"
  rm "$E/host/.payraminfo/.putting-data-back"

  stop_updater; two_days_pass
  HC=600 start_updater
  wait_job_state READY 5 || wait_job_done 1500
  status > "$E/last-status.json"
  expect_job READY
  expect_payram ${NEW}${ARCH}
  local last; last=$(curl -s "http://127.0.0.1:$UPORT/history?type=upgrade&limit=1" | python3 -c 'import json,sys; e=json.load(sys.stdin)["events"][0]; print(e["status"],e["data"].get("source"),e["data"].get("fromVersion"),e["data"].get("resolvedTarget"))')
  [ "$last" = "succeeded automatic $OLD $NEW" ] && pass "history: $last" || fail "history: $last"
  expect_auto up_to_date
  curl -s "http://127.0.0.1:$UPORT/releases" | grep -q "What is new in $NEW." && pass "release notes are served" || fail "no release notes"
}

# A release that never answers: switched back, and left alone after that.
scenario_automatic_update_switches_back() {
  fresh_payram ${OLD}${ARCH} || return
  auto_policy 1 99.0.1 allowed
  HC=120 start_updater
  cli auto-update on >/dev/null
  stop_updater; two_days_pass
  HC=120 start_updater
  wait_job_done 1500
  expect_job FAILED UPGRADE_ROLLED_BACK_RESTORED HEALTHCHECK_FAILED
  expect_payram ${OLD}${ARCH}
  expect_auto paused 99.0.1
  local job; job=$(status | field jobId)
  stop_updater; two_days_pass
  HC=120 start_updater; sleep 8
  [ "$(status | field jobId)" = "$job" ] && pass "not tried again after a restart" || fail "started again: $(status)"
  expect_auto paused 99.0.1
}

# Through a stepping stone ($NEW) to a version that cannot be downloaded.
# From the button both steps are one job: PayRam stays on the stepping stone,
# unharmed, and that is what the update says. By itself it goes one step at a
# time, with a backup before each.
scenario_second_download_fails() {
  fresh_payram ${OLD}${ARCH} || return
  auto_policy 1 99.0.9 allowed 99.0.9
  HC=600 start_updater
  run_update latest
  wait_job_done 1500
  expect_job FAILED DOCKER_PULL_FAILED
  expect_payram ${NEW}${ARCH}
}

scenario_automatic_update_one_step_at_a_time() {
  fresh_payram ${OLD}${ARCH} || return
  auto_policy 1 99.0.9 allowed 99.0.9
  HC=600 start_updater
  cli auto-update on >/dev/null
  stop_updater; two_days_pass
  HC=600 start_updater
  wait_job_done 1500
  expect_job READY
  expect_payram ${NEW}${ARCH}
  local first; first=$(status | field jobId)
  HC=600 start_updater   # the next hourly check
  for _ in $(seq 1 60); do [ "$(status | field jobId)" != "$first" ] && break; sleep 1; done
  wait_job_done 300
  expect_job FAILED DOCKER_PULL_FAILED
  expect_payram ${NEW}${ARCH}
  expect_auto retry_scheduled 99.0.9
}

write_config
ensure_test_images
[ $# -eq 0 ] && set -- rollback_after_migrations container_exits power_cut_after_restore exits_after_migrating pull_fails concurrent_click manual_mode_token backup_fails \
  happy_upgrade db_only_restore killed_mid_update sigterm_mid_update start_fails full_recovery \
  interrupted_old_updater_job setup_script_install https_only_install auto_remove_refused \
  money_moved_not_restored sweep_is_restored keys_in_file automatic_update automatic_update_switches_back \
  second_download_fails automatic_update_one_step_at_a_time
for s in "$@"; do
  ensure_test_images
  write_config
  log "=== $s ==="
  "scenario_$s"
done
stop_updater
check_no_secrets_on_command_lines
log "Done: $FAILURES failure(s)"
exit $FAILURES
