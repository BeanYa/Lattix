#!/usr/bin/env bash
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
WORK="$(mktemp -d /tmp/lattix-device-int.XXXXXX)"
XRAY_BIN="${XRAY_BIN:-$HOME/.cache/lattix-dev/xray-core/xray}"
[[ -x "$XRAY_BIN" ]] || { echo "xray missing: $XRAY_BIN"; exit 1; }
ADDR="127.0.0.1:18198"
API="127.0.0.1:14201"
TARGET_PORT=18099
CLIENT_API_PORT=18081
NODE_PORT=18443
LANIP="$( (ip -4 -o addr show scope global 2>/dev/null || true) | awk '{split($4,a,"/"); if (a[1] !~ /^198\.18\./) {print a[1]; exit}}')"
[[ -n "$LANIP" ]] || LANIP="$(ifconfig 2>/dev/null | awk '/inet / && $2!="127.0.0.1" && $2!~/^198\.18\./ {print $2; exit}')"
[[ -n "$LANIP" ]] || LANIP="$(python3 -c 'import socket
for info in socket.getaddrinfo(socket.gethostname(), None, socket.AF_INET):
    ip=info[4][0]
    if not ip.startswith("127.") and not ip.startswith("198.18."):
        print(ip); break')"
[[ -n "$LANIP" ]] || { echo "no LAN IP"; exit 1; }
XRAY_CONFIG="$WORK/xray-config.json"
CLIENT_CONFIG="$WORK/client-config.json"
LEGACY_CLIENT_CONFIG="$WORK/legacy-client-config.json"
JAR="$WORK/cookies.txt"
CSRF=""

cleanup() {
  set +e
  exec 2>/dev/null
  kill ${BPID:-} ${APID:-} ${CLIENT_PID:-} ${LEGACY_CLIENT_PID:-} ${HTTP_PID:-} ${HOLD_PID:-} ${HOLD2_PID:-} ${LEGACY_HOLD_PID:-} 2>/dev/null
  pkill -f "xray run -config $CLIENT_CONFIG" 2>/dev/null
  pkill -f "xray run -config $LEGACY_CLIENT_CONFIG" 2>/dev/null
  pkill -f "xray run -config $XRAY_CONFIG" 2>/dev/null
  wait 2>/dev/null
  rm -rf "$WORK"
  exit 0
}
trap cleanup EXIT

echo ">> build"
(cd "$ROOT" && GOCACHE=/tmp/lattix-go-cache go build -o "$WORK/backend" ./src/backend/cmd/backend && GOCACHE=/tmp/lattix-go-cache go build -o "$WORK/agent" ./src/agent/cmd/agent)

db() { python3 - "$WORK/lattix.db" "$1" <<'PY'
import sqlite3, sys
con = sqlite3.connect(sys.argv[1])
cur = con.execute(sys.argv[2])
con.commit()
for row in cur: print("|".join("" if c is None else str(c) for c in row))
PY
}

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
rpc_data() {
  rpc_raw "$@" | python3 -c '
import json,sys
value=json.load(sys.stdin)
if value["code"] not in ("OK","ACCEPTED"):
    raise SystemExit(f"RPC failed: {value}")
print(json.dumps(value["data"], separators=(",",":")))
'
}
json_field() { python3 -c 'import json,sys;print(json.loads(sys.argv[1])[sys.argv[2]])' "$1" "$2"; }
wait_cmd() {
  for _ in $(seq 1 60); do
    s="$(db "SELECT status FROM commands WHERE id=$1")"
    case "$s" in acked|failed) echo "$s"; return 0;; esac
    sleep 0.25
  done
  echo TIMEOUT; return 1
}
wait_node() {
  for _ in $(seq 1 80); do
    [[ "$(db "SELECT status FROM nodes WHERE id=$1")" == "$2" ]] && return 0
    sleep 0.25
  done
  return 1
}
latest_cmd() { db "SELECT COALESCE(MAX(id),0) FROM commands WHERE type='$1' AND server_id=1"; }

echo ">> start backend"
"$WORK/backend" -addr "$ADDR" -db "$WORK/lattix.db" -admin-pass lattix-admin >"$WORK/backend.log" 2>&1 &
BPID=$!
for _ in $(seq 1 40); do curl -fsS "http://$ADDR/readyz" >/dev/null 2>&1 && break; sleep 0.2; done
LOGIN="$(rpc_data POST /api/auth/login '{"username":"admin","password":"lattix-admin"}')"
CSRF="$(json_field "$LOGIN" csrf_token)"

# fast telemetry for the isolated test
python3 - "$WORK/lattix.db" <<'PY'
import sqlite3, sys, json
con = sqlite3.connect(sys.argv[1])
value = json.dumps({"revision":1,"reconnect":{"mode":"infinite","max_retries":10},"telemetry":{"interval_seconds":10},"drift_detection":{"interval_seconds":15}})
con.execute("INSERT INTO settings(key,value) VALUES('agent_settings',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", (value,))
con.commit()
PY

echo ">> create server & node via API"
SRV="$(rpc_data POST /api/server/create "{\"country_code\":\"US\",\"location\":\"Lab\",\"alias\":\"lab-node\",\"address\":\"$LANIP\"}")"
BOOTSTRAP="$(json_field "$SRV" bootstrap_token)"
NODE="$(rpc_data POST /api/node/create "{\"server_id\":1,\"name\":\"lab-vless\",\"protocol\":\"vless\",\"port\":$NODE_PORT,\"security\":\"none\",\"network\":\"tcp\",\"flow\":\"none\",\"encryption\":\"x25519\"}")"
NODE_ID="$(json_field "$NODE" id)"

echo ">> start agent"
"$WORK/agent" -panel "ws://$ADDR/api/agent/ws" -token "$BOOTSTRAP" -state "$WORK/agent.state.json" \
  -settings "$WORK/agent.settings.json" -xray-bin "$XRAY_BIN" -xray-config "$XRAY_CONFIG" -xray-api "$API" -xray-runner exec \
  >"$WORK/agent.log" 2>&1 &
APID=$!
wait_node "$NODE_ID" active || { echo "node not active"; cat "$WORK/agent.log"; cat "$WORK/backend.log"; exit 1; }
echo "OK node active"

echo ">> create user with node"
USER_JSON="$(rpc_data POST /api/user/create "{\"name\":\"lab-user\",\"node_ids\":[$NODE_ID]}")"
USER_ID="$(json_field "$USER_JSON" id)"
USER_TOKEN="$(json_field "$USER_JSON" sub_token)"
USER_UUID="$(json_field "$USER_JSON" uuid)"
# wait for legacy add_user fanout ack
for _ in $(seq 1 40); do grep -q "$USER_UUID" "$XRAY_CONFIG" && break; sleep 0.25; done
grep -q "$USER_UUID" "$XRAY_CONFIG" && echo "OK legacy user credential on node" || { echo "legacy credential missing"; cat "$WORK/agent.log"; exit 1; }

echo ">> create device"
DEV_JSON="$(rpc_data POST /api/user/device/create "{\"user_id\":$USER_ID,\"name\":\"实拍设备\"}")"
DEV_ID="$(json_field "$DEV_JSON" id)"
DEV_PUBLIC="$(json_field "$DEV_JSON" public_id)"
DEV_URL="$(json_field "$DEV_JSON" sub_url)"
DEV_TOKEN="${DEV_URL##*/}"
echo "device id=$DEV_ID public=$DEV_PUBLIC token_len=${#DEV_TOKEN}"
# wait device credential in node config
for _ in $(seq 1 60); do grep -q "device:$DEV_PUBLIC" "$XRAY_CONFIG" && break; sleep 0.25; done
grep -q "device:$DEV_PUBLIC" "$XRAY_CONFIG" || { echo "device credential not hot-added"; tail -80 "$WORK/agent.log"; exit 1; }
echo "OK device credential on node"
python3 - "$XRAY_CONFIG" "$DEV_PUBLIC" <<'PY'
import json,sys
cfg=json.load(open(sys.argv[1]))
found=False
for ib in cfg.get("inbounds",[]):
    for c in (ib.get("settings") or {}).get("clients",[]):
        if c.get("email")=="device:"+sys.argv[2]:
            assert c.get("id") and c.get("id") != c.get("email"), c
            found=True
assert found, "device client entry missing"
print("OK xray config has separate device credential id and email identity")
PY

echo ">> fetch device subscription"
DEV_SUB="$(curl -fsS "http://$ADDR/d/$DEV_TOKEN?format=links")"
DEV_LINK="$(python3 -c 'import base64,sys;print(base64.b64decode(sys.argv[1]).decode().strip().splitlines()[0])' "$DEV_SUB")"
echo "device link protocol: ${DEV_LINK%%://*}"
python3 - "$DEV_LINK" >"$WORK/device-link.env" <<'PY'
import sys, urllib.parse
link=sys.argv[1]
assert link.startswith("vless://")
rest=link[len("vless://"):]
cred, rest=rest.split("@",1)
hostport, rest=rest.split("?",1)
host, port = hostport.rsplit(":",1)
query = dict(urllib.parse.parse_qsl(rest.split("#",1)[0]))
assert cred != "", "missing credential"
print(f"DEV_CRED={cred}")
print(f"DEV_HOST={host}")
print(f"DEV_PORT={port}")
print(f"DEV_ENC={query.get('encryption','none')}")
PY
source "$WORK/device-link.env"
echo "device link host=$DEV_HOST port=$DEV_PORT cred_len=${#DEV_CRED}"
LEGACY_SUB="$(curl -fsS "http://$ADDR/sub/$USER_TOKEN?format=links")"
LEGACY_LINK="$(python3 -c 'import base64,sys;print(base64.b64decode(sys.argv[1]).decode().strip().splitlines()[0])' "$LEGACY_SUB")"
python3 - "$LEGACY_LINK" >>"$WORK/device-link.env" <<'PY'
import sys, urllib.parse
link=sys.argv[1]
rest=link[len("vless://"):]
cred, rest=rest.split("@",1)
hostport, rest=rest.split("?",1)
host, port = hostport.rsplit(":",1)
query = dict(urllib.parse.parse_qsl(rest.split("#",1)[0]))
print(f"LEGACY_CRED={cred}")
print(f"LEGACY_HOST={host}")
print(f"LEGACY_PORT={port}")
print(f"LEGACY_ENC={query.get('encryption','none')}")
PY
source "$WORK/device-link.env"
echo "legacy link host=$LEGACY_HOST port=$LEGACY_PORT"
[[ "$DEV_CRED" != "$LEGACY_CRED" ]] || { echo "device credential equals legacy"; exit 1; }
[[ "$DEV_SUB" != *"$USER_TOKEN"* ]] || { echo "device sub leaked main token"; exit 1; }

cat > "$CLIENT_CONFIG" <<JSON
{"log":{"loglevel":"warning"},"inbounds":[{"listen":"127.0.0.1","port":$CLIENT_API_PORT,"protocol":"socks","settings":{"auth":"noauth","udp":false}}],"outbounds":[{"protocol":"vless","settings":{"vnext":[{"address":"$DEV_HOST","port":$DEV_PORT,"users":[{"id":"$DEV_CRED","encryption":"$DEV_ENC"}]}]},"streamSettings":{"network":"tcp","security":"none"}}]}
JSON
cat > "$LEGACY_CLIENT_CONFIG" <<JSON
{"log":{"loglevel":"warning"},"inbounds":[{"listen":"127.0.0.1","port":$((CLIENT_API_PORT+1)),"protocol":"socks","settings":{"auth":"noauth","udp":false}}],"outbounds":[{"protocol":"vless","settings":{"vnext":[{"address":"$LEGACY_HOST","port":$LEGACY_PORT,"users":[{"id":"$LEGACY_CRED","encryption":"$LEGACY_ENC"}]}]},"streamSettings":{"network":"tcp","security":"none"}}]}
JSON

echo ">> start target TCP server and xray clients"
python3 - "$TARGET_PORT" >"$WORK/http.log" 2>&1 <<'PY' &
import socket, sys, threading, time
port=int(sys.argv[1])
s=socket.socket(); s.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1); s.bind(("127.0.0.1",port)); s.listen(16)
def handle(c):
    try:
        c.settimeout(90)
        while True:
            data=c.recv(4096)
            if not data: break
            c.sendall(b"pong:"+data)
    except Exception:
        pass
    finally:
        c.close()
while True:
    c,_=s.accept()
    threading.Thread(target=handle,args=(c,),daemon=True).start()
PY
HTTP_PID=$!
"$XRAY_BIN" run -config "$CLIENT_CONFIG" >"$WORK/client.log" 2>&1 &
CLIENT_PID=$!
"$XRAY_BIN" run -config "$LEGACY_CLIENT_CONFIG" >"$WORK/legacy-client.log" 2>&1 &
LEGACY_CLIENT_PID=$!
sleep 1

# hold a persistent device connection (SOCKS5 -> target) and periodically send bytes
python3 - "$CLIENT_API_PORT" "$TARGET_PORT" >"$WORK/hold.log" 2>&1 <<'PY' &
import socket, sys, time, struct
proxy_port=int(sys.argv[1]); target_port=int(sys.argv[2])
s=socket.create_connection(("127.0.0.1",proxy_port), timeout=5)
s.sendall(b"\x05\x01\x00"); assert s.recv(2)==b"\x05\x00"
host=b"127.0.0.1"; s.sendall(b"\x05\x01\x00\x01"+socket.inet_aton(host.decode())+struct.pack("!H",target_port))
rep=s.recv(10); assert rep[1]==0, rep
for _ in range(300):
    s.sendall(b"device-ping")
    _=s.recv(4096)
    time.sleep(0.4)
s.close()
PY
HOLD_PID=$!
disown $HOLD_PID 2>/dev/null || true
# hold a persistent legacy connection (same source IP; legacy subscription identity)
python3 - "$((CLIENT_API_PORT+1))" "$TARGET_PORT" >"$WORK/hold-legacy.log" 2>&1 <<'PY' &
import socket, sys, time, struct
proxy_port=int(sys.argv[1]); target_port=int(sys.argv[2])
s=socket.create_connection(("127.0.0.1",proxy_port), timeout=5)
s.sendall(b"\x05\x01\x00"); assert s.recv(2)==b"\x05\x00"
host=b"127.0.0.1"; s.sendall(b"\x05\x01\x00\x01"+socket.inet_aton(host.decode())+struct.pack("!H",target_port))
rep=s.recv(10); assert rep[1]==0, rep
for _ in range(300):
    s.sendall(b"legacy-ping")
    _=s.recv(4096)
    time.sleep(0.4)
s.close()
PY
LEGACY_HOLD_PID=$!
disown $LEGACY_HOLD_PID 2>/dev/null || true

echo ">> wait for telemetry + online detail"
sleep 3
DETAIL=""
for _ in $(seq 1 30); do
  DETAIL="$(rpc_data GET "/api/user/online-detail?user_id=$USER_ID")"
  python3 - "$DETAIL" <<'PY' && break
import json,sys
d=json.loads(sys.argv[1])
ok=d.get("online_has_sample") and d.get("online_device_count")==1 and d.get("online_unidentified")
raise SystemExit(0 if ok else 1)
PY
  sleep 2
done
echo "$DETAIL" | python3 -c '
import json,sys
d=json.load(sys.stdin)
print("detail summary:", {k:d[k] for k in ("online_has_sample","online_ip_count","online_device_count","online_unidentified","online_unidentified_ip_count","freshness_seconds")})
assert d["online_has_sample"] is True
assert d["online_device_count"]==1, d
assert d["online_unidentified"] is True, d
assert d["online_unidentified_ip_count"]>=1, d
assert any(dev["name"]=="实拍设备" and dev["online"] is True and dev["ip_count"]>=1 for dev in d["devices"]), d["devices"]
raw=json.dumps(d, ensure_ascii=False)
assert "192.168.5.6" not in raw, "raw IP leaked"
assert "device:"+d["devices"][0]["public_id"] not in raw, "identity leaked"
assert d["devices"][0]["ips"][0]["address"].endswith(".*"), d["devices"][0]["ips"]
assert d["devices"][0]["ips"][0]["last_active_kind"] in ("active","reported"), d["devices"][0]
print("OK detail masked IP:", d["devices"][0]["ips"][0]["address"], "nodes:", d["devices"][0]["ips"][0]["nodes"])
'

echo ">> check list dual counts and no source detail"
USERS_JSON="$(rpc_data GET /api/user/list)"
python3 - "$USERS_JSON" "$USER_ID" "$USER_UUID" <<'PY'
import json,sys
users=json.loads(sys.argv[1]); uid=int(sys.argv[2]); uuid=sys.argv[3]
row=next(u for u in users if u["id"]==uid)
assert row["online_has_sample"] is True
assert row["online_ip_count"]==1 and row["online_device_count"]==1, row
assert row["online_unidentified"] is True
text=json.dumps(row, ensure_ascii=False)
assert "192.168.5.6" not in text and "实拍设备" not in text and "public_id" not in text and "device:" not in text, text
assert "ips" not in row and "devices" not in row
print("OK list dual counts:", row["online_ip_count"], row["online_device_count"], "unidentified", row["online_unidentified"])
PY

echo ">> check traffic attributed to user (and not device)"
sleep 12
TRAFFIC_JSON="$(rpc_data GET /api/user/list)"
python3 - "$TRAFFIC_JSON" "$USER_ID" <<'PY'
import json,sys
users=json.loads(sys.argv[1]); uid=int(sys.argv[2])
row=next(u for u in users if u["id"]==uid)
t=row.get("traffic") or {"up":0,"down":0}
assert t["up"]>0 and t["down"]>0, t
print("OK user traffic:", t)
PY

echo ">> revoke device and verify credential removal + link 404"
REVOKE="$(rpc_data POST /api/user/device/revoke "{\"device_id\":$DEV_ID}")"
echo "$REVOKE"
sleep 2
if grep -q "device:$DEV_PUBLIC" "$XRAY_CONFIG"; then echo "FAIL device credential still in xray config"; exit 1; fi
echo "OK device credential removed from node config"
CODE="$(curl -s -o /dev/null -w '%{http_code}' "http://$ADDR/d/$DEV_TOKEN?format=clash")"
[[ "$CODE" == "404" ]] && echo "OK revoked link 404" || { echo "FAIL revoked link code=$CODE"; exit 1; }
# close persistent device connection and confirm device no longer counted; legacy still unidentified
kill $HOLD_PID 2>/dev/null || true
# wait telemetry cycle
sleep 12
DETAIL="$(rpc_data GET "/api/user/online-detail?user_id=$USER_ID")"
echo "$DETAIL" | python3 -c '
import json,sys
d=json.load(sys.stdin)
print("after revoke:", {k:d[k] for k in ("online_has_sample","online_device_count","online_unidentified","online_unidentified_ip_count")})
assert d["online_device_count"]==0, d
assert all(dev["online"] is False for dev in d["devices"]), d["devices"]
assert d["online_unidentified"] is True and d["online_unidentified_ip_count"]>=1, d
print("OK revoked device offline; legacy connection remains unidentified")
'

echo ">> integrate complete: DEVICE-INTEGRATION PASS"
