#!/usr/bin/env bash
# Prove that nothing showback keeps in ClickHouse carries a credential, by looking where a credential would be written: the server's metadata
# files (the definitions it reloads at start-up) and a real BACKUP of the database.
#
# Up to release 0.14.0 the price dictionary's definition held showback's ClickHouse user and password, in both. The current release has no dictionary,
# and drops the one an older release left. This script checks, against a ClickHouse with no `default` user (hack/clickhouse/users-d.sh), as the application
# user created with exactly the privileges of a grants file (it runs once for hack/clickhouse/grants.sql, the list production has, and once for
# hack/clickhouse/grants.smaller.sql, the list without the dictionary's privileges):
#
#   old      the estate release 0.14.0 leaves: the password IS in the metadata and in the backup (the positive control: if it is not, the search proves nothing)
#   upgrade  the current release starts on it: the password is in neither, and the database works
#   restore  a backup of the old estate (with the dictionary, and without it, as a platform that leaves it out would make it) restored under the
#            current release: the password may come back with the full restore, and is gone after the start; the start copes with a view whose
#            dictionary is missing
#   fresh    a first start on an empty database: nothing anywhere
#
# env: CH_CONTAINER (docker container running ClickHouse, native port on 127.0.0.1:9000, `backups.allowed_path` set to /backups),
#      ADMIN_PASSWORD, APP_PASSWORD
set -uo pipefail
cd "$(dirname "$0")/../.."
: "${CH_CONTAINER:?}" "${ADMIN_PASSWORD:?}" "${APP_PASSWORD:?}"
CH() { docker exec -e P="$ADMIN_PASSWORD" "$CH_CONTAINER" sh -c 'clickhouse-client --user admin --password "$P" -q "$0"' "$1"; }
export SHOWBACK_TEST_CLICKHOUSE="${SHOWBACK_TEST_CLICKHOUSE:-127.0.0.1:9000}" SHOWBACK_TEST_APP_USER=showback_app SHOWBACK_TEST_APP_PASSWORD="$APP_PASSWORD" \
  SHOWBACK_TEST_ADMIN_USER=admin SHOWBACK_TEST_ADMIN_PASSWORD="$ADMIN_PASSWORD"
FAILS=0
ok() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; FAILS=$((FAILS+1)); }
docker exec -u root "$CH_CONTAINER" sh -c 'mkdir -p /backups && chown clickhouse:clickhouse /backups' || { echo "harness failure: no /backups"; exit 2; }

# count_in PATH...: the number of files under the paths that contain the application password (a fixed string, never printed).
count_in() { docker exec -u root -e P="$APP_PASSWORD" "$CH_CONTAINER" sh -c 'grep -rlF -e "$P" "$@" 2>/dev/null | wc -l' sh "$@" | tr -d ' \r'; }
files_in() { docker exec -u root "$CH_CONTAINER" sh -c 'find "$@" -type f 2>/dev/null | wc -l' sh "$@" | tr -d ' \r'; }
# scan LABEL: backs the database up to /backups/LABEL, then counts the password-bearing files in the live metadata and in that backup.
scan() {
  local label=$1
  CH "BACKUP DATABASE showback TO File('/backups/$label')" >/dev/null || { echo "harness failure: BACKUP $label"; exit 2; }
  META=$(count_in /var/lib/clickhouse/metadata /var/lib/clickhouse/store /var/lib/clickhouse/metadata_dropped)
  BKP=$(count_in "/backups/$label")
  NB=$(files_in "/backups/$label")
  [ "${NB:-0}" -gt 0 ] || { echo "harness failure: the backup $label is empty"; exit 2; }
}
phase() { # phase NAME: one phase of TestAtRest; the test must have run and passed
  local out; out=$(SHOWBACK_AT_REST="$1" go test -count=1 -run 'TestAtRest$' -v ./internal/store 2>&1); local rc=$?
  if [ $rc != 0 ] || ! grep -q -- '--- PASS: TestAtRest' <<<"$out"; then echo "$out" | tail -25 | sed 's/^/      /'; return 1; fi
}
stmt() { grep -v '^--' "$1" | tr '\n' ' ' | sed 's/[[:space:]]*$//'; }

for g in grants.sql grants.smaller.sql; do
  echo "== application user with hack/clickhouse/$g"
  CH "DROP DATABASE IF EXISTS showback SYNC" >/dev/null || exit 2 # a refreshable view names its definer: the user cannot be dropped before it
  CH "DROP USER IF EXISTS showback_app" >/dev/null || exit 2
  CH "CREATE USER showback_app IDENTIFIED WITH sha256_password BY '$APP_PASSWORD'" >/dev/null || exit 2
  CH "$(stmt "hack/clickhouse/$g") TO showback_app" >/dev/null || { echo "harness failure: the GRANT is refused"; exit 2; }
  tag=${g%.sql}; tag=${tag#grants}; tag=${tag#.}; tag=${tag:-cur}

  # --- the old estate: the positive control
  phase old || { bad "$g: the old estate (release 0.14.0) could not be built"; continue; }
  scan "old-$tag"
  CH "BACKUP DATABASE showback EXCEPT TABLES showback.price_dict TO File('/backups/old-nodict-$tag')" >/dev/null || { echo "harness failure: BACKUP EXCEPT"; exit 2; }
  if [ "$META" -ge 1 ] && [ "$BKP" -ge 1 ]; then ok "$g control: the release 0.14.0 estate has the password in $META metadata file(s) and $BKP backup file(s)"
  else bad "$g control: the password was NOT found in the old estate (metadata $META, backup $BKP): the search proves nothing"; continue; fi

  # --- the upgrade, from the estate in place
  if phase upgrade; then
    scan "up-$tag"
    if [ "$META" = 0 ] && [ "$BKP" = 0 ]; then ok "$g upgrade: the start dropped the dictionary; the password is in no metadata file and no backup file"
    else bad "$g upgrade: the password is in $META metadata file(s) and $BKP backup file(s) after the start"; fi
  else bad "$g upgrade: the current release failed on the old estate as the application user"; fi

  # --- a restore of the old estate under the current release, with and without the dictionary
  for v in nodict full; do
    src="old-nodict-$tag"; [ $v = full ] && src="old-$tag"
    CH "DROP DATABASE IF EXISTS showback SYNC" >/dev/null || exit 2
    CH "RESTORE DATABASE showback FROM File('/backups/$src')" >/dev/null || { echo "harness failure: RESTORE $src"; exit 2; }
    if phase upgrade; then
      scan "rs-$v-$tag"
      if [ "$META" = 0 ] && [ "$BKP" = 0 ]; then ok "$g restore ($v): started on the restored estate; no password anywhere afterwards"
      else bad "$g restore ($v): the password is in $META metadata file(s) and $BKP backup file(s) after the start"; fi
    else bad "$g restore ($v): the current release failed on the restored estate"; fi
  done

  # --- an empty database
  if phase fresh; then
    scan "fresh-$tag"
    if [ "$META" = 0 ] && [ "$BKP" = 0 ]; then ok "$g fresh: a first start leaves the password nowhere"
    else bad "$g fresh: the password is in $META metadata file(s) and $BKP backup file(s)"; fi
  else bad "$g fresh: the first start failed"; fi
done
echo; [ "$FAILS" = 0 ] && echo "no credential at rest" || { echo "$FAILS problem(s)"; exit 1; }
