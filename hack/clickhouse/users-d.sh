#!/usr/bin/env bash
# Print a ClickHouse users.d file that closes the `default` user and defines
#   admin         full access (a test harness, never showback)
#   showback_app  the application user, with exactly hack/clickhouse/grants.sql
# usage: users-d.sh <admin-password> <app-password>   (the passwords are written to stdout, nowhere else)
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
admin_pw=${1:?admin password}; app_pw=${2:?app password}
grants=$(grep -v '^--' "$here/grants.sql" | tr '\n' ' ' | sed 's/[[:space:]]*$//')
user() { # name password extra
  cat <<XML
    <$1>
      <password>$2</password>
      <networks><ip>::/0</ip></networks>
      <profile>default</profile>
      <quota>default</quota>
$3
    </$1>
XML
}
echo '<clickhouse>'
echo '  <users>'
echo '    <default remove="1"/>'
user admin "$admin_pw" '      <access_management>1</access_management>'
user showback_app "$app_pw" "      <grants><query>$grants</query></grants>"
echo '  </users>'
echo '</clickhouse>'
