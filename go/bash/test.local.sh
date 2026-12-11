#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
GO_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

export ORACLE_USER="${ORACLE_USER:-ADMIN}"
export ORACLE_PASSWORD="${ORACLE_PASSWORD}"
export ORACLE_HOST="${ORACLE_HOST:-adb.ap-seoul-1.oraclecloud.com}"
export ORACLE_PORT="${ORACLE_PORT:-1521}"
export ORACLE_SERVICE="${ORACLE_SERVICE:-ukyllmqvbnkwzdy_adw_medium.adb.oraclecloud.com}"
export ORACLE_SSL="${ORACLE_SSL:-true}"

# Optional overrides:
# export ORACLE_TABLE="${ORACLE_TABLE:-SH.TIMES}"
# export ORACLE_DURATION="${ORACLE_DURATION:-10s}"
# export ORACLE_FETCH_ROWS="${ORACLE_FETCH_ROWS:-1000}"
# export ORACLE_CONCURRENCY="${ORACLE_CONCURRENCY:-16}"

if [ ! -x "$GO_DIR/dist/oracle-bench" ]; then
  "$SCRIPT_DIR/build.sh"
fi

exec "$GO_DIR/dist/oracle-bench" "$@"
