#!/usr/bin/env bash
# 阶段 2 apply 流水线端到端验收（实施计划 2.6，设计文档 §6/§7）：
#   apply_node（含热操作失败的重启兜底）→ 节点 active + realized_config →
#   真实面板 API 创建/分配/解除分配用户与节点 → 权威 SyncClients 零重启热操作
#   （其他有效身份保留、xray PID 不变）→ 真实 API 热删除节点/端口释放 →
#   非法模板 → 节点 failed + 错误详情 → 修复重试 → dest fallback。
# 管理 API 均为 RPC 信封：写操作需 Idempotency-Key 与 X-CSRF-Token。
# 依赖：python3、curl、openssl、本机 xray 二进制（默认 ~/.cache/lattix-dev/xray-core/xray，XRAY_BIN 可覆盖）。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
WORK="$(mktemp -d)"
XRAY_BIN="${XRAY_BIN:-$HOME/.cache/lattix-dev/xray-core/xray}"
[[ -x "$XRAY_BIN" ]] || { echo "xray 不存在: $XRAY_BIN"; exit 1; }

ADDR="127.0.0.1:18098"
API="127.0.0.1:14200"
XRAY_CONFIG="$WORK/xray-config.json"
JAR="$WORK/cookies.txt"
CSRF=""

cleanup() {
    kill ${BPID:-} ${APID:-} 2>/dev/null || true
    pkill -f "xray run -config $XRAY_CONFIG" 2>/dev/null || true
    wait 2>/dev/null || true
    rm -rf "$WORK"
}
trap cleanup EXIT

echo ">> build"
(cd "$ROOT" && go build -o "$WORK/backend" ./src/backend/cmd/backend && go build -o "$WORK/agent" ./src/agent/cmd/agent)

db() { python3 - "$WORK/lattix.db" "$1" <<'PY'
import sqlite3, sys
con = sqlite3.connect(sys.argv[1])
cur = con.execute(sys.argv[2])
con.commit()
for row in cur: print("|".join("" if c is None else str(c) for c in row))
PY
}

# rpc_raw <method> <path> [body]
rpc_raw() {
    local method="$1" path="$2" body="${3:-}"
    local args=(-sS -b "$JAR" -c "$JAR" -X "$method" -H "Origin: http://$ADDR")
    if [[ "$method" == "POST" ]]; then
        [[ -n "$body" ]] || body='{}'
        args+=(-H 'Content-Type: application/json' -H "Idempotency-Key: $(openssl rand -hex 16)" -d "$body")
        [[ -z "$CSRF" ]] || args+=(-H "X-CSRF-Token: $CSRF")
    fi
    curl "${args[@]}" "http://$ADDR$path"
}

# rpc_data：解包 RPC 信封输出 data。
rpc_data() {
    rpc_raw "$@" | python3 -c '
import json,sys
value=json.load(sys.stdin)
if value["code"] not in ("OK","ACCEPTED"):
    raise SystemExit(f"RPC failed: {value}")
print(json.dumps(value["data"], separators=(",",":")))
'
}

# wait_cmd <id>：轮询命令进入终态（acked/failed），输出状态。
wait_cmd() {
    for _ in $(seq 1 40); do
        s="$(db "SELECT status FROM commands WHERE id=$1")"
        case "$s" in acked|failed) echo "$s"; return 0;; esac
        sleep 0.5
    done
    echo "TIMEOUT"; return 1
}

# wait_node <id> <status> [tries]：轮询节点状态。命令 acked 与 apply_result 回写节点
# 状态之间有一个很短的窗口，直接读取会偶发 applying，故按目标状态轮询。
wait_node() {
    for _ in $(seq 1 "${3:-40}"); do
        [[ "$(db "SELECT status FROM nodes WHERE id=$1")" == "$2" ]] && return 0
        sleep 0.1
    done
    return 1
}

port_open() { python3 -c "import socket,sys; s=socket.socket(); sys.exit(0 if s.connect_ex(('127.0.0.1', int(sys.argv[1])))==0 else 1)" "$1"; }

xray_pid() { pgrep -f "xray run -config $XRAY_CONFIG" | head -1; }

start_agent() {
    "$WORK/agent" -panel "ws://$ADDR/api/agent/ws" -token "$BOOTSTRAP" -state "$WORK/agent.state.json" \
        -settings "$WORK/agent.settings.json" \
        -xray-bin "$XRAY_BIN" -xray-config "$XRAY_CONFIG" -xray-api "$API" -xray-runner exec \
        >"$WORK/agent.log" 2>&1 &
    APID=$!
    sleep 1.5
}

# bounce_agent：重启 agent 触发补发（等价于面板侧离线队列重连补发路径）。
bounce_agent() { kill $APID 2>/dev/null || true; wait $APID 2>/dev/null || true; start_agent; }

enqueue() { # <type> <data-json>
    python3 - "$WORK/lattix.db" "$1" "$2" <<'PY'
import sqlite3, sys, secrets
con = sqlite3.connect(sys.argv[1])
cur = con.execute("INSERT INTO commands (request_id, trace_id, server_id, type, data) VALUES (?, ?, 1, ?, ?)",
    (secrets.token_hex(16), secrets.token_hex(16), sys.argv[2], sys.argv[3]))
con.commit(); print(cur.lastrowid)
PY
}

TMPL='{
  "tag": "{{TAG}}",
  "protocol": "vless",
  "port": "{{PORT}}",
  "settings": {"clients": "{{CLIENTS}}", "decryption": "none"},
  "streamSettings": {
    "network": "tcp",
    "security": "reality",
    "realitySettings": {
      "show": false,
      "dest": "dl.google.com:443",
      "xver": 0,
      "serverNames": ["dl.google.com"],
      "privateKey": "{{PRIVATE_KEY}}",
      "shortIds": ["0123456789abcdef"]
    }
  },
  "sniffing": {"enabled": true, "destOverride": ["http", "tls", "quic"]}
}'

U1="$(python3 -c 'import uuid;print(uuid.uuid4())')"
U2="$(python3 -c 'import uuid;print(uuid.uuid4())')"
U3="$(python3 -c 'import uuid;print(uuid.uuid4())')"

echo ">> start backend & seed (real panel APIs)"
"$WORK/backend" -addr "$ADDR" -db "$WORK/lattix.db" >"$WORK/backend.log" 2>&1 &
BPID=$!
for _ in $(seq 1 30); do curl -fsS "http://$ADDR/readyz" >/dev/null 2>&1 && break; sleep 0.2; done

LOGIN="$(rpc_data POST /api/auth/login '{"username":"admin","password":"lattix-admin"}')"
CSRF="$(python3 -c 'import json,sys;print(json.loads(sys.argv[1])["csrf_token"])' "$LOGIN")"
SRV="$(rpc_data POST /api/server/create '{"country_code":"US","location":"Test","alias":"dev01","address":"127.0.0.1"}')"
BOOTSTRAP="$(python3 -c 'import json,sys;print(json.loads(sys.argv[1])["bootstrap_token"])' "$SRV")"

max_cmd_id() { db "SELECT COALESCE(MAX(id),0) FROM commands"; }

json_field() { python3 -c 'import json,sys;print(json.loads(sys.argv[1])[sys.argv[2]])' "$1" "$2"; }

wait_node_apply_acked() { # node_id [tries]
    local node_id="$1" tries="${2:-80}" row id status err
    for _ in $(seq 1 "$tries"); do
        row="$(db "SELECT id || '|' || status || '|' || COALESCE(error,'') FROM commands
            WHERE type='node.apply' AND json_extract(data,'$.node_id')=$node_id ORDER BY id DESC LIMIT 1")"
        if [[ -n "$row" ]]; then
            IFS='|' read -r id status err <<< "$row"
            if [[ "$status" == "acked" ]]; then echo "$id"; return 0; fi
            if [[ "$status" == "failed" ]]; then echo "node.apply $node_id failed: $err" >&2; return 1; fi
        fi
        sleep 0.25
    done
    echo "TIMEOUT waiting node.apply $node_id acked" >&2; return 1
}

wait_sync_acked_since() { # last_cmd_id [tries]
    local last="$1" tries="${2:-80}" row id status err
    for _ in $(seq 1 "$tries"); do
        row="$(db "SELECT id || '|' || status || '|' || COALESCE(error,'') FROM commands
            WHERE id > $last AND type='user.add' AND json_extract(data,'$.sync_clients')=1
            ORDER BY id DESC LIMIT 1")"
        if [[ -n "$row" ]]; then
            IFS='|' read -r id status err <<< "$row"
            if [[ "$status" == "acked" ]]; then echo "$id"; return 0; fi
            if [[ "$status" == "failed" ]]; then echo "authoritative sync $id failed: $err" >&2; return 1; fi
        fi
        sleep 0.25
    done
    echo "TIMEOUT waiting authoritative sync acked since $last" >&2; return 1
}

wait_type_cmd_acked_since() { # last_cmd_id type [tries]
    local last="$1" typ="$2" tries="${3:-80}" row id status err
    for _ in $(seq 1 "$tries"); do
        row="$(db "SELECT id || '|' || status || '|' || COALESCE(error,'') FROM commands
            WHERE id > $last AND type='$typ' ORDER BY id DESC LIMIT 1")"
        if [[ -n "$row" ]]; then
            IFS='|' read -r id status err <<< "$row"
            if [[ "$status" == "acked" ]]; then echo "$id"; return 0; fi
            if [[ "$status" == "failed" ]]; then echo "$typ $id failed: $err" >&2; return 1; fi
        fi
        sleep 0.25
    done
    echo "TIMEOUT waiting $typ acked since $last" >&2; return 1
}

config_client_emails() { # node_id -> one email per line
    python3 - "$XRAY_CONFIG" "$1" <<'PY'
import json, sys
cfg = json.load(open(sys.argv[1]))
for ib in cfg.get("inbounds", []):
    if ib.get("tag") == f"node_{sys.argv[2]}":
        for client in ib.get("settings", {}).get("clients", []) or []:
            email = client.get("email") or client.get("id") or ""
            if email:
                print(email)
PY
}

wait_config_user() { # node_id uuid present|absent [tries]
    local node_id="$1" uuid="$2" want="$3" tries="${4:-60}" found
    for _ in $(seq 1 "$tries"); do
        found=false
        while IFS= read -r email; do [[ "$email" == "$uuid" ]] && found=true; done < <(config_client_emails "$node_id")
        [[ "$want" == "present" && "$found" == "true" ]] && return 0
        [[ "$want" == "absent" && "$found" == "false" ]] && return 0
        sleep 0.25
    done
    echo "FAIL: node $node_id user $uuid not $want (config emails=$(config_client_emails "$node_id" | tr '\n' ','))" >&2
    return 1
}

assert_pid_unchanged() { # label
    local now
    now="$(xray_pid || true)"
    [[ -n "$XPID" && "$now" == "$XPID" ]] || { echo "FAIL: xray PID changed after $1 (${XPID:-none} → ${now:-none})"; tail -80 "$WORK/agent.log"; exit 1; }
}

# 真实节点创建：Agent 尚未启动，apply_node 先入队，随后启动 Agent 走重连补发；
# 再通过真实用户创建/授权 API 让面板生成权威 SyncClients（不直接写入 user.add/remove）。
PRE_NODE_CMD="$(max_cmd_id)"
NODE_JSON="$(rpc_data POST /api/node/create '{"server_id":1,"name":"xray-vless","protocol":"vless"}')"
NODE_ID="$(json_field "$NODE_JSON" id)"
U1_JSON="$(rpc_data POST /api/user/create '{"name":"xray-u1"}')"
U2_JSON="$(rpc_data POST /api/user/create '{"name":"xray-u2"}')"
UID1="$(json_field "$U1_JSON" id)"; UUID1="$(json_field "$U1_JSON" uuid)"
UID2="$(json_field "$U2_JSON" id)"; UUID2="$(json_field "$U2_JSON" uuid)"
rpc_data POST /api/user/set-nodes "{\"user_id\":$UID1,\"node_ids\":[$NODE_ID]}" >/dev/null
rpc_data POST /api/user/set-nodes "{\"user_id\":$UID2,\"node_ids\":[$NODE_ID]}" >/dev/null

echo ">> apply_node（agent 未启动时入队，走重连补发；权威 SyncClients 补齐授权用户）"
start_agent
wait_node "$NODE_ID" active 80 || { echo "FAIL: 节点未 active"; cat "$WORK/agent.log"; exit 1; }
wait_node_apply_acked "$NODE_ID" >/dev/null || { echo "FAIL: apply_node 未成功"; cat "$WORK/agent.log"; exit 1; }
wait_sync_acked_since "$PRE_NODE_CMD" >/dev/null || { echo "FAIL: 初始权威同步未成功"; cat "$WORK/agent.log"; exit 1; }
wait_config_user "$NODE_ID" "$UUID1" present || exit 1
wait_config_user "$NODE_ID" "$UUID2" present || exit 1
NODE_ROW="$(db "SELECT status || '|' || COALESCE(realized_config, '') FROM nodes WHERE id=$NODE_ID")"
[[ "$NODE_ROW" == active\|* ]] || { echo "FAIL: 节点未 active: $NODE_ROW"; cat "$WORK/agent.log"; exit 1; }
REALIZED="$NODE_ROW"
PORT="$(python3 -c 'import json,sys;print(json.loads(sys.argv[1].split("|",1)[1])["port"])' "$REALIZED")"
PUBKEY="$(python3 -c 'import json,sys;print(json.loads(sys.argv[1].split("|",1)[1])["public_key"])' "$REALIZED")"
[[ "$PORT" -gt 0 && -n "$PUBKEY" ]] || { echo "FAIL: realized_config 不完整: $REALIZED"; exit 1; }
port_open "$PORT" && echo "OK: 节点 active，端口 $PORT 监听中，public_key 已上报，初始授权用户已下发" || { echo "FAIL: 端口 $PORT 未监听"; exit 1; }
XPID="$(xray_pid)"; [[ -n "$XPID" ]] || { echo "FAIL: xray 未运行"; exit 1; }

echo ">> 分配新用户（真实 API → 权威 SyncClients 零重启热加；保留既有 U1/U2）"
LAST_CMD="$(max_cmd_id)"
U3_JSON="$(rpc_data POST /api/user/create '{"name":"xray-u3"}')"
UID3="$(json_field "$U3_JSON" id)"; UUID3="$(json_field "$U3_JSON" uuid)"
rpc_data POST /api/user/set-nodes "{\"user_id\":$UID3,\"node_ids\":[$NODE_ID]}" >/dev/null
SYNC3="$(wait_sync_acked_since "$LAST_CMD")" || { echo "FAIL: add_user 权威同步未成功"; cat "$WORK/agent.log"; exit 1; }
wait_config_user "$NODE_ID" "$UUID3" present || { echo "FAIL: 新用户未写入目标节点配置"; exit 1; }
wait_config_user "$NODE_ID" "$UUID1" present || exit 1
wait_config_user "$NODE_ID" "$UUID2" present || exit 1
assert_pid_unchanged "add user"
echo "OK: 用户经真实授权/权威同步热加入（sync cmd ${SYNC3}），其他身份保留，xray 未重启（PID ${XPID}）"

echo ">> 解除分配新用户（真实 API → 权威 SyncClients 零重启热移除；保留既有 U1/U2）"
LAST_CMD="$(max_cmd_id)"
rpc_data POST /api/user/set-nodes "{\"user_id\":$UID3,\"node_ids\":[]}" >/dev/null
SYNC4="$(wait_sync_acked_since "$LAST_CMD")" || { echo "FAIL: remove_user 权威同步未成功"; cat "$WORK/agent.log"; exit 1; }
wait_config_user "$NODE_ID" "$UUID3" absent || { echo "FAIL: 解除分配用户仍在目标节点配置"; exit 1; }
wait_config_user "$NODE_ID" "$UUID1" present || exit 1
wait_config_user "$NODE_ID" "$UUID2" present || exit 1
assert_pid_unchanged "remove user"
echo "OK: 用户经真实解除分配/权威同步热移除（sync cmd ${SYNC4}），其他身份保留，xray 未重启"

echo ">> 热删除节点（真实 API → node.remove 热摘除 inbound，端口释放、PID 不变）"
LAST_CMD="$(max_cmd_id)"
rpc_data POST /api/node/delete "{\"node_id\":$NODE_ID}" >/dev/null
REMOVE_CMD="$(wait_type_cmd_acked_since "$LAST_CMD" "node.remove")" || { echo "FAIL: remove_node 未成功"; cat "$WORK/agent.log"; exit 1; }
if grep -q "node_${NODE_ID}" "$XRAY_CONFIG"; then echo "FAIL: config 中仍有 node_${NODE_ID}"; exit 1; fi
if port_open "$PORT"; then echo "FAIL: 端口 $PORT 仍监听"; echo "--- agent.log"; cat "$WORK/agent.log"; echo "--- xray 进程"; pgrep -af xray | head -5; exit 1; fi
assert_pid_unchanged "node hot delete"
echo "OK: 节点热删除（remove cmd ${REMOVE_CMD}），端口 $PORT 已释放，xray 未重启"

echo ">> 非法模板 → failed + 错误详情"
BADTMPL='{"tag":"{{TAG}}","protocol":"bogus3","port":"{{PORT}}","settings":{"clients":"{{CLIENTS}}"}}'
python3 - "$WORK/lattix.db" "$BADTMPL" <<'PY'
import json, sqlite3, sys, secrets
con = sqlite3.connect(sys.argv[1])
con.execute("INSERT INTO nodes (id, server_id, config_template, status) VALUES (2, 1, ?, 'applying')", (sys.argv[2],))
payload = {"node_id": 2, "config": {"protocol": "vless", "port": 0, "template": json.loads(sys.argv[2])}, "user_uuids": []}
con.execute("INSERT INTO commands (request_id, trace_id, server_id, type, data) VALUES (?, ?, 1, 'node.apply', ?)",
    (secrets.token_hex(16), secrets.token_hex(16), json.dumps(payload)))
con.commit()
PY
bounce_agent
sleep 2
NODE2="$(db "SELECT status || '|' || COALESCE(error, '') FROM nodes WHERE id=2")"
[[ "$NODE2" == failed\|*校验* ]] && echo "OK: 非法模板被拒，错误详情已上报" || { echo "FAIL: node2=$NODE2"; cat "$WORK/agent.log"; exit 1; }

echo ">> 修复条件后 node/retry → 重新下发 active（§6 重试按钮）"
python3 - "$WORK/lattix.db" "$TMPL" <<'PY'
import json, sqlite3, sys
vc = {"protocol": "vless", "port": 0, "template": json.loads(sys.argv[2])}
con = sqlite3.connect(sys.argv[1])
con.execute("UPDATE nodes SET config_template=? WHERE id=2", (json.dumps(vc),))
con.commit()
PY
rpc_data POST /api/node/retry '{"node_id":2}' >/dev/null
NODE2=""
for _ in $(seq 1 30); do
    NODE2="$(db "SELECT status FROM nodes WHERE id=2")"
    [[ "$NODE2" == "active" || "$NODE2" == "failed" ]] && break
    sleep 1
done
[[ "$NODE2" == "active" ]] && echo "OK: failed 节点修复条件后重试 active" \
    || { echo "FAIL: 重试后 node2=$NODE2 $(db "SELECT COALESCE(error,'') FROM nodes WHERE id=2")"; tail -5 "$WORK/agent.log" | grep -v "accepted tcp"; exit 1; }

echo ">> dest 不可达 → 白名单 fallback（§6 预检）"
python3 - "$WORK/lattix.db" <<'PY'
import json, sqlite3, sys, secrets
tmpl = {"tag":"{{TAG}}","protocol":"vless","port":"{{PORT}}","settings":{"clients":"{{CLIENTS}}","decryption":"none"},"streamSettings":{"network":"tcp","security":"reality","realitySettings":{"show":False,"dest":"192.0.2.1:443","xver":0,"serverNames":["192.0.2.1"],"privateKey":"{{PRIVATE_KEY}}","shortIds":["0123456789abcdef"]}},"sniffing":{"enabled":True,"destOverride":["http","tls","quic"]}}
con = sqlite3.connect(sys.argv[1])
con.execute("INSERT INTO nodes (id, server_id, config_template, status) VALUES (3, 1, ?, 'applying')", (json.dumps(tmpl),))
payload = {"node_id":3,"config":{"protocol":"vless","port":0,"template":tmpl},"user_uuids":[],"dest_candidates":["dl.google.com:443"]}
cur = con.execute("INSERT INTO commands (request_id, trace_id, server_id, type, data) VALUES (?, ?, 1, 'node.apply', ?)",
    (secrets.token_hex(16), secrets.token_hex(16), json.dumps(payload)))
con.commit(); print(cur.lastrowid)
PY
bounce_agent
NODE3="$(db "SELECT status || '|' || COALESCE(realized_config,'') FROM nodes WHERE id=3")"
for _ in $(seq 1 20); do [[ "$NODE3" == active\|* ]] && break; sleep 1; NODE3="$(db "SELECT status || '|' || COALESCE(realized_config,'') FROM nodes WHERE id=3")"; done
[[ "$NODE3" == active\|*dl.google.com* ]] \
    && echo "OK: dest 不可达时 fallback 到白名单候选" \
    || { echo "FAIL: node3=$NODE3"; tail -5 "$WORK/agent.log" | grep -v "accepted tcp"; exit 1; }

echo "E2E-XRAY PASS"
