#!/usr/bin/env bash
# This updater on this very machine: systemd, the released PayRam, installer
# and updater, real downloads. For a throw-away server only.
set -uo pipefail
cd "$(dirname "$0")/../.."
export TERM=xterm
failed=0; api=http://127.0.0.1:2567; state=/var/lib/payram-updater; policy=/tmp/built/policy.json
step() { echo "--- $1"; }
check() { local what="$1"; shift; if "$@" >/dev/null 2>&1; then echo "ok   $what"; else echo "FAIL $what"; failed=1; fi; }
healthy() { for _ in $(seq "${1:-150}"); do curl -kfsS -m 5 http://127.0.0.1/api/v1/health 2>/dev/null | grep -q '"status":"ok"' && return 0; sleep 1; done; return 1; }
updater_up() { for _ in $(seq 60); do curl -fsS -m 3 $api/health 2>/dev/null | grep -q ok && return 0; sleep 1; done; return 1; }
version_is() { [ "$(curl -s http://127.0.0.1/api/v1/version)" = "{\"version\":\"$1\"}" ]; }
query() { docker exec -u postgres payram psql -d payram -Atc "$1" 2>/dev/null || docker exec -e PGPASSWORD=payram123 payram psql -h 127.0.0.1 -U payram -d payram -Atc "$1"; }
job() { curl -s $api/upgrade/status | python3 -c 'import json,sys; print(json.load(sys.stdin).get(sys.argv[1]) or "")' "$1"; }
wait_job() { for _ in $(seq "${1:-90}"); do case "$(job state)" in READY|FAILED) return 0 ;; esac; sleep 5; done; return 1; }
wait_verifying() { for _ in $(seq 180); do case "$(job state)" in VERIFYING) sleep 15; return 0 ;; FAILED|READY) job message; return 1 ;; esac; sleep 1; done; return 1; }
update_to() { curl -s -m 30 -X POST $api/upgrade/run -H 'Content-Type: application/json' -d "{\"requestedTarget\":\"$1\"}" >/dev/null; sleep 2; }
one_payram() { [ "$(docker ps --filter publish=80 --format '{{.Names}}')" = payram ]; }
# as_before VERSION: PayRam runs that version, alone, with its data.
as_before() { check "PayRam is healthy" healthy; check "on $1" version_is "$1"; check "with its data" test "$(query 'select id from marker')" = 42
  check "nothing else runs in its place" one_payram; check "it starts again by itself" test "$(docker inspect -f '{{.HostConfig.RestartPolicy.Name}}' payram)" != no; }
ended() { echo "     $(job state) $(job failureCode) $(job causeCode)"; [ "$(job failureCode)" = "$1" ] || { job message; journalctl -u payram-updater -n 25 --no-pager -o cat; }; check "the update ended with ${1:-success}" test "$(job failureCode)" = "$1"; }
install_updater() { PAYRAM_UPDATER_VERSION=$1 PAYRAM_UPDATER_DOWNLOAD_URL=file:///tmp/built/updater-$1 PAYRAM_UPDATER_SHA256="$(sha256sum /tmp/built/updater-$1 | cut -d' ' -f1)" FORCE_REINSTALL=true INIT_FLAGS=--no-autoupdate bash setup_payram_updater.sh > updater.log 2>&1 || { tail -20 updater.log; return 1; }; }
sign_policy() { # SEQUENCE LATEST
  python3 - "$1" "$2" > $policy <<'PY'
import json,sys
latest=sys.argv[2]
print(json.dumps({"schema_version":1,"sequence":int(sys.argv[1]),"latest":latest,"updater_api_init_version":"1.9.6","arch_support":{"arm64":"1.9.1"},"breakpoints":[],
 "releases":list(dict.fromkeys([latest,"99.0.2","99.0.1","3.14.0","3.13.0"])),"release_info":{latest:{"auto_update":"allowed","summary":"x"}}}))
PY
  { printf 'payram-update-policy v1\n'; cat $policy; } > /tmp/built/message
  openssl pkeyutl -sign -inkey /tmp/built/policy-key.pem -rawin -in /tmp/built/message -out /tmp/built/signature && openssl base64 -A -in /tmp/built/signature > $policy.sig
}
set_env() { sed -i "/^$1=/d" /etc/payram/updater.env; echo "$1=$2" >> /etc/payram/updater.env; }

step "a merchant's server: PayRam 3.13.0 with today's installer and updater ($(uname -m), $(. /etc/os-release; echo "$PRETTY_NAME"))"
bash scripts-main/setup_payram.sh --mainnet --unattended --tag=3.13.0 </dev/null > install.log 2>&1 || tail -25 install.log
check "PayRam is healthy" healthy
check "the released updater runs" systemctl is-active --quiet payram-updater
echo "     $(payram-updater version 2>/dev/null | head -1)"
query "create table marker(id int)" >/dev/null; query "insert into marker values (42)" >/dev/null

step "this updater installed over it, as released today (no policy key), where the old automatic updates were on"
python3 - $state/updater-config.json <<'PY'
import json,sys
d=json.load(open(sys.argv[1])); d["autoUpdateEnabled"]=True; d["autoUpdateIntervalHours"]=24; json.dump(d,open(sys.argv[1],"w"))
PY
check "it installs" install_updater v8.0.0
check "the service answers" updater_up
check "it is this build" bash -c "payram-updater version | grep -q v8.0.0"
sleep 90
check "still switched on" bash -c "payram-updater auto-update status | grep -q 'updates: on'"
check "and waiting for a signed policy" bash -c "payram-updater auto-update status | grep -q untrusted_policy"
as_before 3.13.0

step "an update nobody started, from a signed policy, downloaded from Docker Hub"
check "the build with a key installs" install_updater v8.0.1
sign_policy 1 3.14.0; set_env POLICY_URL $policy; systemctl restart payram-updater; updater_up
check "it waits first" bash -c "sleep 5; payram-updater auto-update status | grep -q 'Status: *waiting'"
payram-updater auto-update status | sed 's/^/     /'
systemctl stop payram-updater
python3 - $state/auto-update-state.json <<'PY'
import datetime,json,sys
d=json.load(open(sys.argv[1])); d["allowedSince"]=(datetime.datetime.fromisoformat(d["allowedSince"][:19])-datetime.timedelta(days=2)).strftime("%Y-%m-%dT%H:%M:%SZ"); json.dump(d,open(sys.argv[1],"w"))
PY
systemctl start payram-updater; updater_up; for _ in $(seq 120); do [ -n "$(job jobId)" ] && break; sleep 1; done; wait_job
ended ""
as_before 3.14.0
check "the history says it was automatic" bash -c "curl -s '$api/history?type=upgrade' | grep -q '\"source\":\"automatic\"'"

step "broken releases, from a registry of this server"
docker inspect -f '{{.Config.Image}}' payram > /tmp/built/good-image
docker run -d --name registry --restart always -p 127.0.0.1:5000:5000 registry:2 >/dev/null; sleep 3
printf '%s\n' "FROM payramapp/payram:3.14.0" 'RUN sed -i "s#location /api/v1/ {#location /api/v1-disabled/ {#" /etc/nginx/payram-locations.conf' | docker build -q -t localhost:5000/payram:99.0.1 - >/dev/null
docker push -q localhost:5000/payram:99.0.1 >/dev/null; docker rmi localhost:5000/payram:99.0.1 >/dev/null
sign_policy 2 99.0.1; payram-updater auto-update off >/dev/null; set_env IMAGE_REPO_OVERRIDE localhost:5000/payram; set_env TARGET_CONTAINER_NAME payram; set_env HEALTH_CHECK_TIMEOUT_SECONDS 90; systemctl restart payram-updater; updater_up
update_to 99.0.1; wait_job; ended UPGRADE_ROLLED_BACK
as_before 3.14.0

step "the updater is killed in the middle: systemd starts it, and it puts PayRam back"
update_to 99.0.1; check "it was checking the new version" wait_verifying
systemctl kill -s KILL payram-updater; sleep 15; check "systemd started it again" updater_up; wait_job; ended UPGRADE_ROLLED_BACK
as_before 3.14.0

step "the updater is stopped in the middle (a server shutting down)"
update_to 99.0.1; check "it was checking the new version" wait_verifying; systemctl stop payram-updater; systemctl start payram-updater; updater_up; wait_job; ended UPGRADE_ROLLED_BACK
as_before 3.14.0

step "Docker restarts in the middle"
update_to 99.0.1; check "it was checking the new version" wait_verifying; systemctl restart docker; sleep 5; wait_job; ended UPGRADE_ROLLED_BACK
as_before 3.14.0

step "Docker is away for a minute in the middle"
sleep 10; update_to 99.0.1; check "it was checking the new version" wait_verifying; systemctl stop docker.socket docker; sleep 60; systemctl start docker; wait_job; ended UPGRADE_ROLLED_BACK; job message | cut -c1-500 | sed "s/^/     /"
as_before 3.14.0

# docker_away_at TEXT TARGET: Docker goes away for a minute once the update says TEXT.
docker_away_at() {
  sleep 10; update_to "$2"; check "it was checking the new version" wait_verifying
  local seen=no; for _ in $(seq 1500); do case "$(job message)" in *"$1"*) seen=yes; break ;; esac; sleep 0.1; done
  systemctl stop docker.socket docker; check "Docker went away at \"$1\"" test "$seen" = yes
  sleep 60; systemctl start docker; wait_job 180
}
step "Docker is away while the updater looks at the database"
docker_away_at "Checking whether the new version" 99.0.1; ended UPGRADE_ROLLED_BACK
as_before 3.14.0

step "Docker is away while the old version is switched back"
docker_away_at "Putting PayRam" 99.0.1; ended UPGRADE_ROLLED_BACK
as_before 3.14.0

step "Docker is away right after the old version was started again"
sleep 10; update_to 99.0.1; check "it was checking the new version" wait_verifying
seen=no; for _ in $(seq 1500); do [ "$(docker inspect -f '{{.Config.Image}} {{.State.Running}}' payram 2>/dev/null)" = "$(cat /tmp/built/good-image) true" ] && { seen=yes; break; }; sleep 0.1; done
systemctl stop docker.socket docker; check "the old version had just started" test "$seen" = yes
sleep 60; systemctl start docker; wait_job 180; ended UPGRADE_ROLLED_BACK
as_before 3.14.0

step "Docker is away, and the backup has to be restored"
mkdir -p /tmp/built/changed
cat > /tmp/built/changed/start.sh <<'SH'
#!/bin/sh
(sleep 25; echo 'create table changed(id int)' | su postgres -c 'psql -d payram') &
exec /startup.sh
SH
printf '%s\n' 'FROM localhost:5000/payram:99.0.1' 'COPY --chmod=0755 start.sh /start.sh' 'ENTRYPOINT ["/start.sh"]' > /tmp/built/changed/Dockerfile
docker build -q -t localhost:5000/payram:99.0.2 /tmp/built/changed >/dev/null && docker push -q localhost:5000/payram:99.0.2 >/dev/null
sign_policy 3 99.0.2
docker_away_at "Checking whether the new version" 99.0.2; ended UPGRADE_ROLLED_BACK_RESTORED
as_before 3.14.0; check "the new version's change is gone" test "$(query "select count(*) from information_schema.tables where table_name='changed'")" = 0

step "today's installer updates PayRam on a server with this updater"
sed -i '/^IMAGE_REPO_OVERRIDE=/d; /^TARGET_CONTAINER_NAME=/d' /etc/payram/updater.env; systemctl restart payram-updater; updater_up
bash scripts-main/setup_payram.sh --update --yes --tag=3.14.0 </dev/null > update.log 2>&1; code=$?
check "it succeeds" test "$code" = 0; [ "$code" = 0 ] || tail -25 update.log
as_before 3.14.0
check "an updater still runs" updater_up; echo "     $(payram-updater version 2>/dev/null | head -1)"

step "the next installer on a new server, before the new updater is released"
printf 'DELETE\n' | bash scripts-main/setup_payram.sh --reset > reset.log 2>&1
PAYRAM_AUTO_UPDATE=yes bash scripts-next/setup_payram.sh --mainnet --unattended --tag=3.14.0 </dev/null > next.log 2>&1; code=$?
check "it succeeds" test "$code" = 0; [ "$code" = 0 ] || tail -25 next.log
check "PayRam is healthy" healthy; grep -i "automatic updates" next.log | sed 's/\x1b\[[0-9;]*m//g; s/^/     /'
check "it does not say they are on" bash -c "! grep -q '✅ Automatic updates are on' next.log"
exit "$failed"
