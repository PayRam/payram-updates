# PayRam Updater

Manages PayRam runtime upgrades with automated rollback and recovery capabilities.

## Quick Start

Install the updater, or upgrade an existing one, with one command:

```bash
curl -fsSL https://raw.githubusercontent.com/PayRam/payram-updates/main/setup_payram_updater.sh | sudo bash
```

Verify the service is running:

```bash
sudo systemctl status payram-updater
payram-updater version
payram-updater status
```

### Upgrading the updater

From v0.4.0, the updater can install its newest release itself: the **Update** button on the dashboard's updater warning, or

```bash
sudo payram-updater self-update          # install the newest release and wait for it
payram-updater self-update --check       # only show the installed and the newest release
```

It installs the release the update policy names (`updater_latest`), and only when that release is signed with PayRam's release key (see [Signed releases](#signed-releases)). It runs that release's own `setup_payram_updater.sh`, pinned to the release's tag and binary checksum, so everything below applies to it too. It is refused while a PayRam update runs, and no PayRam update starts while it runs.

Or run the install command again. It is safe to re-run at any time:

- **Your settings are kept.** Settings already in `/etc/payram/updater.env` are never changed or removed. Settings the file does not have yet are added with their defaults, after a copy of the file is saved to `/etc/payram/installer-backups/`. If you pass a value (for example `UPDATER_PORT=3000`) that the file already sets differently, the installer says so and keeps the file's value; edit the file to change it.
- **The service definition is refreshed.** `/etc/systemd/system/payram-updater.service` is rewritten on every run (the old one is saved to `/etc/payram/installer-backups/` when it differs). Put local changes in a drop-in instead: `sudo systemctl edit payram-updater`.
- **A running PayRam update is never interrupted.** Before it restarts anything, the installer checks the updater's status. If an update is in progress it waits for it to finish (checking every 10 seconds, up to 30 minutes). If it is still running after that, the installer stops without changing anything.
- **The new binary has to prove itself.** It is checksum-verified and run once on your server before it replaces the current one, which is kept as `/usr/local/bin/payram-updater.previous`. After the restart the updater must answer on `http://127.0.0.1:2567/health` within 60 seconds. If it does not, the previous binary is put back and restarted, and the installer exits with an error saying so.

### Installer options

Pass options to `bash` (through `sudo`), not to `curl`. A variable placed before `curl` only reaches `curl`:

```bash
curl -fsSL https://raw.githubusercontent.com/PayRam/payram-updates/main/setup_payram_updater.sh | sudo PAYRAM_UPDATER_VERSION=v1.2.3 bash
```

| Option | Default | What it does |
|--------|---------|--------------|
| `PAYRAM_UPDATER_VERSION` | latest release | Install this release tag |
| `PAYRAM_UPDATER_SHA256` | the release's `.sha256` file | Expected SHA-256 of the binary, given out of band |
| `ENABLE_SERVICE` | `true` | `false` installs without enabling or restarting the service |
| `FORCE_REINSTALL` | `false` | Skip the prompts (the env file is still kept and merged, never regenerated) |
| `ALLOW_DOWNGRADE` | `false` | Install a release older than the installed one (refused otherwise, as is a binary whose `version` is not the requested tag) |
| `QUIET` | `false` | No progress output (errors are still printed) |
| `UPDATER_PORT`, `POLICY_URL`, `RUNTIME_MANIFEST_URL`, `EXECUTION_MODE`, ... | see [Configuration](#configuration) | Written to a new env file, or added when the file does not have them |

### Pinning a version and its checksum

The installer always checks the downloaded binary against a SHA-256 checksum and refuses to install it if the checksum is missing or does not match. Every release publishes a `SHA256SUMS` file with the checksums of all binaries, plus a `<binary>.sha256` file next to each binary.

To pin everything, take the installer script from the same tag and give the checksum you got separately (for example from that release's `SHA256SUMS`):

```bash
curl -fsSL https://raw.githubusercontent.com/PayRam/payram-updates/<tag>/setup_payram_updater.sh \
  | sudo PAYRAM_UPDATER_VERSION=<tag> PAYRAM_UPDATER_SHA256=<sha256 of payram-updater-linux-amd64> bash
```

Use the binary name for your server: `payram-updater-linux-amd64`, `payram-updater-linux-arm64`, `payram-updater-darwin-amd64` or `payram-updater-darwin-arm64`. Release binaries are statically linked, so they do not depend on your distribution's glibc. Tags published before this installer contain the older script, which does not have the safety checks above.

## What It Does

The PayRam Updater is a background service that:
- Manages PayRam container upgrades safely
- Creates automatic database backups before upgrades
- Provides health monitoring and recovery tools
- Prevents problematic upgrades through policy enforcement
- Maintains upgrade history and logs

## Basic Commands

### Check upgrade status
```bash
payram-updater status
```

### Check which version is installed
```bash
payram-updater version
```

### Check service health
```bash
curl http://127.0.0.1:2567/health
```

Returns:
```json
{"status":"ok","version":"v0.4.0"}
```
(Updaters before v0.4.0 return no `version`.)

### View upgrade logs
```bash
payram-updater logs
```

### Follow logs in real-time
```bash
payram-updater logs -f
```

### Restart the service
```bash
payram-updater restart
```

Restarts the `payram-updater` systemd service. Use this when:
- The service started before Docker (container not discovered)
- Configuration changes require a reload
- Service needs to re-scan for containers

Requires `sudo` access and systemd.

## Performing Upgrades

Manual mode (the default for these commands) needs root: run them with `sudo`.

### Validate an upgrade (dry-run)
```bash
sudo payram-updater dry-run --to latest
```

### Execute an upgrade

Upgrade to the latest version (manual mode):
```bash
sudo payram-updater run --to latest
```

Dashboard-controlled upgrade:
```bash
sudo payram-updater run --mode dashboard --to latest
```

You'll see a confirmation prompt before the upgrade starts:
```
╔══════════════════════════════════════════════════════════════╗
║                     UPGRADE SUMMARY                          ║
╠══════════════════════════════════════════════════════════════╣
║  Mode:             DASHBOARD                                 ║
║  Requested Target: latest                                    ║
║  Image:            payramapp/payram                          ║
║  Container:        payram                                    ║
╠══════════════════════════════════════════════════════════════╣
║  ⚠️  This will stop and replace the container.               ║
║     Brief downtime expected.                                 ║
╚══════════════════════════════════════════════════════════════╝

Proceed? (y/N):
```

On a terminal, `payram-updater run` then follows the update until it ends
(Ctrl+C stops following; the update goes on). If the new version fails after
migrating the database and the backup can be restored safely, it asks before
restoring:

```
PayRam 3.10.0 failed its checks (...) after it had changed the database (...).
To switch back to 3.9.0, the updater restores the backup taken at 2026-10-26 10:15:00 UTC first. ...
Restore the backup and switch back? [Y/n] (without an answer by 10:28:04 the backup is restored):
```

Enter (or no answer within 3 minutes) restores and switches back; `n` leaves
both versions stopped and prints the recovery steps.

### Skip confirmation (for automation)
```bash
sudo payram-updater run --to 1.7.8 --yes
```

With `--yes`, or without a terminal, the command returns once the update has
started, and nothing is asked: a failed update restores the backup when that
is safe, as dashboard updates do.

### Upgrade to a specific version
```bash
sudo payram-updater run --to 1.7.8
```

## Automatic Updates

Off unless you turn them on (in the PayRam dashboard, during a new install, or here):

```bash
sudo payram-updater auto-update on      # or off
payram-updater auto-update status
```

When they are on, a new PayRam release installs by itself 24 to 30 hours after this server first sees it (sooner when PayRam marks it as urgent: at least an hour). The update is the same as one you start in the dashboard: backup, switch, health check, and back to the previous version if the new one does not start.

It does not install, and says why, when:

| Status | Meaning |
|---|---|
| `waiting` | the release installs at the time shown |
| `manual_required` | PayRam marked this release, or one before it, as one you install yourself |
| `retry_scheduled` | the last try failed before anything changed (a download, disk space, the backup, Docker, or the updater was restarted before the switch); it is tried once more a day later |
| `paused` | the new version was switched back, or you went back from it, or a failure needs you; the next release starts fresh (after a failure that needs you: once an update you start succeeds), and the dashboard's button always works |
| `untrusted_policy` | the update policy is not signed by PayRam, or is older than one already seen |
| `check_failed` | the policy could not be read, PayRam is not answering, the last update stopped before it finished, or the update could not be prepared |

The checks run every hour, at the time a waiting release was promised for, and when an update ended. `internal/autoupdate/decide.go` is the one place that decides.

## Upgrade Modes

**Manual Mode** (default)
- Allows upgrades to any version
- Bypasses policy breakpoints
- Can use "latest" to get newest version from policy
- For operator-initiated upgrades
- Use when you need to override policy restrictions
- Only root's `payram-updater` command can use it (the updater checks a token
  in its state directory that only root can read), so run it with `sudo`; no
  other program on the server and not the PayRam container can ask for it

**Dashboard Mode** (recommended for automated upgrades)
- Uses policy-controlled version selection
- Blocks upgrades that require manual intervention
- Resolves "latest" from the upgrade policy
- Safer for automated systems
- Enable with `--mode dashboard`

## Recovery & Troubleshooting

Whatever fails, the updater's aim is that PayRam ends up running on a
database its version understands, and that no payout can be sent twice. The
new version is started next to the running one; if it fails its checks, the
updater first looks at what the new version did to the database:

- it did not change the database's structure (no migration), or never
  started: PayRam is switched back to the previous version, and every payment
  recorded during the update is kept;
- it migrated the database and did nothing a restore would forget since the backup
  (no payout requested, signed or sent, no Bitcoin sweep started, no gas sent,
  no deposit wallet deployed, no payment address handed out; other sweeps go
  to your own wallet and are found again on the blockchain): the backup is
  restored, then PayRam is switched back. What PayRam recorded while the
  failed version ran is removed; PayRam re-reads the blockchain from the
  backup's point, so deposits made meanwhile are found again (their webhooks
  are sent again). An update started with `payram-updater run` on a terminal
  asks first (default yes; "no" leaves both versions stopped); dashboard and
  automatic updates restore on their own, since no one can be asked while
  PayRam is down;
- it migrated the database and moved money, or the database could not be
  read: nothing is restored and PayRam is not switched back (restoring could
  send a payout twice, and the previous version cannot run on the migrated
  database). PayRam stays on the new version; contact PayRam support.

Before anything else after a failed update, check whether PayRam answers:

```bash
curl -sk https://127.0.0.1/api/v1/health   # HTTPS installs
curl -s http://127.0.0.1/api/v1/health     # HTTP-only installs
```

A reply containing `"status":"ok"` means PayRam is running: nothing needs
restoring.

### Diagnose system health
```bash
payram-updater inspect
```

This shows:
- Current system state (OK, DEGRADED, or BROKEN)
- Detected issues and their severity
- Recovery recommendations
- Whether the next update has enough free disk space (`checks.disk`)

The `disk` check uses the same numbers as the check that stops an update: 1.5
times the database (at least 1 GB, or 2 GB when its size cannot be read) in the
backup folder, 4 GB in `/var/lib/docker` and 0.5 GB on `/`. File systems with the same total and
the same free space (volumes of one pool) count as one disk.

| Status | Meaning |
|--------|---------|
| `OK` | There is enough room. |
| `WARNING` | An update can start, but the folders that share a disk need more together than is free there, or less than 25% above the need is free, or the size of the database could not be read, so the need is a guess. |
| `FAILED` | An update would stop with `DISK_SPACE_LOW` before changing anything. |

```json
"disk": {
  "status": "FAILED",
  "message": "The next update will not start, there is not enough free disk space: ...",
  "details": {"path": "/var/lib/payram/backups", "freeGB": 1.2, "needGB": 3}
}
```

`details` is about the tightest folder. `needGB` is what that folder needs alone
when the check `FAILED`, otherwise what all the folders on its disk need
together. The check is about the next update, not about PayRam: it never changes
`overallState` and adds no issue or recovery advice (only "No action required" is
not said while it asks for room). It is left out when a folder
cannot be read or does not answer in time, and has no `details` when the backup
folder does not exist. To make room, see
[Freeing disk space safely](#freeing-disk-space-safely).

### Check what needs recovering
```bash
payram-updater recover
```

Reads the last update and tells you what, if anything, to do. It only reads:
it never stops, removes or restarts a container. When PayRam was not changed
or was already put back, it confirms PayRam's container is running and says
so; when a person has to look, it prints the recovery steps.

### View recovery guidance
```bash
curl http://127.0.0.1:2567/upgrade/playbook
```

Shows detailed recovery steps for the current failure. Every playbook starts
with read-only checks. Restoring a backup is only ever offered as the last
step, to do only if PayRam support asks you to: it removes every payment,
deposit and payout recorded after the backup was taken.

### What a failed update means

| Code | Is PayRam running? | What to do |
|------|--------------------|------------|
| `UPGRADE_ROLLED_BACK` | Yes, on the version it had before. The new version failed (the cause is shown) without changing the database's structure, and the updater switched back. The database was not restored, so payments recorded during the update are kept. | Nothing to recover. Send the updater logs to PayRam support, then retry later. |
| `UPGRADE_ROLLED_BACK_RESTORED` | Yes, on the version it had before. The new version failed after migrating the database and had sent no payout, so the updater restored the pre-update backup and switched back. | Nothing to restore. Check that recent deposits show up again over the next minutes; send the updater logs to PayRam support, then retry later. |
| `UPGRADE_MONEY_MOVED_NOT_RESTORED` | On the new version, which failed its checks. It migrated the database and moved money, so the updater did not restore or switch back. | Do not restore the backup or start `<name>-previous`. Contact PayRam support. |
| `UPGRADE_DATABASE_UNCHECKED` | On the new version (maybe stopped). The database could not be read to check it, so the updater did not restore or switch back. | Do not restore the backup or start `<name>-previous`. Contact PayRam support. |
| `ROLLBACK_PREPARE_REFUSED` | No: the older version was not started. The new version (v3.14 or later) failed its checks, and going back to an older release first needs `payram prepare-rollback` (secrets back in the older format, the database login the older version expects). It was refused, failed or could not run. The job's message says which of four things became of the new version's container: unchanged and running; unchanged and stopped, as it was; changed by the step, which locks the container (it exits at once on every start until `payram cancel-rollback`), so the updater removed the lock and restarted it, or recreated it from the same image and settings (the locked one is kept, stopped, as `<name>-prepared`), and it runs again; or stopped, because neither worked (the message gives the commands to recreate it). | Do not start `<name>-previous` or `<name>-prepared`, and do not restore a backup: the older version could not open its secrets, and a restore can send a payout twice. Contact PayRam support. |
| `UPGRADE_RESTORE_FAILED` | Maybe not. The backup had to be restored before switching back, and the restore failed. | Contact PayRam support; the message says whether the database is unchanged. |
| `UPGRADE_RESTORE_DECLINED` | No: you answered "no" to the restore, so both versions are stopped. | Follow the playbook and contact PayRam support. |
| `ROLLBACK_FAILED` | Maybe not. The new version failed and switching back failed too. | Follow the playbook: it shows how to start `<name>-previous`, the version that ran before. Do not restore a backup unless support asks. |
| `UPGRADE_INTERRUPTED` | Yes. The updater stopped mid-update (restart, crash, reboot) and put PayRam back when it came up. | Retry the update. |
| `DOCKER_CREATE_FAILED`, `TARGET_NOT_ALLOWED`, `DOCKER_PULL_FAILED`, `BACKUP_FAILED`, `BACKUP_TIMEOUT`, `DISK_SPACE_LOW`, `POLICY_FETCH_FAILED`, `MANIFEST_FETCH_FAILED`, ... | Yes, unchanged: the update stopped before PayRam was touched. | Fix the cause shown in the playbook and retry. |
| `CURRENT_VERSION_UNKNOWN` | Not touched: no update was started. | Check that PayRam is running and that `docker ps` answers quickly, then retry. The reason is in `sudo journalctl -u payram-updater`. |
| `HEALTHCHECK_FAILED`, `VERSION_MISMATCH`, `DOCKER_ERROR` (from older updater versions) | Often yes: check first. Updater v0.2.3 reports `HEALTHCHECK_FAILED` on every install that publishes only ports 80/443, even when PayRam is healthy. | Run the health check above. If it replies ok, run `payram-updater sync` and you are done. |

During an update the updater saves its progress at least every 30 seconds. If
`payram-updater status` shows an update in progress whose `updatedAt` has not
changed for more than 5 minutes, the updater has stopped working on it: restart
it with `sudo systemctl restart payram-updater`. When it starts, it puts PayRam
back on its own. `payram-updater sync` refuses to run while an update is in
progress or interrupted.

### Freeing disk space safely

The updater keeps the previous PayRam container and its image so it can switch
back. To free space, use `docker image prune` (untagged layers only) and
`docker builder prune`, and check `sudo du -sh /var/lib/payram/backups
/var/log/journal`. Do not run `docker system prune`, `docker container prune`
or any prune with `-a`: they delete what a switch-back needs.

### Database commands

An update never publishes PayRam's bundled database on the host (it drops a
5432 mapping that installs from before 28 May 2026 had). When a failed update
switches back, the previous container keeps its old settings, so the message
then says if it still publishes 5432. Run database
commands inside the container, for example:

```bash
docker exec payram sh -c 'pg_isready -U "${POSTGRES_USER:-${POSTGRES_USERNAME:-payram}}" -d "${POSTGRES_DB:-${POSTGRES_DATABASE:-payram}}"'
```

## Database Backups

Backups are automatically created before each upgrade.

### List available backups
```bash
payram-updater backup list
```

### Create a manual backup
```bash
payram-updater backup create
```

### Restore from a backup
```bash
payram-updater backup restore --file /path/to/backup.dump
```

⚠️ **Warning**: Restore replaces all current database data with the backup contents. You'll be prompted for confirmation unless you use `--yes`.

PayRam's programs are stopped while the database is replaced, then started again: Redis first, then the rest. Every one must be RUNNING within 30 seconds. If one is not, the restore says which ones and gives the exact `docker exec <container> supervisorctl start …` command, reports `"success": false` and exits 1. The database is restored either way: PayRam's `/health` can say ok while its workers are down.

The restore runs the backup's SQL as the database superuser, so it accepts only what pg_dump writes for PayRam's schema: tables, sequences, indexes, constraints, comments, row data, and PayRam's own function and trigger (v3.14 keeps Smart Bridge quote notes append-only), matched as whole statements. A backup with anything else, including a changed function body, is refused before anything is changed.

## Configuration

The service is configured via environment variables in `/etc/payram/updater.env`. The installer writes it on a new install and only adds missing settings afterwards. See `packaging/examples/updater.env.example` for a complete, commented template.

### Core Settings

| Setting | Default (as written by the installer) | Description |
|---------|---------|-------------|
| `UPDATER_PORT` | `2567` | HTTP API port |
| `POLICY_URL` | `https://raw.githubusercontent.com/PayRam/payram-scripts/refs/heads/main/updater-configs/upgrade-policy.json` | Upgrade policy JSON URL (required) |
| `RUNTIME_MANIFEST_URL` | `https://raw.githubusercontent.com/PayRam/payram-scripts/refs/heads/main/updater-configs/runtime-manifest.json` | Container manifest JSON URL (required) |
| `EXECUTION_MODE` | `execute` | `execute` performs upgrades; `dry-run` only validates them |
| `STATE_DIR` | `/var/lib/payram-updater` | Job state, logs and history |
| `FETCH_TIMEOUT_SECONDS` | `10` | HTTP request timeout |
| `HEALTH_CHECK_TIMEOUT_SECONDS` | `600` | How long an upgrade waits for the new PayRam version to report healthy before switching back |
| `DOCKER_BIN` | `docker` | Docker binary path |
| `SUPERVISOR_EXCLUDE` | `postgres,postgresql` | Programs in the PayRam container never stopped for the pre-upgrade backup |
| `SUPERVISOR_INCLUDE` | (empty) | If set, only these programs are stopped |

### Database Backup Settings

| Setting | Default | Description |
|---------|---------|-------------|
| `BACKUP_DIR` | `/var/lib/payram/backups` | Backup storage directory |
| `BACKUP_RETENTION` | `10` | Number of backups to keep |
| `BACKUP_TIMEOUT_SECONDS` | `600` | How long the pre-upgrade backup may go without writing anything before it is given up. The whole backup has no limit. With the built-in database, a connection that blocks it for over a minute is disconnected |

The database credentials are read from the PayRam container, so no `PG_*` settings are needed.

### Advanced Settings

| Setting | Default | Description |
|---------|---------|-------------|
| `DEBUG_VERSION_MODE` | `false` | Allow arbitrary version strings (testing) |
| `IMAGE_REPO_OVERRIDE` | (none) | Override image repository for testing |
| `TARGET_CONTAINER_NAME` | (auto-detect) | Override target container name |
| `SELF_UPDATE_RELEASE_URL` | GitHub releases | Where `self-update` downloads releases (`<url>/<tag>/<asset>`), for testing; the release must still be signed with the built-in key |

To reconfigure, edit the file and restart the service. Check `payram-updater status` first: restart only when no update is in progress.
```bash
sudo nano /etc/payram/updater.env
payram-updater status
sudo systemctl restart payram-updater
```

To change the service itself (for example to add an environment variable or a resource limit), use a drop-in, which the installer leaves alone:
```bash
sudo systemctl edit payram-updater
```

## View Service Logs

```bash
sudo journalctl -u payram-updater -f
```

## HTTP API

The service provides an HTTP API on port `2567` (default, configurable via `UPDATER_PORT`). 

**Security:** API access is restricted to:
- Localhost (`127.0.0.1`, `::1`)
- PayRam container IP (auto-discovered)

Other Docker containers are blocked. The API is primarily used by the PayRam dashboard for orchestrating upgrades.

### Key Endpoints

**Health check**
```bash
curl http://127.0.0.1:2567/health
# Returns: {"status":"ok","version":"v0.4.0"}
```

**Updater version and self-update** (v0.4.0 and later)
```bash
curl http://127.0.0.1:2567/updater/status
# {"version":"v0.4.0","latest":"v0.5.0","updateAvailable":true,
#  "selfUpdate":{"state":"idle|running|succeeded|failed","fromVersion":"...","toVersion":"...",
#                "error":"...","startedAt":"...","finishedAt":"..."}}

# POST /updater/update: only PayRam core (signed with the install key, like
# /upgrade/fingerprints-rebuild) or root's `payram-updater self-update`.
# 202 {"state":"running","toVersion":"v0.5.0"}
# 401 {"error":"The call was not accepted.","code":"CALL_REFUSED"}
# 405 {"error":"Method not allowed.","code":"METHOD_NOT_ALLOWED"}
# 409 {"error":"<sentence for the merchant>","code":"UPDATE_RUNNING|SELF_UPDATE_RUNNING|UP_TO_DATE|SHUTTING_DOWN"}
# 500 {"error":"...","code":"STATE_UNAVAILABLE"}   (the state could not be saved; nothing started)
# 502 {"error":"...","code":"POLICY_UNAVAILABLE"}  (policy unreadable, or updater_latest is not vMAJOR.MINOR.PATCH)
```
Every answer of both routes is JSON; every refusal has `error` (a sentence to show) and `code`.
`latest` is the policy's `updater_latest` ("" when the policy has none). The self-update's progress and result are in `selfUpdate`, saved in the state folder, so after the restart it reports `succeeded` or `failed` (never `idle`).

**Get upgrade status**
```bash
curl http://127.0.0.1:2567/upgrade/status
```

**Get upgrade logs**
```bash
curl http://127.0.0.1:2567/upgrade/logs
```

**View upgrade history**
```bash
curl http://127.0.0.1:2567/history
```

**System diagnostics**
```bash
curl http://127.0.0.1:2567/upgrade/inspect

# Automatic updates and release notes
curl http://127.0.0.1:2567/auto-update
# {"enabled":true,"status":"waiting","target":"3.15.1","installAt":"...","reason":"...","checkedAt":"..."}
# POST /auto-update/settings {"enabled":true|false}: only PayRam core (signed) or root's
# `payram-updater auto-update on|off`. Answers like the GET; 400 INVALID_REQUEST, 401 CALL_REFUSED,
# 500 STATE_UNAVAILABLE (nothing changed; `error` says what to do: make room on the disk, or which file to delete)
curl http://127.0.0.1:2567/releases
# {"currentVersion":"3.15.0","latest":"3.15.1","releases":[{"version":"3.15.1","publishedAt":"...",
#   "autoUpdate":true,"manualReason":"...","summary":"...","notesUrl":"...","isNewer":true}]}
# /history: an "upgrade" event's data has source (automatic or owner) and fromVersion
```

### Two-Phase Upgrade Flow (API)

The dashboard uses a two-phase approach:

**1. Plan (validation)**
```bash
curl -X POST http://127.0.0.1:2567/upgrade/plan \
  -H "Content-Type: application/json" \
  -d '{"mode":"dashboard","requestedTarget":"1.7.8"}'
```

Validates the upgrade without executing. Returns resolved version and any blocking issues.

**2. Run (execution)**
```bash
curl -X POST http://127.0.0.1:2567/upgrade/run \
  -H "Content-Type: application/json" \
  -d '{"mode":"dashboard","requestedTarget":"1.7.8"}'
```

Executes the upgrade. Returns job ID for status tracking.

**3. Rebuild the fingerprints (after a pre-3.14 restore or a manual database fix)**
```bash
curl -X POST http://127.0.0.1:2567/upgrade/fingerprints-rebuild
# {"ok":true,"output":"{\"command\":\"fingerprints rebuild\",...}","error":""}
```

Runs `payram fingerprints rebuild` in the PayRam container, then restarts the signing programs with `supervisorctl` (the container is never restarted). It answers 409 while an update, a rollback or a restore is running. PayRam calls it only after the owner confirmed with a fresh authenticator code. `payram-updater backup restore` runs it by itself when the restored data is from before v3.14 and PayRam is v3.14 or later, and returns the result as `fingerprintsRebuilt`.

**Note:** API endpoints always use `DASHBOARD` mode (strict policy enforcement). Use CLI for `MANUAL` mode upgrades.

For complete API documentation, see [API.md](API.md).

## Uninstall

```bash
curl -fsSL https://raw.githubusercontent.com/PayRam/payram-updates/main/setup_payram_updater.sh | sudo bash -s -- --uninstall
```

This removes only the updater's own files: the binary (and `payram-updater.previous`), the service, `/etc/payram/updater.env` (and `/etc/payram/installer-backups/`) and the state directory `/var/lib/payram-updater`. If an update is in progress it waits for it to finish before stopping the updater. Add `--yes` to skip the confirmation prompt.

**Your database backups in `/var/lib/payram/backups` are kept.** To delete them as well, add `--remove-backups`; that removes only that folder.

To uninstall by hand:

```bash
payram-updater status    # make sure no update is in progress
sudo systemctl stop payram-updater
sudo systemctl disable payram-updater
sudo rm /etc/systemd/system/payram-updater.service
sudo systemctl daemon-reload
sudo rm -f /usr/local/bin/payram-updater /usr/local/bin/payram-updater.previous
sudo rm -rf /etc/payram/updater.env /etc/payram/installer-backups /var/lib/payram-updater
```

Do not remove `/var/lib/payram`: it holds the database backups (`/var/lib/payram/backups`). Delete that folder only if you are sure you no longer need them.

## Signed releases

Every release's `SHA256SUMS` (the four binaries and `setup_payram_updater.sh`) is signed with an Ed25519 key, together with the release's tag: the signed message is the line `payram-updater release <tag>` followed by `SHA256SUMS` byte for byte, so a release published again under another tag does not verify. The release workflow writes the signature to `SHA256SUMS.sig` (`make sign-release VERSION=<tag>`). Only `vMAJOR.MINOR.PATCH` tags are signed or installed. An updater installs a release of itself only when that signature checks out for the tag it asked for, against the public key built into it (`internal/selfupdate/release_key.go`), before it runs anything from the release. The installer then also refuses a binary whose `version` is not that tag.

The private key exists only as the `UPDATER_RELEASE_SIGNING_KEY` Actions secret. Setting it up, once, by the owner on their own machine:

```bash
# 1. Make the key (keep key.pem offline, e.g. in the team password manager).
openssl genpkey -algorithm ed25519 -out key.pem

# 2. Print the public half; put it in internal/selfupdate/release_key.go
#    (const ReleasePublicKey = "<this>") and merge that before the release.
openssl pkey -in key.pem -pubout -outform DER | tail -c 32 | openssl base64 -A; echo

# 3. Store the private key as the repository secret.
gh secret set UPDATER_RELEASE_SIGNING_KEY --repo PayRam/payram-updates < key.pem
```

Recommended (the owner's call, not set up here): keep the secret in a GitHub Environment (for example `release`) with required reviewers and a deployment rule that allows only `v*` tags, instead of a repository secret, so that write access to the repository alone cannot sign a release. The release job then names that environment (`environment: release`), and step 3 becomes `gh secret set UPDATER_RELEASE_SIGNING_KEY --env release --repo PayRam/payram-updates < key.pem`.

The release workflow stops (and turns the release back into a draft) when the secret is missing or its public half is not the one in `release_key.go`. Changing the key means a release with the new public key, installed over SSH or signed with the old key, before releases are signed with the new one.

## The update policy's signature

Automatic updates run only on a policy signed with PayRam's **policy key**, a different key from the release key above: it can only choose among published PayRam versions. The policy and its key live in `payram-scripts` (`updater-configs/upgrade-policy.json`, `.sig` and `.pub`; `.github/workflows/update-policy.yml` signs it). The public half is also `SigningPublicKey` in `internal/policy/signature.go`; while that is empty, nothing installs by itself.

```bash
openssl genpkey -algorithm ed25519 -out policy-key.pem     # keep offline, in two places
openssl pkey -in policy-key.pem -pubout -outform DER | tail -c 32 | openssl base64 -A
```

Put the printed value in both places, and the private key in the `UPDATE_POLICY_SIGNING_KEY` secret of the `update-policy` environment in `payram-scripts`.

## Testing a release

Run all three before publishing an updater release:

```bash
go test -race ./...      # unit and integration tests
test/e2e/run.sh          # real PayRam containers through every update path (about 90 minutes)
test/installer/run.sh    # the installer on fresh Linux servers, and over the released v0.2.3 (about 15 minutes)
```

See [test/e2e/README.md](test/e2e/README.md) and [test/installer/README.md](test/installer/README.md).

## Support

For issues or questions:
- Check logs: `sudo journalctl -u payram-updater -f`
- Run diagnostics: `payram-updater inspect`
- Contact PayRam support: Telegram [t.me/PayRamChat](https://t.me/PayRamChat) or [support@payram.com](mailto:support@payram.com). Attach `payram-updater status`, `payram-updater logs` and `sudo journalctl -u payram-updater --since "6 hours ago" --no-pager`.
