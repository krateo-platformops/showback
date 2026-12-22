#!/usr/bin/env bash
# Prove the grants showback needs. Against a ClickHouse that has NO `default` user (users-d.sh) the lifecycle test
# (internal/store TestGrants_Lifecycle, which includes starts with the usage samples ON and the upgrade of the estates of releases
# 0.12.9 and 0.14.0) must
#   - pass with hack/clickhouse/grants.sql, the list production has (generated from krateo-observability's chart), which still holds the
#     three privileges of the price dictionary that release 0.14.0 and before needed (CREATE DICTIONARY, dictGet, SYSTEM RELOAD DICTIONARY),
#   - pass with hack/clickhouse/grants.smaller.sql, the same list without them, and
#   - fail when any single privilege of the smaller list is removed (it is minimal-sufficient).
# The application user is created with SQL by `admin` (so privileges can be revoked and
# regranted); the same grants are what users.d gives showback_app in production.
#
# env: CH_CONTAINER (docker container running ClickHouse, native port on 127.0.0.1:9000),
#      ADMIN_PASSWORD, APP_PASSWORD
set -uo pipefail
cd "$(dirname "$0")/../.."
: "${CH_CONTAINER:?}" "${ADMIN_PASSWORD:?}" "${APP_PASSWORD:?}"
CH() { docker exec -e P="$ADMIN_PASSWORD" "$CH_CONTAINER" sh -c 'clickhouse-client --user admin --password "$P" -q "$0"' "$1"; }
# The statement is "GRANT <db privileges> ON showback.*, <global privileges> ON *.*". parse_privs FILE sets privs=(db:... global:...).
trim() { local x=$1; x=${x#"${x%%[![:space:]]*}"}; x=${x%"${x##*[![:space:]]}"}; printf '%s' "$x"; }
parse_privs() {
  local stmt dbpart globpart x
  stmt=$(grep -v '^--' "$1" | tr '\n' ' ' | sed -E 's/^[[:space:]]*GRANT[[:space:]]+//; s/[[:space:]]*$//')
  if [[ $stmt == *" ON showback.*, "* ]]; then
    dbpart=${stmt%% ON showback.*,*}; globpart=${stmt#*ON showback.*, }; globpart=${globpart% ON \*.\*}
  else dbpart=${stmt% ON showback.*}; globpart=""; fi
  dbp=(); glp=()
  IFS=',' read -ra dbp <<<"$dbpart"; [ -n "$globpart" ] && IFS=',' read -ra glp <<<"$globpart"
  privs=(); for x in "${dbp[@]}"; do privs+=("db:$(trim "$x")"); done; for x in "${glp[@]}"; do privs+=("global:$(trim "$x")"); done
}
parse_privs hack/clickhouse/grants.sql; current=("${privs[@]}")
parse_privs hack/clickhouse/grants.smaller.sql
echo "privileges (${#privs[@]}): ${privs[*]}"
export SHOWBACK_TEST_CLICKHOUSE="${SHOWBACK_TEST_CLICKHOUSE:-127.0.0.1:9000}" SHOWBACK_TEST_APP_USER=showback_app SHOWBACK_TEST_APP_PASSWORD="$APP_PASSWORD" \
  SHOWBACK_TEST_ADMIN_USER=admin SHOWBACK_TEST_ADMIN_PASSWORD="$ADMIN_PASSWORD"
run() { # run NAME PRIV...: the lifecycle test as showback_app holding exactly PRIV...; returns go test's status
  local name=$1; shift
  local d="" g="" p
  for p in "$@"; do case $p in db:*) d="$d, ${p#db:}";; global:*) g="$g, ${p#global:}";; esac; done
  local q=""
  [ -n "$d" ] && q="${d#, } ON showback.*"
  [ -n "$g" ] && q="${q:+$q, }${g#, } ON *.*"
  CH "DROP USER IF EXISTS showback_app" >/dev/null || { echo "harness failure: cannot drop showback_app"; exit 2; }
  CH "CREATE USER showback_app IDENTIFIED WITH sha256_password BY '$APP_PASSWORD'" >/dev/null || { echo "harness failure: cannot create showback_app"; exit 2; }
  [ -n "$q" ] && { CH "GRANT $q TO showback_app" >/dev/null || { echo "harness failure: the GRANT is refused: $q"; exit 2; }; }
  go test -count=1 -run 'TestGrants_Lifecycle$' -v ./internal/store >"$TMPOUT" 2>&1
  local rc=$?
  # A skipped test is not a pass.
  if [ $rc = 0 ] && ! grep -q -- '--- PASS: TestGrants_Lifecycle' "$TMPOUT"; then rc=3; fi
  # Nor is a skipped part: the two starts with the usage samples on must each have run and passed.
  if [ $rc = 0 ]; then
    for sub in first_start_with_samples_on estate_of_release_0.12.9_with_samples_on estate_of_release_0.14.0 estate_of_release_0.14.0_with_samples_on; do
      grep -q -- "--- PASS: TestGrants_Lifecycle/$sub" "$TMPOUT" || rc=3
    done
  fi
  return $rc
}
TMPOUT=$(mktemp); trap 'rm -f "$TMPOUT"' EXIT
FAILS=0
# PLANTED CONTROL: the statement krateo-observability 0.1.110 gives showback_app (hack/clickhouse/grants.0.1.110.sql) must be REFUSED by the upgrade of the estate
# of the previous release, at the migration that needs ALTER ORDER BY. If this passes, the lifecycle no longer upgrades an estate and proves nothing about migrations.
full=("${privs[@]}"); parse_privs hack/clickhouse/grants.0.1.110.sql; old=("${privs[@]}"); privs=("${full[@]}")
# The list production has today still works (observability moves to the smaller one later), and so does the smaller one.
if run current "${current[@]}"; then echo "PASS  current grants (grants.sql): the lifecycle passes with no default user"
else echo "FAIL  current grants (grants.sql): the lifecycle fails"; sed 's/^/      /' "$TMPOUT" | tail -40; FAILS=$((FAILS+1)); fi
if run "0.1.110 grants" "${old[@]}"; then echo "FAIL  planted control: the lifecycle PASSES with the grants production has today"; FAILS=$((FAILS+1))
elif grep -q 'ALTER ORDER BY' "$TMPOUT"; then echo "PASS  planted control: with the grants of 0.1.110 the upgrade of the 0.12.9 estate is refused (ALTER ORDER BY)"
else echo "FAIL  planted control: the lifecycle failed with the grants of 0.1.110, but not on ALTER ORDER BY"; sed 's/^/      /' "$TMPOUT" | tail -20; FAILS=$((FAILS+1)); fi
# The statement users.d gets must itself be accepted: ClickHouse refuses to start otherwise.
if run full "${privs[@]}"; then echo "PASS  smaller grants (grants.smaller.sql): the lifecycle passes with no default user"
else echo "FAIL  smaller grants (grants.smaller.sql): the lifecycle fails"; sed 's/^/      /' "$TMPOUT" | tail -40
  echo "the list must pass before removing privileges proves anything: stopping"; exit 1; fi
for p in "${privs[@]}"; do
  rest=(); for q in "${privs[@]}"; do [ "$q" != "$p" ] && rest+=("$q"); done
  if run "without $p" "${rest[@]}"; then echo "FAIL  '$p' is not needed: the lifecycle passes without it"; FAILS=$((FAILS+1))
  else echo "PASS  '$p' is needed: the lifecycle fails without it"; fi
done
echo; [ "$FAILS" = 0 ] && echo "grants are minimal-sufficient" || { echo "$FAILS problem(s)"; exit 1; }
