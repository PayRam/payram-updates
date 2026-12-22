# End-to-end tests

`run.sh` runs the updater built from this checkout against real PayRam
containers (released images from Docker Hub) and checks, after every
scenario, the one promise an update makes to a merchant:

> exactly one PayRam container is running and answering its health check,
> with its original restart policy; no other PayRam container can start on
> its own; the database's marker row is intact.

and, over the whole run, that no docker command the updater ran carried the
AES key, the install key or the database password (anyone on the server can
read a command line while it runs), and that the database was reached as the
`postgres` user over the local socket.

```bash
test/e2e/run.sh                      # every scenario, in order (about an hour)
test/e2e/run.sh happy_upgrade        # one or more scenarios by name
E2E_OLD=3.9.0 E2E_NEW=3.10.0 test/e2e/run.sh
# side by side: each run with its own names, images, ports and folder
E2E_NAME=payram-a E2E_IMAGE_REPO=payram-a/payram E2E_PORT_SHIFT=100 E2E_WORK_DIR=/tmp/a E2E_OLD=3.12.0 E2E_NEW=3.14.0 test/e2e/run.sh automatic_update
E2E_KEYS_VERSION=3.14.0 E2E_KEYS_NEXT=3.14.1 test/e2e/run.sh keys_in_file
```

Needs Docker, Go, curl, python3, lsof, openssl and about 8 GB of disk. It works on
macOS (Docker Desktop) and Linux, on amd64 and arm64 (it picks the `-arm64`
images on arm64). Run it before every updater release, and whenever the
update flow (`internal/switchover`, `internal/http/upgrade_*.go`) changes.

## What it runs

| Scenario | Starts on | Does | Expects |
|---|---|---|---|
| `rollback_after_migrations` | fresh `E2E_OLD` | update to a build that migrates the database, then never answers | backup restored, then switched back (`UPGRADE_ROLLED_BACK_RESTORED` / `HEALTHCHECK_FAILED`); the old version runs on its own migrations again; the migrated database was saved first |
| `container_exits` | old | update to a build that exits at once | well before the health timeout: its database is started on its own, found unchanged, and PayRam is switched back (`UPGRADE_ROLLED_BACK` / `DOCKER_ERROR`) |
| `exits_after_migrating` | fresh old | update to a build that migrates the database and is then killed | the backup is restored through the database alone, then switched back (`UPGRADE_ROLLED_BACK_RESTORED`). Follow it with `happy_upgrade`: the next update must work, which across v3.14 needs the conversion marks gone |
| `exits_across_v314` | fresh old before 3.14, new 3.14 or later | update to a build that exits at once; not in the default list | nothing is started or restored: `ROLLBACK_PREPARE_REFUSED`, both versions stopped, support looks |
| `power_cut_after_restore` | fresh old | the power fails right after the backup was restored | the way back finishes when the updater starts again; as after every restore, the hot wallet key, the API key and the settings are stored as the old version wrote them and still open |
| `second_step_fails` | fresh old | a two-step update whose second step never answers | back on the version in between, with the backup from before the first step; its secrets open |
| `pull_fails` | old | update to a version that cannot be downloaded | `DOCKER_PULL_FAILED`; the container was not touched |
| `concurrent_click` | old | two Update requests at once | the second is refused (409); the first ends restored and switched back |
| `manual_mode_token` | old | ask for manual mode without, then with, root's CLI token | refused (403), then allowed; token file mode 600 |
| `backup_fails` | old | the database dump fails (3 attempts) after PayRam's programs were stopped | `BACKUP_FAILED_AFTER_QUIESCE`, nothing changed; every stopped program runs again |
| `happy_upgrade` | old | update to `E2E_NEW` | `READY`; ports (loopback binding kept, database port dropped), named volumes, previous image kept, backups mode 600 |
| `db_only_restore` | new | `backup restore --mode db-only` of the pre-update backup | rows written after the backup are gone; PayRam healthy; safety backup taken |
| `killed_mid_update` | new | SIGKILL the updater during the health check, start it again | the startup repair switches back |
| `sigterm_mid_update` | new | SIGTERM the updater during the health check | it finishes (switches back) before exiting |
| `start_fails` | new | the new container fails to start (injected) | switched back (`DOCKER_ERROR`) |
| `full_recovery` | new | `backup restore --mode full` to the old version | old version running on the pre-update database |
| `interrupted_old_updater_job` | fresh old | a job left active by a v0.2.3 updater that stopped PayRam's programs and died; then update | the new updater starts the programs again and ends the job (`UPGRADE_INTERRUPTED`); the next update succeeds |
| `setup_script_install` | fresh old, as `setup_payram.sh` runs it with a certificate | update to `E2E_NEW` | `READY`; host folders kept (the certificate one read-only), AES key and every setting carried over, an empty one included; ports 80 and 443 kept, database port dropped |
| `https_only_install` | fresh old, HTTPS (443) only | update to `E2E_NEW` | the updater finds PayRam on HTTPS and checks it over TLS; `READY` |
| `money_moved_not_restored` | fresh old | update to a build that migrates, then never answers; gas is sent meanwhile | `UPGRADE_MONEY_MOVED_NOT_RESTORED`: not restored, not switched back; the new version runs as it was, the old one stays stopped |
| `sweep_is_restored` | fresh old | the same, but only a sweep is started meanwhile | `UPGRADE_ROLLED_BACK_RESTORED`: a sweep is found again on the blockchain |
| `auto_remove_refused` | fresh old, started with `--rm` (as the DigitalOcean unit does) | update to `E2E_NEW` | `CONTAINER_NOT_REPLACEABLE`; the container is not touched and keeps running |
| `keys_in_file` | fresh `E2E_KEYS_VERSION` (v3.14 or later; skipped without it) | `backup create`, delete the key, `backup restore --mode db-only`; then, with `E2E_KEYS_NEXT`, update to it | install-key marker present and no `AES_KEY` in the environment; the keys are a separate `.keys.tar` next to the dump, mode 600, not in the dump; restore puts them back; the updated container has no `AES_KEY` and the same key |
| `automatic_update` | fresh `E2E_OLD`, a policy signed by this run's own key | turn automatic updates on; then a manual mark, a changed file, an older file, an installer cut off while moving data back, and at last a good one; restart the updater in between, with two days passed | nothing starts before its time or from a policy that is marked manual, changed or older; then one update to `E2E_NEW` runs by itself; history says `automatic` and from which version |
| `automatic_update_switches_back` | fresh old | an automatic update to a build that never answers | restored and switched back; `paused`, also after a restart |
| `second_download_fails` | fresh old | the button, through a stepping stone (`E2E_NEW`) to a version that cannot be downloaded | PayRam runs the stepping stone; `DOCKER_PULL_FAILED` |
| `automatic_update_one_step_at_a_time` | fresh old | the same by itself | the stepping stone is one update, the next step another, with its own backup; tried once more a day later |

`keys_in_file` needs a release image that keeps its keys in files; none was
published when it was written, so it has not been run yet. Run it before the
v3.14 updater ships. Going back below v3.14 (`prepare-rollback`) is covered by
unit tests only, for the same reason.

## How it stays out of the way

- PayRam runs as container `payram-e2e` on `127.0.0.1:18080` (and
  `127.0.0.1:18443` for HTTPS) with named volumes `payram-e2e-*` (and, for
  the `setup_payram.sh` layout, folders under `E2E_WORK_DIR`); the updater
  listens on `127.0.0.1:25670`. The script refuses to start if that port is
  taken.
- Images are tagged under the test-only repository `payram-e2e/payram`
  (`IMAGE_REPO_OVERRIDE`), so pruning after an update never touches
  `payramapp/payram` tags or any other image. Versions `99.0.x` are the
  deliberately broken test builds.
- `docker-shim.sh` stands in for `docker`: a `pull` of an image that exists
  only locally counts as pulled; a file `$E2E_WORK_DIR/fail/<cmd>-<name>`
  makes the next matching docker call fail, and `fail/arg-<word>` the next
  call with that argument (the file may hold a count); every call's
  arguments are logged to `docker-argv.log` for the secrets check.
- State, backups and logs live in `E2E_WORK_DIR` (default
  `$TMPDIR/payram-updater-e2e`); `updater.log` there has the updater's own
  output.

Clean up afterwards with
`docker rm -f payram-e2e payram-e2e-failed; docker volume rm payram-e2e-core payram-e2e-log payram-e2e-db; docker rmi $(docker images -q payram-e2e/payram)`.
