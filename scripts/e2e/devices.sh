#!/usr/bin/env bash
# 事项 26 真实隔离端到端验收：
#   1) 非共享节点：设备 A 单独成功往返 → 仅设备流量增量 → 设备 B 同 NAT 同 IP 1 IP/2 台
#      → 旧订阅混用（未识别来源）→ 撤销 A 后原导入配置重建新连接失败、B 与旧订阅仍可传输
#      → Agent 重连不恢复已撤销身份；
#   2) 共享入口端点链路：真实连接/订阅凭据隔离/撤销后新连接失败；
#   3) 生命周期收敛：离线/派发命令丢失后解除分配、停权、删除均由 Agent 重连权威同步清除旧用户与设备凭据；
#   4) 敏感字段/日志脱敏/明文 IP 断言；trap 保留原始退出码（支持 LATX_DEVICES_E2E_FORCE_FAILURE=1 回归）。
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
WORK="$(mktemp -d /tmp/lattix-device-int.XXXXXX)"
XRAY_BIN="${XRAY_BIN:-$HOME/.cache/lattix-dev/xray-core/xray}"
[[ -x "$XRAY_BIN" ]] || { echo "xray missing: $XRAY_BIN"; exit 1; }
free_port() { python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()'; }
ADDR="127.0.0.1:$(free_port)"
API="127.0.0.1:$(free_port)"
TARGET_PORT="$(free_port)"
CLIENT_A_PORT="$(free_port)"
CLIENT_B_PORT="$(free_port)"
LEGACY_PORT="$(free_port)"
CHAIN_A_PORT="$(free_port)"
CHAIN_B_PORT="$(free_port)"
NODE_PORT="$(free_port)"
LANIP="$( (ip -4 -o addr show scope global 2>/dev/null || true) | awk '{split($4,a,"/"); if (a[1] !~ /^198\.18\./) {print a[1]; exit}}')"
[[ -n "$LANIP" ]] || LANIP="$(ifconfig 2>/dev/null | awk '/inet / && $2!="127.0.0.1" && $2!~/^198\.18\./ {print $2; exit}')"
[[ -n "$LANIP" ]] || LANIP="$(python3 -c 'import socket
for info in socket.getaddrinfo(socket.gethostname(), None, socket.AF_INET):
    ip=info[4][0]
    if not ip.startswith("127.") and not ip.startswith("198.18."):
        print(ip); break')"
[[ -n "$LANIP" ]] || { echo "no LAN IP"; exit 1; }
XRAY_CONFIG="$WORK/xray-config.json"
CLIENT_A_CONFIG="$WORK/client-a.json"
CLIENT_B_CONFIG="$WORK/client-b.json"
LEGACY_CLIENT_CONFIG="$WORK/client-legacy.json"
CHAIN_A_CONFIG="$WORK/client-chain-a.json"
CHAIN_B_CONFIG="$WORK/client-chain-b.json"
JAR="$WORK/cookies.txt"
CSRF=""

cleanup() {
  trap - EXIT
  set +e
  exec 2>/dev/null
  for pid in ${BPID:-} ${APID:-} ${CLIENT_A_PID:-} ${CLIENT_B_PID:-} ${LEGACY_CLIENT_PID:-} ${CHAIN_A_PID:-} ${CHAIN_B_PID:-} ${HTTP_PID:-} ${HOLD_A_PID:-} ${HOLD_B_PID:-} ${HOLD_LEGACY_PID:-} ${HOLD_CHAIN_B_PID:-} ${RESET_A_PID:-} ${RESET_CHAIN_A_PID:-} ${DIS_B_PID:-} ${DIS_CB_PID:-} ${DIS_LEG_PID:-} ${RES_B_PID:-} ${RES_LEG_PID:-} ${DEL_B_PID:-} ${DEL_CB_PID:-} ${DEL_LEG_PID:-}; do
    kill "$pid" 2>/dev/null
  done
  pkill -f "xray run -config $CLIENT_A_CONFIG" 2>/dev/null
  pkill -f "xray run -config $CLIENT_B_CONFIG" 2>/dev/null
  pkill -f "xray run -config $LEGACY_CLIENT_CONFIG" 2>/dev/null
  pkill -f "xray run -config $CHAIN_A_CONFIG" 2>/dev/null
  pkill -f "xray run -config $CHAIN_B_CONFIG" 2>/dev/null
  pkill -f "xray run -config $XRAY_CONFIG" 2>/dev/null
  rm -rf "$WORK"
}
trap cleanup EXIT

if [[ "${LATX_DEVICES_E2E_FORCE_FAILURE:-}" == "1" ]]; then
  echo ">> induced failure for trap exit-code regression"
  false
fi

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
rpc_code() { python3 -c 'import json,sys;print(json.load(sys.stdin)["code"])'; }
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
wait_node() {
  for _ in $(seq 1 80); do
    [[ "$(db "SELECT status FROM nodes WHERE id=$1")" == "$2" ]] && return 0
    sleep 0.25
  done
  return 1
}
wait_config_contains() { # needle [tries]
  local needle="$1" tries="${2:-80}"
  for _ in $(seq 1 "$tries"); do
    grep -Fq -- "$needle" "$XRAY_CONFIG" 2>/dev/null && return 0
    sleep 0.25
  done
  return 1
}
wait_config_absent() {
  local needle="$1" tries="${2:-80}"
  for _ in $(seq 1 "$tries"); do
    if ! grep -Fq -- "$needle" "$XRAY_CONFIG" 2>/dev/null; then return 0; fi
    sleep 0.25
  done
  return 1
}
wait_server_online() {
  for _ in $(seq 1 80); do
    local list
    list="$(rpc_data GET /api/server/list 2>/dev/null || true)"
    if [[ -n "$list" ]] && python3 - "$list" "$1" <<'PY'
import json,sys
try:
    servers=json.loads(sys.argv[1])
except Exception:
    raise SystemExit(1)
srv=next((s for s in servers if s["id"]==int(sys.argv[2])), None)
raise SystemExit(0 if srv and srv.get("connection_state")=="online" else 1)
PY
    then return 0; fi
    sleep 0.25
  done
  return 1
}
start_agent() {
  "$WORK/agent" -panel "ws://$ADDR/api/agent/ws" -token "$BOOTSTRAP" -state "$WORK/agent.state.json" \
    -settings "$WORK/agent.settings.json" -xray-bin "$XRAY_BIN" -xray-config "$XRAY_CONFIG" -xray-api "$API" -xray-runner exec \
    >>"$WORK/agent.log" 2>&1 &
  APID=$!
  disown "$APID" 2>/dev/null || true
  wait_server_online 1 || { echo "FAIL: agent did not come online"; tail -80 "$WORK/agent.log"; exit 1; }
}
stop_agent() {
  kill "${APID:-0}" 2>/dev/null || true
  sleep 0.4
  # Wait for hub to observe disconnect; do not require it for offline mutation tests.
}
wait_detail() { # ip devices unidentified unidentified_ips
  local ip="$1" dev="$2" unid="$3" uc="$4" detail=""
  for _ in $(seq 1 45); do
    detail="$(rpc_data GET "/api/user/online-detail?user_id=$USER_ID" 2>/dev/null || true)"
    if [[ -n "$detail" ]] && python3 - "$detail" "$ip" "$dev" "$unid" "$uc" <<'PY'
import json,sys
d=json.loads(sys.argv[1])
ip=int(sys.argv[2]); dev=int(sys.argv[3]); unid=sys.argv[4]=="1"; uc=int(sys.argv[5])
ok = d.get("online_has_sample") is True and d.get("online_ip_count")==ip and d.get("online_device_count")==dev and d.get("online_unidentified") is unid and d.get("online_unidentified_ip_count")==uc
raise SystemExit(0 if ok else 1)
PY
    then
      printf '%s' "$detail"
      return 0
    fi
    sleep 1
  done
  echo "FAIL: telemetry detail expectation ip=$ip devices=$dev unidentified=$unid unidentified_ips=$uc not reached" >&2
  echo "$detail" >&2
  return 1
}
user_traffic() { # prints "up down"
  rpc_data GET /api/user/list | python3 -c '
import json,sys
users=json.loads(sys.stdin.read())
uid=int(sys.argv[1])
row=next(u for u in users if u["id"]==uid)
t=row.get("traffic") or {"up":0,"down":0}
print(t["up"], t["down"])
' "$1"
}
traffic_sum() { echo $(( $1 + $2 )); }
wait_traffic_gt() { # baseline_total
  local baseline="$1" tries=30 current traffic up down
  for _ in $(seq 1 "$tries"); do
    if ! traffic="$(user_traffic "$USER_ID")"; then
      echo "FAIL: user_traffic query failed" >&2
      return 1
    fi
    read -r up down <<<"$traffic"
    current=$((up+down))
    if [[ "$current" -gt "$baseline" ]]; then
      printf '%s %s' "$up" "$down"
      return 0
    fi
    sleep 1
  done
  echo "FAIL: traffic did not increase beyond baseline $baseline" >&2
  return 1
}
read_link_env() { python3 -c '
import base64,sys,urllib.parse
raw=base64.b64decode(sys.argv[1]).decode()
needle=sys.argv[2]
for line in raw.splitlines():
    line=line.strip()
    if not line: continue
    frag=urllib.parse.unquote(line.split("#",1)[1]) if "#" in line else ""
    if needle== "" or needle in frag:
        print(line); raise SystemExit(0)
raise SystemExit(f"no link matching {needle!r} in subscription")
' "$1" "$2"; }
parse_link() { # link -> key=val lines (credential written to file to avoid argv/log; but here stdout only captured)
  python3 - "$1" <<'PY'
import sys, urllib.parse
link=sys.argv[1]
assert link.startswith("vless://"), "unsupported link"
rest=link[len("vless://"):]
cred, rest=rest.split("@",1)
hostport, rest=rest.split("?",1)
host, port = hostport.rsplit(":",1)
query=dict(urllib.parse.parse_qsl(rest.split("#",1)[0]))
print(f"LINK_CRED={cred}")
print(f"LINK_HOST={host}")
print(f"LINK_PORT={port}")
print(f"LINK_ENC={query.get('encryption','none')}")
print(f"LINK_FLOW={query.get('flow','')}")
print(f"LINK_NET={query.get('type','tcp')}")
print(f"LINK_SEC={query.get('security','none')}")
PY
}
link_to_client() { # link config socks_port
  python3 - "$1" "$2" "$3" <<'PY'
import json,sys,urllib.parse
link,out,socks=sys.argv[1],sys.argv[2],int(sys.argv[3])
assert link.startswith("vless://")
rest=link[len("vless://"):]
cred,rest=rest.split("@",1)
hostport,rest=rest.split("?",1)
host,port=hostport.rsplit(":",1)
query=dict(urllib.parse.parse_qsl(rest.split("#",1)[0]))
user={"id":cred,"encryption":query.get("encryption","none")}
flow=query.get("flow","")
if flow and flow!="none": user["flow"]=flow
stream={"network":query.get("type","tcp"),"security":query.get("security","none")}
if stream["security"]!="none":
    raise SystemExit("test client only supports security=none links")
cfg={
 "log":{"loglevel":"warning"},
 "inbounds":[{"listen":"127.0.0.1","port":socks,"protocol":"socks","settings":{"auth":"noauth","udp":False}}],
 "outbounds":[{"protocol":"vless","settings":{"vnext":[{"address":host,"port":int(port),"users":[user]}]},"streamSettings":stream}],
}
open(out,"w").write(json.dumps(cfg))
PY
}
start_xray_client() { # config logfile varname
  local cfg="$1" logfile="$2" var="$3"
  "$XRAY_BIN" run -config "$cfg" >"$logfile" 2>&1 &
  local pid=$!
  printf -v "$var" '%s' "$pid"
  disown "$pid" 2>/dev/null || true
}
kill_pid() { local pid="${1:-0}"; [[ "$pid" -gt 0 ]] && kill "$pid" 2>/dev/null || true; sleep 0.2; }
roundtrip_ok() { # socks_port payload
  python3 - "$1" "$TARGET_PORT" "$2" <<'PY'
import socket,sys,struct,time
proxy=int(sys.argv[1]); target=int(sys.argv[2]); payload=sys.argv[3].encode()
s=socket.create_connection(("127.0.0.1",proxy),timeout=4)
s.settimeout(4)
s.sendall(b"\x05\x01\x00")
if s.recv(2)!=b"\x05\x00": raise SystemExit("socks greeting failed")
s.sendall(b"\x05\x01\x00\x01"+socket.inet_aton("127.0.0.1")+struct.pack("!H",target))
rep=s.recv(10)
if len(rep)<2 or rep[1]!=0: raise SystemExit(f"socks connect failed: {rep!r}")
s.sendall(payload)
want=b"pong:"+payload
buf=b""
deadline=time.time()+4
while len(buf)<len(want) and time.time()<deadline:
    chunk=s.recv(4096)
    if not chunk: break
    buf+=chunk
s.close()
if buf!=want: raise SystemExit(f"unexpected payload: {buf!r}")
PY
}
roundtrip_must_fail() { # socks_port payload
  if roundtrip_ok "$1" "$2" 2>/dev/null; then return 1; fi
  return 0
}

probe_with_config() { # config payload expect_ok(1|0)
  local cfg="$1" payload="$2" expect_ok="${3:-1}"
  local port probecfg rc pid
  port="$(free_port)"
  probecfg="$WORK/probe-$(date +%s%N).json"
  python3 - "$cfg" "$probecfg" "$port" <<'PYPROBE'
import json,sys
d=json.load(open(sys.argv[1]))
d["inbounds"][0]["port"]=int(sys.argv[3])
open(sys.argv[2],"w").write(json.dumps(d))
PYPROBE
  "$XRAY_BIN" run -config "$probecfg" >"$WORK/probe.log" 2>&1 &
  pid=$!
  disown "$pid" 2>/dev/null || true
  for _ in $(seq 1 40); do nc -z 127.0.0.1 "$port" >/dev/null 2>&1 && break; sleep 0.1; done
  if [[ "$expect_ok" == "1" ]]; then
    roundtrip_ok "$port" "$payload"; rc=$?
  else
    roundtrip_must_fail "$port" "$payload"; rc=$?
  fi
  kill "$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || true
  rm -f "$probecfg"
  return "$rc"
}


wait_probe_ok() { # config payload [tries]
  local cfg="$1" payload="$2" tries="${3:-20}"
  for _ in $(seq 1 "$tries"); do
    probe_with_config "$cfg" "$payload" 1 && return 0
    sleep 1
  done
  return 1
}

start_hold() { # socks_port ident varname
  python3 - "$1" "$TARGET_PORT" "$2" >"$WORK/hold-$2.log" 2>&1 <<'PY' &
import socket,sys,struct,time
proxy=int(sys.argv[1]); target=int(sys.argv[2]); ident=sys.argv[3]
s=socket.create_connection(("127.0.0.1",proxy),timeout=4); s.settimeout(4)
s.sendall(b"\x05\x01\x00"); assert s.recv(2)==b"\x05\x00"
s.sendall(b"\x05\x01\x00\x01"+socket.inet_aton("127.0.0.1")+struct.pack("!H",target))
rep=s.recv(10); assert len(rep)>=2 and rep[1]==0, rep
print("hold start", ident, time.time(), flush=True)
for i in range(1200):
    msg=f"{ident}-{i}".encode()
    s.sendall(msg)
    want=b"pong:"+msg
    buf=b""
    while len(buf)<len(want):
        chunk=s.recv(4096)
        if not chunk:
            print("hold closed", ident, time.time(), flush=True)
            raise SystemExit("hold connection closed")
        buf+=chunk
    time.sleep(0.5)
s.close()
PY
  local pid=$!
  printf -v "$3" '%s' "$pid"
  disown "$pid" 2>/dev/null || true
}
dbg_info() { echo "  [$1]"; }

echo ">> build"
(cd "$ROOT" && GOCACHE=/tmp/lattix-go-cache go build -o "$WORK/backend" ./src/backend/cmd/backend && GOCACHE=/tmp/lattix-go-cache go build -o "$WORK/agent" ./src/agent/cmd/agent)

echo ">> start backend"
"$WORK/backend" -addr "$ADDR" -db "$WORK/lattix.db" -admin-pass lattix-admin >"$WORK/backend.log" 2>&1 &
BPID=$!
disown "$BPID" 2>/dev/null || true
for _ in $(seq 1 50); do curl -fsS "http://$ADDR/readyz" >/dev/null 2>&1 && break; sleep 0.2; done
LOGIN="$(rpc_data POST /api/auth/login '{"username":"admin","password":"lattix-admin"}')"
CSRF="$(json_field "$LOGIN" csrf_token)"
python3 - "$WORK/lattix.db" <<'PY'
import sqlite3, sys, json
con = sqlite3.connect(sys.argv[1])
value = json.dumps({"revision":1,"reconnect":{"mode":"infinite","max_retries":10},"telemetry":{"interval_seconds":10},"drift_detection":{"interval_seconds":15}})
con.execute("INSERT INTO settings(key,value) VALUES('agent_settings',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", (value,))
con.commit()
PY

echo ">> create server, node, user, two devices"
SRV="$(rpc_data POST /api/server/create "{\"country_code\":\"US\",\"location\":\"Lab\",\"alias\":\"lab-node\",\"address\":\"$LANIP\"}")"
BOOTSTRAP="$(json_field "$SRV" bootstrap_token)"
NODE="$(rpc_data POST /api/node/create "{\"server_id\":1,\"name\":\"lab-vless\",\"protocol\":\"vless\",\"port\":$NODE_PORT,\"security\":\"none\",\"network\":\"tcp\",\"flow\":\"none\",\"encryption\":\"x25519\"}")"
NODE_ID="$(json_field "$NODE" id)"
start_agent
wait_node "$NODE_ID" active || { echo "FAIL: node not active"; tail -80 "$WORK/agent.log"; exit 1; }
echo "OK node active"

USER_JSON="$(rpc_data POST /api/user/create "{\"name\":\"lab-user\",\"node_ids\":[$NODE_ID]}")"
USER_ID="$(json_field "$USER_JSON" id)"
USER_TOKEN="$(json_field "$USER_JSON" sub_token)"
USER_UUID="$(json_field "$USER_JSON" uuid)"
wait_config_contains "$USER_UUID" || { echo "FAIL: legacy credential missing"; tail -80 "$WORK/agent.log"; exit 1; }
echo "OK legacy user credential on node"

DEV_A_JSON="$(rpc_data POST /api/user/device/create "{\"user_id\":$USER_ID,\"name\":\"设备 A\"}")"
DEV_A_ID="$(json_field "$DEV_A_JSON" id)"
DEV_A_PUBLIC="$(json_field "$DEV_A_JSON" public_id)"
DEV_A_URL="$(json_field "$DEV_A_JSON" sub_url)"
DEV_A_TOKEN="${DEV_A_URL##*/}"
DEV_B_JSON="$(rpc_data POST /api/user/device/create "{\"user_id\":$USER_ID,\"name\":\"设备 B\"}")"
DEV_B_ID="$(json_field "$DEV_B_JSON" id)"
DEV_B_PUBLIC="$(json_field "$DEV_B_JSON" public_id)"
DEV_B_URL="$(json_field "$DEV_B_JSON" sub_url)"
DEV_B_TOKEN="${DEV_B_URL##*/}"
DEV_A_SECRET="$(db "SELECT secret FROM user_devices WHERE id=$DEV_A_ID")"
DEV_B_SECRET="$(db "SELECT secret FROM user_devices WHERE id=$DEV_B_ID")"
wait_config_contains "device:$DEV_A_PUBLIC" || { echo "FAIL: device A credential missing"; tail -80 "$WORK/agent.log"; exit 1; }
wait_config_contains "device:$DEV_B_PUBLIC" || { echo "FAIL: device B credential missing"; tail -80 "$WORK/agent.log"; exit 1; }
echo "OK two device credentials on node"

cat > "$WORK/echo_server.py" <<'PY'
import socket,sys,threading
port=int(sys.argv[1])
srv=socket.socket(); srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("127.0.0.1",port)); srv.listen(64)
def handle(c):
    try:
        data=b""
        while True:
            chunk=c.recv(4096)
            if not chunk: break
            data+=chunk
            # reply per received payload chunk as pong:<chunk>
            c.sendall(b"pong:"+chunk)
            data=b""
    except Exception:
        pass
    finally:
        c.close()
while True:
    c,_=srv.accept(); threading.Thread(target=handle,args=(c,),daemon=True).start()
PY
python3 "$WORK/echo_server.py" "$TARGET_PORT" >"$WORK/echo.log" 2>&1 &
HTTP_PID=$!
disown "$HTTP_PID" 2>/dev/null || true
sleep 0.3

echo ">> subscription isolation & initial telemetry"
DEV_A_LINKS_B64="$(curl -fsS "http://$ADDR/d/$DEV_A_TOKEN?format=links")"
DEV_B_LINKS_B64="$(curl -fsS "http://$ADDR/d/$DEV_B_TOKEN?format=links")"
LEGACY_LINKS_B64="$(curl -fsS "http://$ADDR/sub/$USER_TOKEN?format=links")"
DEV_A_LINKS="$(printf '%s' "$DEV_A_LINKS_B64" | base64 -d)"
DEV_B_LINKS="$(printf '%s' "$DEV_B_LINKS_B64" | base64 -d)"
LEGACY_LINKS="$(printf '%s' "$LEGACY_LINKS_B64" | base64 -d)"
DEV_A_LINK="$(read_link_env "$DEV_A_LINKS_B64" "lab-vless")"
DEV_B_LINK="$(read_link_env "$DEV_B_LINKS_B64" "lab-vless")"
LEGACY_LINK="$(read_link_env "$LEGACY_LINKS_B64" "lab-vless")"
eval "$(parse_link "$DEV_A_LINK" | sed 's/^/DEV_A_/')"
eval "$(parse_link "$DEV_B_LINK" | sed 's/^/DEV_B_/')"
eval "$(parse_link "$LEGACY_LINK" | sed 's/^/LEGACY_/')"
# LINK_* after prefix: variables DEV_A_LINK_CRED, DEV_A_LINK_ENC, etc.
DEV_A_CRED="$DEV_A_LINK_CRED"
DEV_B_CRED="$DEV_B_LINK_CRED"
LEGACY_CRED="$LEGACY_LINK_CRED"
python3 - "$DEV_A_LINKS" "$DEV_B_LINKS" "$LEGACY_LINKS" "$DEV_A_CRED" "$DEV_B_CRED" "$LEGACY_CRED" "$DEV_A_TOKEN" "$DEV_B_TOKEN" "$USER_TOKEN" "$USER_UUID" "$DEV_A_SECRET" "$DEV_B_SECRET" "$DEV_A_PUBLIC" "$DEV_B_PUBLIC" <<'PY'
import base64,sys
a,b,legacy,acred,bcred,lcred,atok,btok,utok,uu,asec,bsec,apub,bpub=sys.argv[1:]
def require(cond,msg):
    if not cond: raise SystemExit("FAIL: "+msg)
ad,bd,ld=a,b,legacy
require(acred in ad, "device A subscription missing own credential")
require(bcred in bd, "device B subscription missing own credential")
require(lcred in ld, "legacy subscription missing legacy credential")
require(acred!=bcred and acred!=lcred and bcred!=lcred, "credentials must be distinct")
for label,sub in (("A",ad),("B",bd)):
    require(utok not in sub and uu not in sub and "/sub/" not in sub, f"device {label} subscription leaks main user token/uuid/links")
    require(asec not in sub and bsec not in sub, f"device {label} subscription leaks device secret")
require(acred not in bd, "device B subscription leaked device A credential")
require(bcred not in ad, "device A subscription leaked device B credential")
require(asec not in ad and bsec not in ad and bsec not in bd, "device secrets leaked into subscription")
require(apub not in bd and bpub not in ad, "other device public identity leaked into subscription")
require(acred not in ld and bcred not in ld, "legacy subscription leaked device credentials")
require(apub not in ld and bpub not in ld, "legacy subscription leaked device identities")
print("OK decoded subscription isolation and credential separation")
PY

wait_detail 0 0 0 0 >/dev/null || { echo "FAIL: baseline telemetry never established"; exit 1; }
BASE_DETAIL="$(rpc_data GET "/api/user/online-detail?user_id=$USER_ID")"
printf '%s' "$BASE_DETAIL" >"$WORK/detail-baseline.json"
read -r BASE_UP BASE_DOWN < <(user_traffic "$USER_ID")
TRAFFIC_BASE=$((BASE_UP + BASE_DOWN))
echo "OK baseline telemetry (0 devices / 0 IPs, traffic=$TRAFFIC_BASE)"

echo ">> device A standalone: only-device roundtrip + traffic attribution"
link_to_client "$DEV_A_LINK" "$CLIENT_A_CONFIG" "$CLIENT_A_PORT"
"$XRAY_BIN" run -config "$CLIENT_A_CONFIG" >"$WORK/client-a.log" 2>&1 &
CLIENT_A_PID=$!
disown "$CLIENT_A_PID" 2>/dev/null || true
for _ in $(seq 1 40); do nc -z 127.0.0.1 "$CLIENT_A_PORT" >/dev/null 2>&1 && break; sleep 0.2; done
roundtrip_ok "$CLIENT_A_PORT" "device-a-only" || { echo "FAIL: device A roundtrip failed"; tail -60 "$WORK/client-a.log"; exit 1; }
start_hold "$CLIENT_A_PORT" "hold-a" HOLD_A_PID
DETAIL_A="$(wait_detail 1 1 0 0)" || exit 1
printf '%s' "$DETAIL_A" >"$WORK/detail-a.json"
A_TRAFFIC="$(wait_traffic_gt "$TRAFFIC_BASE")" || exit 1
read -r A_UP A_DOWN <<<"$A_TRAFFIC"
python3 - "$A_UP" "$A_DOWN" "$TRAFFIC_BASE" <<'PY'
import sys
up,down,base=map(int,sys.argv[1:])
if up+down<=base: raise SystemExit("FAIL: device-only traffic did not increment original user")
print(f"OK device A only: original user traffic increased {up+down-base} bytes (up={up}, down={down})")
PY
LIST_A="$(rpc_data GET /api/user/list)"
printf '%s' "$LIST_A" >"$WORK/list-a.json"
python3 - "$LIST_A" "$USER_ID" "$DEV_A_PUBLIC" "$DEV_A_SECRET" "$DEV_A_CRED" <<'PY'
import json,sys
users=json.loads(sys.argv[1]); uid=int(sys.argv[2])
row=next(u for u in users if u["id"]==uid)
assert row.get("online_has_sample") is True and row.get("online_ip_count")==1 and row.get("online_device_count")==1
assert row.get("online_unidentified") is False and row.get("online_connections")==1
raw=sys.argv[1]
for secret in sys.argv[3:]:
    if secret in raw: raise SystemExit("FAIL: list response leaked sensitive device field")
print("OK user list dual counts (1 IP / 1 device, no source detail)")
PY
echo "OK device A online (1 IP / 1 device / no unidentified) and traffic delta verified"

echo ">> device B same NAT: 1 IP / 2 devices"
link_to_client "$DEV_B_LINK" "$CLIENT_B_CONFIG" "$CLIENT_B_PORT"
"$XRAY_BIN" run -config "$CLIENT_B_CONFIG" >"$WORK/client-b.log" 2>&1 &
CLIENT_B_PID=$!
disown "$CLIENT_B_PID" 2>/dev/null || true
for _ in $(seq 1 40); do nc -z 127.0.0.1 "$CLIENT_B_PORT" >/dev/null 2>&1 && break; sleep 0.2; done
roundtrip_ok "$CLIENT_B_PORT" "device-b-same-nat" || { echo "FAIL: device B roundtrip failed"; exit 1; }
start_hold "$CLIENT_B_PORT" "hold-b" HOLD_B_PID
DETAIL_B="$(wait_detail 1 2 0 0)" || exit 1
printf '%s' "$DETAIL_B" >"$WORK/detail-b.json"
OVERVIEW_B="$(rpc_data GET /api/stats/traffic/overview)"
printf '%s' "$OVERVIEW_B" >"$WORK/overview-b.json"
python3 - "$DETAIL_B" "$OVERVIEW_B" "$LANIP" <<'PY'
import json,sys
d=json.loads(sys.argv[1]); o=json.loads(sys.argv[2]); rawip=sys.argv[3]
assert d.get("online_has_sample") is True and d.get("online_ip_count")==1 and d.get("online_device_count")==2
assert d.get("online_unidentified") is False
assert rawip not in json.dumps(d), "detail leaked plaintext source IP"
devs=d.get("devices") or []
assert len([x for x in devs if x.get("online") is True])==2
ips=[]
for x in devs:
    for ip in x.get("ips") or []:
        ips.append(ip)
assert len(ips)==2 and len({ip["index"] for ip in ips})==1, "two devices same NAT must share one visible IP index"
assert o.get("online_connections")==1 and o.get("online_devices")==2, f"overview mismatch: {o.get('online_connections')}/{o.get('online_devices')}"
print("OK two independent devices on same NAT = 1 visible IP / 2 online devices (shared IP index)")
PY
echo "OK device B same NAT (1 IP / 2 devices, no legacy yet)"

echo ">> create shared endpoint chain and verify real shared path"
CHAIN_JSON="$(rpc_data POST /api/chain/create "{\"name\":\"lab-shared-chain\",\"hops\":[{\"server_id\":1}],\"traffic_multiplier\":\"1\",\"node\":{\"server_id\":1,\"name\":\"lab-shared-chain\",\"protocol\":\"vless\",\"security\":\"none\",\"network\":\"tcp\",\"flow\":\"none\",\"encryption\":\"x25519\"}}")"
CHAIN_ID="$(python3 -c 'import json,sys; d=json.loads(sys.argv[1]); print(d.get("id") or d.get("chain_id"))' "$CHAIN_JSON")"
[[ -n "$CHAIN_ID" && "$CHAIN_ID" != "None" ]] || { echo "FAIL: chain id missing: $CHAIN_JSON"; exit 1; }
CHAIN_NAME="$(db "SELECT name FROM chains WHERE id=$CHAIN_ID")"
CHAIN_ENDPOINT_ID="$(db "SELECT COALESCE(endpoint_id,0) FROM chains WHERE id=$CHAIN_ID")"
[[ -n "$CHAIN_NAME" && "$CHAIN_ENDPOINT_ID" != "0" ]] || { echo "FAIL: chain endpoint not created"; exit 1; }
for _ in $(seq 1 120); do
  state="$(db "SELECT status FROM chains WHERE id=$CHAIN_ID")|$(db "SELECT status FROM shared_endpoints WHERE id=$CHAIN_ENDPOINT_ID")"
  [[ "$state" == "active|active" ]] && break
  sleep 0.5
done
[[ "${state:-}" == "active|active" ]] || { echo "FAIL: chain/endpoint not active ($state)"; tail -100 "$WORK/agent.log"; exit 1; }
# 等待链发布引起设备订阅重生成并包含链路链接
CHAIN_A_LINK=""; CHAIN_B_LINK=""
for _ in $(seq 1 80); do
  CHAIN_A_LINKS_B64="$(curl -fsS "http://$ADDR/d/$DEV_A_TOKEN?format=links" 2>/dev/null || true)"
  CHAIN_B_LINKS_B64="$(curl -fsS "http://$ADDR/d/$DEV_B_TOKEN?format=links" 2>/dev/null || true)"
  CHAIN_A_LINKS="$(printf '%s' "$CHAIN_A_LINKS_B64" | base64 -d 2>/dev/null || true)"
  CHAIN_B_LINKS="$(printf '%s' "$CHAIN_B_LINKS_B64" | base64 -d 2>/dev/null || true)"
  CHAIN_A_LINK="$(read_link_env "$CHAIN_A_LINKS_B64" "$CHAIN_NAME" 2>/dev/null || true)"
  CHAIN_B_LINK="$(read_link_env "$CHAIN_B_LINKS_B64" "$CHAIN_NAME" 2>/dev/null || true)"
  [[ -n "$CHAIN_A_LINK" && -n "$CHAIN_B_LINK" ]] && break
  sleep 0.5
done
[[ -n "$CHAIN_A_LINK" && -n "$CHAIN_B_LINK" ]] || { echo "FAIL: chain link missing in device subscriptions"; tail -80 "$WORK/backend.log"; exit 1; }
eval "$(parse_link "$CHAIN_A_LINK" | sed 's/^/CHAIN_A_/')"
eval "$(parse_link "$CHAIN_B_LINK" | sed 's/^/CHAIN_B_/')"
CHAIN_A_CRED="$CHAIN_A_LINK_CRED"
CHAIN_B_CRED="$CHAIN_B_LINK_CRED"
LEGACY_CHAIN_LINK="$(read_link_env "$LEGACY_LINKS_B64" "$CHAIN_NAME" 2>/dev/null || true)"
if [[ -z "$LEGACY_CHAIN_LINK" ]]; then
  # 链发布后重新拉取旧主订阅
  for _ in $(seq 1 40); do
    LEGACY_LINKS_B64="$(curl -fsS "http://$ADDR/sub/$USER_TOKEN?format=links")"
    LEGACY_LINKS="$(printf '%s' "$LEGACY_LINKS_B64" | base64 -d)"
    LEGACY_CHAIN_LINK="$(read_link_env "$LEGACY_LINKS_B64" "$CHAIN_NAME" 2>/dev/null || true)"
    [[ -n "$LEGACY_CHAIN_LINK" ]] && break
    sleep 0.5
  done
fi
[[ -n "$LEGACY_CHAIN_LINK" ]] || { echo "FAIL: chain link missing in legacy subscription"; exit 1; }
eval "$(parse_link "$LEGACY_CHAIN_LINK" | sed 's/^/LEGACY_CHAIN_/')"
LEGACY_CHAIN_CRED="$LEGACY_CHAIN_LINK_CRED"
# 共享端点配置包含设备身份 device:<public>:<chainID>
wait_config_contains "device:$DEV_A_PUBLIC:$CHAIN_ID" || { echo "FAIL: shared endpoint missing chain device A identity"; exit 1; }
wait_config_contains "device:$DEV_B_PUBLIC:$CHAIN_ID" || { echo "FAIL: shared endpoint missing chain device B identity"; exit 1; }
python3 - "$CHAIN_A_LINKS" "$CHAIN_B_LINKS" "$CHAIN_A_CRED" "$CHAIN_B_CRED" "$DEV_A_CRED" "$DEV_B_CRED" "$USER_TOKEN" "$USER_UUID" "$DEV_A_SECRET" "$DEV_B_SECRET" "$CHAIN_ID" <<'PY'
import sys
a,b,ac,bc,dc,ec,utok,uu,asec,bsec,chain=sys.argv[1:]
def require(cond,msg):
    if not cond: raise SystemExit("FAIL: "+msg)
require(ac in a and bc in b, "chain credentials missing in device subscriptions")
require(ac!=bc and ac!=dc and bc!=ec, "chain scope must derive distinct credential from node scope")
require(ac!=ec and bc!=dc, "device chain credentials must differ per device")
for label,sub in (("A",a),("B",b)):
    require(utok not in sub and uu not in sub and asec not in sub and bsec not in sub, f"chain subscription {label} leaks main/secret fields")
require(f"device:{sys.argv[-1]}" not in a, "subscription leaked raw device identity")
print("OK shared endpoint chain subscriptions: distinct chain-scoped credentials, no secret/main-token leak")
PY
link_to_client "$CHAIN_A_LINK" "$CHAIN_A_CONFIG" "$CHAIN_A_PORT"
link_to_client "$CHAIN_B_LINK" "$CHAIN_B_CONFIG" "$CHAIN_B_PORT"
"$XRAY_BIN" run -config "$CHAIN_A_CONFIG" >"$WORK/client-chain-a.log" 2>&1 &
CHAIN_A_PID=$!
disown "$CHAIN_A_PID" 2>/dev/null || true
"$XRAY_BIN" run -config "$CHAIN_B_CONFIG" >"$WORK/client-chain-b.log" 2>&1 &
CHAIN_B_PID=$!
disown "$CHAIN_B_PID" 2>/dev/null || true
for _ in $(seq 1 50); do nc -z 127.0.0.1 "$CHAIN_A_PORT" >/dev/null 2>&1 && nc -z 127.0.0.1 "$CHAIN_B_PORT" >/dev/null 2>&1 && break; sleep 0.2; done
roundtrip_ok "$CHAIN_A_PORT" "device-a-chain" || { echo "FAIL: shared endpoint chain A roundtrip failed"; tail -80 "$WORK/client-chain-a.log"; exit 1; }
roundtrip_ok "$CHAIN_B_PORT" "device-b-chain" || { echo "FAIL: shared endpoint chain B roundtrip failed"; tail -80 "$WORK/client-chain-b.log"; exit 1; }
start_hold "$CHAIN_B_PORT" "hold-chain-b" HOLD_CHAIN_B_PID
echo "OK shared endpoint chain real payload roundtrip for both devices"
# 新增共享端点 inbound 触发受管节点 xray 重启：按真实客户端重连行为重启设备 A/B 本地客户端并重建持连接
kill_pid "${HOLD_A_PID:-0}"; kill_pid "${HOLD_B_PID:-0}"; kill_pid "${CLIENT_A_PID:-0}"; kill_pid "${CLIENT_B_PID:-0}"; sleep 0.3
"$XRAY_BIN" run -config "$CLIENT_A_CONFIG" >"$WORK/client-a-reconnect.log" 2>&1 &
CLIENT_A_PID=$!
disown "$CLIENT_A_PID" 2>/dev/null || true
"$XRAY_BIN" run -config "$CLIENT_B_CONFIG" >"$WORK/client-b-reconnect.log" 2>&1 &
CLIENT_B_PID=$!
disown "$CLIENT_B_PID" 2>/dev/null || true
for _ in $(seq 1 40); do nc -z 127.0.0.1 "$CLIENT_A_PORT" >/dev/null 2>&1 && nc -z 127.0.0.1 "$CLIENT_B_PORT" >/dev/null 2>&1 && break; sleep 0.2; done
start_hold "$CLIENT_A_PORT" "hold-a-node2" HOLD_A_PID
start_hold "$CLIENT_B_PORT" "hold-b-node2" HOLD_B_PID
wait_detail 1 2 0 0 >/dev/null || { echo "FAIL: devices not both online after shared endpoint activation"; exit 1; }
echo "OK two devices online via node + shared endpoint identities"

echo ">> legacy subscription mixed: same IP, 2 devices, unidentified source"
link_to_client "$LEGACY_LINK" "$LEGACY_CLIENT_CONFIG" "$LEGACY_PORT"
"$XRAY_BIN" run -config "$LEGACY_CLIENT_CONFIG" >"$WORK/client-legacy.log" 2>&1 &
LEGACY_CLIENT_PID=$!
disown "$LEGACY_CLIENT_PID" 2>/dev/null || true
for _ in $(seq 1 40); do nc -z 127.0.0.1 "$LEGACY_PORT" >/dev/null 2>&1 && break; sleep 0.2; done
roundtrip_ok "$LEGACY_PORT" "legacy-same-ip" || { echo "FAIL: legacy roundtrip failed"; tail -60 "$WORK/client-legacy.log"; exit 1; }
start_hold "$LEGACY_PORT" "hold-legacy" HOLD_LEGACY_PID
DETAIL_MIXED="$(wait_detail 1 2 1 1)" || { echo "FAIL: mixed detail timeout"; exit 1; }
printf '%s' "$DETAIL_MIXED" >"$WORK/detail-mixed.json"
python3 - "$DETAIL_MIXED" "$LANIP" <<'PY'
import json,sys
d=json.loads(sys.argv[1]); rawip=sys.argv[2]
assert d["online_ip_count"]==1 and d["online_device_count"]==2
assert d["online_unidentified"] is True and d["online_unidentified_ip_count"]==1
assert rawip not in json.dumps(d), "detail leaked raw source IP"
unid=d.get("unidentified_ips") or []
assert len(unid)==1 and unid[0]["index"]==1
for dev in d.get("devices") or []:
    for ip in dev.get("ips") or []:
        assert ip["index"]==1, "same NAT IP must share index"
        assert ip["last_active_kind"] in ("active","reported","") and ip.get("nodes")
print("OK mixed online detail: 1 masked IP shared by 2 devices + 1 unidentified source; same-IP index shared")
PY
echo "OK legacy mixed in (1 IP / 2 devices / unidentified)"

echo ">> revoke device A: credential removal, link 404, reject fresh connection, controls remain"
REVOKE_RESP="$(rpc_raw POST /api/user/device/revoke "{\"device_id\":$DEV_A_ID}")"
python3 -c 'import json,sys; v=json.loads(sys.argv[1]); assert v["code"]=="OK" and v.get("data",{}).get("revoked") is True' "$REVOKE_RESP" || { echo "FAIL: revoke response not OK: $REVOKE_RESP"; exit 1; }
HTTP_A="$(curl -sS -o /dev/null -w '%{http_code}' "http://$ADDR/d/$DEV_A_TOKEN")"
[[ "$HTTP_A" == "404" ]] || { echo "FAIL: revoked device link HTTP=$HTTP_A"; exit 1; }
wait_config_absent "device:$DEV_A_PUBLIC" || { echo "FAIL: revoked device A identity still in node/shared endpoint config"; tail -80 "$WORK/agent.log"; exit 1; }
grep -Fq -- "device:$DEV_B_PUBLIC" "$XRAY_CONFIG" || { echo "FAIL: active device B credential lost after A revoke"; exit 1; }
DETAIL_REVOKED="$(wait_detail 1 1 1 1)" || exit 1
printf '%s' "$DETAIL_REVOKED" >"$WORK/detail-revoked.json"
OVERVIEW_REVOKED="$(rpc_data GET /api/stats/traffic/overview)"
python3 - "$DETAIL_REVOKED" "$OVERVIEW_REVOKED" "$DEV_A_PUBLIC" <<'PY'
import json,sys
d=json.loads(sys.argv[1]); o=json.loads(sys.argv[2]); revoked=sys.argv[3]
assert d["online_ip_count"]==1 and d["online_device_count"]==1 and d["online_unidentified"] is True
assert all(x.get("public_id")!=revoked for x in d.get("devices") or []), "revoked device still shown in details"
assert o.get("online_connections")==1 and o.get("online_devices")==1, f"overview after revoke = {o.get('online_connections')}/{o.get('online_devices')}"
print("OK after revoke: overview 1 IP/1 device, revoked identity absent from detail")
PY
# 停止 A 的旧连接/旧进程，使用撤销前导入的原始配置建立全新连接
kill_pid "${HOLD_A_PID:-0}"; kill_pid "${CLIENT_A_PID:-0}"; kill_pid "${CHAIN_A_PID:-0}"; sleep 0.3
probe_with_config "$CLIENT_A_CONFIG" "revoked-node-a" 0 || { echo "FAIL: revoked device A can still transfer via standalone node"; exit 1; }
probe_with_config "$CHAIN_A_CONFIG" "revoked-chain-a" 0 || { echo "FAIL: revoked device A can still transfer via shared endpoint"; exit 1; }
probe_with_config "$CLIENT_B_CONFIG" "control-node-b" 1 || { echo "FAIL: device B control transfer broken"; exit 1; }
probe_with_config "$CHAIN_B_CONFIG" "control-chain-b" 1 || { echo "FAIL: device B shared endpoint control broken"; exit 1; }
probe_with_config "$LEGACY_CLIENT_CONFIG" "control-legacy" 1 || { echo "FAIL: legacy subscription control transfer broken"; exit 1; }
echo "OK fresh connections using pre-revoke device A config rejected on node + shared endpoint; device B and legacy controls still transfer"

echo ">> agent reconnect does not restore revoked identity"
kill_pid "${APID:-0}"
start_agent
wait_config_absent "device:$DEV_A_PUBLIC" || { echo "FAIL: agent reconnect restored revoked device"; exit 1; }
# 重连后的权威同步可能触发服务端进程重启，按客户端重连行为重启 B/旧订阅本地客户端并重建持连接
kill_pid "${HOLD_B_PID:-0}"; kill_pid "${HOLD_LEGACY_PID:-0}"; kill_pid "${CLIENT_B_PID:-0}"; kill_pid "${LEGACY_CLIENT_PID:-0}"; sleep 0.3
"$XRAY_BIN" run -config "$CLIENT_B_CONFIG" >"$WORK/client-b-reconnect2.log" 2>&1 &
CLIENT_B_PID=$!
disown "$CLIENT_B_PID" 2>/dev/null || true
"$XRAY_BIN" run -config "$LEGACY_CLIENT_CONFIG" >"$WORK/client-legacy-reconnect2.log" 2>&1 &
LEGACY_CLIENT_PID=$!
disown "$LEGACY_CLIENT_PID" 2>/dev/null || true
for _ in $(seq 1 40); do nc -z 127.0.0.1 "$CLIENT_B_PORT" >/dev/null 2>&1 && nc -z 127.0.0.1 "$LEGACY_PORT" >/dev/null 2>&1 && break; sleep 0.2; done
start_hold "$CLIENT_B_PORT" "hold-b-reconnect" HOLD_B_PID
start_hold "$LEGACY_PORT" "hold-legacy-reconnect" HOLD_LEGACY_PID
DETAIL_RECONNECT="$(wait_detail 1 1 1 1)" || exit 1
probe_with_config "$CLIENT_A_CONFIG" "revoked-after-reconnect" 0 || { echo "FAIL: revoked device A works after agent reconnect"; exit 1; }
probe_with_config "$CHAIN_A_CONFIG" "revoked-chain-after-reconnect" 0 || { echo "FAIL: revoked device A works via shared endpoint after reconnect"; exit 1; }
probe_with_config "$CLIENT_B_CONFIG" "control-b-after-reconnect" 1 || { echo "FAIL: device B control broken after reconnect"; exit 1; }
probe_with_config "$CHAIN_B_CONFIG" "control-chain-b-after-reconnect" 1 || { echo "FAIL: device B shared endpoint control broken after reconnect"; exit 1; }
probe_with_config "$LEGACY_CLIENT_CONFIG" "control-legacy-after-reconnect" 1 || { echo "FAIL: legacy control broken after reconnect"; exit 1; }
echo "OK agent reconnect did not restore revoked device identity; controls remain"

echo ">> offline unassign convergence after dispatch loss"
stop_agent
rpc_data POST /api/user/set-nodes "{\"user_id\":$USER_ID,\"node_ids\":[]}" >/dev/null
# 模拟派发失败/命令丢失：清空该服务器未完成命令；重连后必须由权威 SyncClients 清除节点上旧用户/设备
db "DELETE FROM commands WHERE server_id=1" >/dev/null
start_agent
python3 - "$XRAY_CONFIG" "node_$NODE_ID" "$USER_UUID" "device:$DEV_B_PUBLIC" <<'PY'
import json,sys,time
path,tag,legacy,dev=sys.argv[1:]
deadline=time.time()+25
while time.time()<deadline:
    cfg=json.load(open(path))
    ib=next((x for x in cfg.get("inbounds",[]) if x.get("tag")==tag), None)
    if ib:
        clients=ib.get("settings",{}).get("clients") or []
        ids={c.get("email") or c.get("user") for c in clients}
        if legacy not in ids and dev not in ids:
            print("OK unassign offline+lost-command convergence: standalone node business users/devices removed")
            raise SystemExit(0)
    time.sleep(0.5)
raise SystemExit("FAIL: standalone node still has unassigned user/device after reconnect")
PY
echo "OK unassign convergence"
# 重新分配节点：离线/派发丢失场景下重连后应收敛回旧用户与设备凭据
stop_agent
rpc_data POST /api/user/set-nodes "{\"user_id\":$USER_ID,\"node_ids\":[$NODE_ID]}" >/dev/null
db "DELETE FROM commands WHERE server_id=1" >/dev/null
start_agent
python3 - "$XRAY_CONFIG" "node_$NODE_ID" "$USER_UUID" "device:$DEV_B_PUBLIC" <<'PY'
import json,sys,time
path,tag,legacy,dev=sys.argv[1:]
deadline=time.time()+25
while time.time()<deadline:
    cfg=json.load(open(path))
    ib=next((x for x in cfg.get("inbounds",[]) if x.get("tag")==tag), None)
    if ib:
        clients=ib.get("settings",{}).get("clients") or []
        ids={c.get("email") or c.get("user") for c in clients}
        if legacy in ids and dev in ids:
            print("OK reassign offline+lost-command convergence: node legacy/device credentials restored")
            raise SystemExit(0)
    time.sleep(0.5)
raise SystemExit("FAIL: reassigned node missing legacy/device credentials after reconnect")
PY
wait_probe_ok "$CLIENT_B_CONFIG" "reassigned-device-b" 20 || { echo "FAIL: reassigned device B cannot transfer"; exit 1; }
wait_probe_ok "$LEGACY_CLIENT_CONFIG" "reassigned-legacy" 20 || { echo "FAIL: reassigned legacy cannot transfer"; exit 1; }
echo "OK reassign convergence"

echo ">> offline disable (停权) convergence after dispatch loss, then restore"
stop_agent
rpc_data POST /api/user/update "{\"user_id\":$USER_ID,\"disabled\":true}" >/dev/null
db "DELETE FROM commands WHERE server_id=1" >/dev/null
start_agent
for _ in $(seq 1 60); do
  if ! grep -Fq -- "device:$DEV_B_PUBLIC" "$XRAY_CONFIG" && ! grep -Fq -- "$LEGACY_CHAIN_CRED" "$XRAY_CONFIG"; then break; fi
  sleep 0.5
done
grep -Fq -- "device:$DEV_B_PUBLIC" "$XRAY_CONFIG" && { echo "FAIL: disabled user device identity remains in xray config"; tail -80 "$WORK/agent.log"; exit 1; }
grep -Fq -- "$USER_UUID" "$XRAY_CONFIG" && { echo "FAIL: disabled user legacy identity remains in standalone node config"; exit 1; }
grep -Fq -- "$LEGACY_CHAIN_CRED" "$XRAY_CONFIG" && { echo "FAIL: disabled user legacy credential remains in shared endpoint config"; exit 1; }
# 停权后旧配置新建连接必须失败（节点 + 共享端点 + 旧订阅）。
probe_with_config "$CLIENT_B_CONFIG" "disabled-node-b" 0 || { echo "FAIL: disabled user device still transfers on node"; exit 1; }
probe_with_config "$CHAIN_B_CONFIG" "disabled-chain-b" 0 || { echo "FAIL: disabled user device still transfers on shared endpoint"; exit 1; }
probe_with_config "$LEGACY_CLIENT_CONFIG" "disabled-legacy" 0 || { echo "FAIL: disabled user legacy still transfers"; exit 1; }
# 离线恢复：删命令后重连应收敛回有效凭据
stop_agent
rpc_data POST /api/user/update "{\"user_id\":$USER_ID,\"disabled\":false}" >/dev/null
db "DELETE FROM commands WHERE server_id=1" >/dev/null
start_agent
wait_config_contains "device:$DEV_B_PUBLIC" || { echo "FAIL: restore did not re-add device credential"; exit 1; }
wait_config_contains "$USER_UUID" || { echo "FAIL: restore did not re-add legacy credential"; exit 1; }
wait_probe_ok "$CLIENT_B_CONFIG" "restored-device-b" 20 || { echo "FAIL: restored device B cannot transfer"; exit 1; }
wait_probe_ok "$CHAIN_B_CONFIG" "restored-chain-b" 20 || { echo "FAIL: restored device B chain cannot transfer"; exit 1; }
wait_probe_ok "$LEGACY_CLIENT_CONFIG" "restored-legacy" 20 || { echo "FAIL: restored legacy cannot transfer"; exit 1; }
echo "OK disable+restore converge after offline reconnect/lost commands; disabled connections rejected, restored transfer works"

echo ">> offline delete convergence after dispatch loss"
stop_agent
rpc_data POST /api/user/delete "{\"user_id\":$USER_ID}" >/dev/null
db "DELETE FROM commands WHERE server_id=1" >/dev/null
HTTP_B_AFTER_DELETE="$(curl -sS -o /dev/null -w '%{http_code}' "http://$ADDR/d/$DEV_B_TOKEN")"
HTTP_LEG_AFTER_DELETE="$(curl -sS -o /dev/null -w '%{http_code}' "http://$ADDR/sub/$USER_TOKEN")"
[[ "$HTTP_B_AFTER_DELETE" == "404" && "$HTTP_LEG_AFTER_DELETE" == "404" ]] || { echo "FAIL: deleted user/device links not 404 ($HTTP_B_AFTER_DELETE/$HTTP_LEG_AFTER_DELETE)"; exit 1; }
start_agent
for _ in $(seq 1 60); do
  if ! grep -Fq -- "device:$DEV_B_PUBLIC" "$XRAY_CONFIG" && ! grep -Fq -- "$USER_UUID" "$XRAY_CONFIG" && ! grep -Fq -- "$LEGACY_CHAIN_CRED" "$XRAY_CONFIG"; then break; fi
  sleep 0.5
done
grep -Fq -- "device:$DEV_B_PUBLIC" "$XRAY_CONFIG" && { echo "FAIL: deleted user device identity remains in xray config"; exit 1; }
grep -Fq -- "$USER_UUID" "$XRAY_CONFIG" && { echo "FAIL: deleted user legacy identity remains in xray config"; exit 1; }
grep -Fq -- "$LEGACY_CHAIN_CRED" "$XRAY_CONFIG" && { echo "FAIL: deleted user legacy chain credential remains in shared endpoint config"; exit 1; }
probe_with_config "$CLIENT_B_CONFIG" "deleted-node-b" 0 || { echo "FAIL: deleted user device still transfers on node"; exit 1; }
probe_with_config "$CHAIN_B_CONFIG" "deleted-chain-b" 0 || { echo "FAIL: deleted user device still transfers on shared endpoint"; exit 1; }
probe_with_config "$LEGACY_CLIENT_CONFIG" "deleted-legacy" 0 || { echo "FAIL: deleted user legacy still transfers"; exit 1; }
echo "OK delete offline+lost-command convergence: links 404, node/shared endpoint credentials removed, all old connections fail"

echo ">> sensitive fields, plaintext IP and logs"
python3 - "$WORK/detail-a.json" "$WORK/detail-b.json" "$WORK/detail-mixed.json" "$WORK/detail-revoked.json" "$WORK/list-a.json" "$WORK/overview-b.json" "$LANIP" "$DEV_A_CRED" "$DEV_B_CRED" "$CHAIN_A_CRED" "$CHAIN_B_CRED" "$DEV_A_SECRET" "$DEV_B_SECRET" <<'PY'
import json,sys,glob,os
files=sys.argv[1:7]; rawip=sys.argv[7]; secrets=sys.argv[8:]
# 所有在线 API 响应不得出现明文来源 IP 或敏感设备字段。
for f in files:
    raw=open(f).read()
    if rawip in raw: raise SystemExit(f"FAIL: plaintext source IP leaked in {f}")
    for s in secrets:
        if s in raw: raise SystemExit(f"FAIL: sensitive field leaked in {f}")
print("OK API responses contain no plaintext source IP / device credentials / secrets")
PY
# 明文 IP 掩码使用实际测试源前缀，不硬编码任何开发机地址
MASKED_IP="$(python3 -c 'import sys; p=sys.argv[1].split("."); print(".".join(p[:3])+".*")' "$LANIP")"
python3 - "$WORK/detail-a.json" "$MASKED_IP" <<'PY'
import json,sys
d=json.load(open(sys.argv[1])); want=sys.argv[2]
ips=[ip for dev in d.get("devices") or [] for ip in dev.get("ips") or []]
assert ips and all(ip["address"]==want for ip in ips), f"masked IP mismatch: {ips} != {want}"
print(f"OK masked IP matches actual test source prefix: {want}")
PY
# 日志脱敏：
#   - 面板/应用日志（backend.log、logs/**、agent.log 中非 Xray 子进程行）不得包含订阅/设备令牌、
#     派生凭据、设备密钥或明文来源 IP；
#   - agent.log 中节点本地 Xray 子进程的访问/拒绝日志为 Xray 原生输出（按协议会打印源地址与
#     被拒 email/credential ID），但不得出现订阅/设备令牌或设备密钥。
python3 - "$WORK" "$LANIP" "$USER_TOKEN" "$DEV_A_TOKEN" "$DEV_B_TOKEN" "$DEV_A_CRED" "$DEV_B_CRED" "$CHAIN_A_CRED" "$CHAIN_B_CRED" "$DEV_A_SECRET" "$DEV_B_SECRET" <<'PY'
import os,re,sys
work=sys.argv[1]; rawip=sys.argv[2]
all_secrets=sys.argv[3:]
tokens_and_secrets=all_secrets[:3] + all_secrets[7:]  # sub/device tokens + device secrets
panel_files=[]
agent_file=os.path.join(work,"agent.log")
backend_file=os.path.join(work,"backend.log")
if os.path.exists(backend_file): panel_files.append(backend_file)
logs_dir=os.path.join(work,"logs")
if os.path.isdir(logs_dir):
    for root,_,files in os.walk(logs_dir):
        for name in files:
            if name.endswith(".log"): panel_files.append(os.path.join(root,name))
names=["user_token","dev_a_token","dev_b_token","dev_a_cred","dev_b_cred","chain_a_cred","chain_b_cred","dev_a_secret","dev_b_secret"]
def check(path, data, secrets, check_ip):
    for idx,s in enumerate(secrets):
        if s and s in data:
            sample=""
            for line in data.splitlines():
                if s in line:
                    sample=line.replace(s,"<redacted>")[:240]
                    break
            label=names[idx] if idx<len(names) else f"arg{idx}"
            raise SystemExit(f"FAIL: sensitive field {label} leaked in log {os.path.basename(path)}: {sample}")
    if check_ip and rawip and rawip in data:
        raise SystemExit(f"FAIL: plaintext source IP leaked in panel/app log {os.path.basename(path)}")
for f in panel_files:
    data=open(f,encoding="utf-8",errors="replace").read()
    check(f, data, all_secrets, True)
if os.path.exists(agent_file):
    lines=open(agent_file,encoding="utf-8",errors="replace").read().splitlines()
    xray_ts=re.compile(r"^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}\.\d+ ")
    xray_lines=[]; app_lines=[]
    for line in lines:
        if xray_ts.match(line) or line.startswith("Xray ") or line.startswith("A unified platform"):
            xray_lines.append(line)
        else:
            app_lines.append(line)
    check(agent_file, "\n".join(app_lines), all_secrets, True)
    check(agent_file, "\n".join(xray_lines), tokens_and_secrets, False)
print(f"OK logs: {len(panel_files)} panel log files + agent app log redacted; Xray child output has no tokens/device secrets")
PY
echo ">> integrate complete: DEVICE-INTEGRATION PASS"
