#!/usr/bin/env bash
# Way back from showback 0.15.x or later (up to 0.17.0) to 0.13.3, step 2 of 3: create the price dictionary that 0.13.3 needs.
# Step 1 of 3 comes FIRST: roll showback back to 0.13.3 (it restarts until this step has run). See README.md for why.
# Run it as showback_app, where clickhouse-client can reach the ClickHouse and the Secret of showback_app is mounted as the
# environment variable CLICKHOUSE_PASSWORD. The statement WITHOUT its password arrives on stdin (the file price_dict.sql beside this
# one, which holds the placeholder __PW__); the password never stands in an argument list, a file or the shell history
# (printf and the substitutions are shell builtins).
#   usage:  bash way-back.sh < price_dict.sql
# Step 3 of 3: delete the restarting 0.13.3 pod (found by its image, deleted by name; never by label); it starts and swaps the rating view's query itself. Step 4: check EXISTS DICTIONARY showback.price_dict = 1.
# Do NOT run this script before step 1: any start of 0.15.x or later drops the dictionary again (README.md).
# Proven on ClickHouse 26.10.3.7, user showback_app with exactly the one grant of the chart (see the hand-over).
set -euo pipefail
shopt -u patsub_replacement 2>/dev/null || true
: "${CLICKHOUSE_PASSWORD:?CLICKHOUSE_PASSWORD must be set}"
sql=$(cat)
esc=${CLICKHOUSE_PASSWORD//\\/\\\\}
esc=${esc//\'/\\\'}
# on a failure clickhouse-client prints the whole statement, password included: keep only the error lines, never the statement
printf '%s\n' "${sql//__PW__/$esc}" | clickhouse-client --user showback_app --multiquery 2>&1 | { grep -E '^(Code:|Received exception)' || true; }
