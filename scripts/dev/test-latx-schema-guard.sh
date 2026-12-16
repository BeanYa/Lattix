#!/usr/bin/env bash
# latx.sh SQLite schema 版本回滚保护的隔离逻辑测试：
# 验证 sqlite_user_version 的 fail-closed 行为与 rollback_panel_update 的拒绝/放行分支。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

awk '
    /^# sqlite_user_version 读取/ { capture = 1 }
    /^panel_pid\(\)/ { capture = 0 }
    capture { print }
' "$ROOT/scripts/latx.sh" >"$WORK/latx-funcs.sh"

OD_PATH="$(command -v od)"
mkdir -p "$WORK/no-tools-bin" "$WORK/harness-bin"
ln -s "$OD_PATH" "$WORK/no-tools-bin/od"
cat >"$WORK/harness-bin/systemctl" <<'SH'
#!/usr/bin/env bash
echo "$*" >>"${SYSTEMCTL_LOG:?}"
exit 0
SH
chmod 0755 "$WORK/harness-bin/systemctl"

cat >"$WORK/harness.sh" <<'SH'
set -euo pipefail
# shellcheck disable=SC1090
source "${FUNCS_FILE:?}"
die() { echo "latx: $*" >&2; exit 1; }
"$@"
SH

make_db() {
    python3 - "$1" "$2" <<'PY'
import sqlite3, sys
conn = sqlite3.connect(sys.argv[1])
conn.execute(f"PRAGMA user_version = {int(sys.argv[2])}")
conn.commit()
conn.close()
PY
}

echo ">> 用例 1: 正常读取 PRAGMA user_version"
DB="$WORK/case1.db"
make_db "$DB" 42
OUT="$(FUNCS_FILE="$WORK/latx-funcs.sh" bash "$WORK/harness.sh" sqlite_user_version "$DB")"
[[ "$OUT" == "42" ]] || { echo "FAIL: user_version=$OUT, want 42"; exit 1; }

echo ">> 用例 2: 无 sqlite3/python3 且存在非空 -wal → fail-closed 返回失败"
DB="$WORK/wal.db"
python3 - "$DB" <<'PY'
import sys
header = bytearray(100)
# 文件头 user_version = 42（大端）
header[60:64] = (42).to_bytes(4, "big")
open(sys.argv[1], "wb").write(header)
PY
printf 'pending wal changes' >"${DB}-wal"
set +e
OUT="$(PATH="$WORK/no-tools-bin" FUNCS_FILE="$WORK/latx-funcs.sh" /bin/bash "$WORK/harness.sh" sqlite_user_version "$DB" 2>&1)"
STATUS=$?
set -e
[[ "$STATUS" -ne 0 && -z "$OUT" ]] || { echo "FAIL: WAL without verifier should fail-closed, status=$STATUS out=$OUT"; exit 1; }

echo ">> 用例 3: 无工具且无 WAL 时允许读取文件头 user_version"
DB="$WORK/header.db"
python3 - "$DB" <<'PY'
import sys
header = bytearray(100)
header[60:64] = (7).to_bytes(4, "big")
open(sys.argv[1], "wb").write(header)
PY
OUT="$(PATH="$WORK/no-tools-bin" FUNCS_FILE="$WORK/latx-funcs.sh" /bin/bash "$WORK/harness.sh" sqlite_user_version "$DB")"
[[ "$OUT" == "7" ]] || { echo "FAIL: header user_version=$OUT, want 7"; exit 1; }

run_rollback() {
    local db="$1" old_schema="$2" old_db_existed="$3"
    local log="$WORK/systemctl.log"
    : >"$log"
    set +e
    OUT="$(
        PATH="$WORK/harness-bin:$PATH" SYSTEMCTL_LOG="$log" \
        FUNCS_FILE="$WORK/latx-funcs.sh" \
        BACKEND="$WORK/root/lattix-backend" INSTALL_ROOT="$WORK/root" \
        UNIT="lattix-panel" DB_PATH="$db" \
        bash "$WORK/harness.sh" rollback_panel_update \
            "simulated failure" "$old_schema" "$old_db_existed" 2>&1
    )"
    STATUS=$?
    set -e
}

setup_root() {
    rm -rf "$WORK/root"
    mkdir -p "$WORK/root"
    printf 'new-binary' >"$WORK/root/lattix-backend"
    printf 'old-binary' >"$WORK/root/lattix-backend.bak"
    printf 'new-latx' >"$WORK/root/latx"
    printf 'old-latx' >"$WORK/root/latx.bak"
}

echo ">> 用例 4: 升级前未记录旧 schema → fail-closed 拒绝回滚"
DB="$WORK/case4.db"
make_db "$DB" 42
setup_root
run_rollback "$DB" "" 1
if [[ "$STATUS" -eq 0 || "$OUT" != *"fail-closed"* ]]; then
    echo "FAIL: expected fail-closed refusal, status=$STATUS out=$OUT"; exit 1
fi
[[ "$(cat "$WORK/root/lattix-backend")" == "new-binary" ]] || { echo "FAIL: binary was rolled back despite fail-closed"; exit 1; }
[[ -f "$WORK/root/lattix-backend.bak" ]] || { echo "FAIL: backup removed on fail-closed"; exit 1; }

echo ">> 用例 5: 新 schema 已升高 → fail-closed 拒绝回滚"
DB="$WORK/case5.db"
make_db "$DB" 43
setup_root
run_rollback "$DB" 42 1
if [[ "$STATUS" -eq 0 || "$OUT" != *"fail-closed"* || "$OUT" != *"42"* || "$OUT" != *"43"* ]]; then
    echo "FAIL: expected schema-increased fail-closed, status=$STATUS out=$OUT"; exit 1
fi
[[ "$(cat "$WORK/root/lattix-backend")" == "new-binary" ]] || { echo "FAIL: binary rolled back on schema upgrade"; exit 1; }

echo ">> 用例 6: 无法读取当前 schema（非空 WAL 且无读取工具）→ fail-closed 拒绝回滚"
DB="$WORK/wal-rollback.db"
python3 - "$DB" <<'PY'
import sys
header = bytearray(100)
header[60:64] = (42).to_bytes(4, "big")
open(sys.argv[1], "wb").write(header)
PY
printf 'wal' >"${DB}-wal"
setup_root
: >"$WORK/systemctl.log"
set +e
OUT="$(
    PATH="$WORK/harness-bin:$WORK/no-tools-bin" SYSTEMCTL_LOG="$WORK/systemctl.log" \
    FUNCS_FILE="$WORK/latx-funcs.sh" \
    BACKEND="$WORK/root/lattix-backend" INSTALL_ROOT="$WORK/root" \
    UNIT="lattix-panel" DB_PATH="$DB" \
    /bin/bash "$WORK/harness.sh" rollback_panel_update "simulated failure" "42" "1" 2>&1
)"
STATUS=$?
set -e
if [[ "$STATUS" -eq 0 || "$OUT" != *"fail-closed"* ]]; then
    echo "FAIL: WAL unreadable should fail-closed, status=$STATUS out=$OUT"; exit 1
fi
[[ "$(cat "$WORK/root/lattix-backend")" == "new-binary" ]] || { echo "FAIL: binary rolled back with unverifiable WAL"; exit 1; }

echo ">> 用例 7: schema 未升高 → 正常回滚并重启"
DB="$WORK/case7.db"
make_db "$DB" 42
setup_root
run_rollback "$DB" 42 1
if [[ "$STATUS" -eq 0 || "$OUT" != *"已回滚"* ]]; then
    echo "FAIL: expected rollback, status=$STATUS out=$OUT"; exit 1
fi
[[ "$(cat "$WORK/root/lattix-backend")" == "old-binary" ]] || { echo "FAIL: binary not rolled back"; exit 1; }
[[ "$(cat "$WORK/root/latx")" == "old-latx" ]] || { echo "FAIL: latx not rolled back"; exit 1; }
grep -q "restart lattix-panel" "$WORK/systemctl.log" || { echo "FAIL: systemctl restart not called"; exit 1; }

echo "PASS: latx schema guard"
