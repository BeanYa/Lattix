package xray

import (
	"encoding/json"
	"strings"
	"testing"

	"lattix/shared"
)

func TestEnsureDenyAccountsClosesEmptyHTTPAndSocks(t *testing.T) {
	for _, protocol := range []string{shared.ProtocolHTTP, shared.ProtocolSocks} {
		// 空 accounts 必须注入不可猜测哨兵，避免 Xray HTTP 无鉴权/开放代理。
		list, changed := ensureDenyAccounts(protocol, nil)
		if !changed || len(list) != 1 {
			t.Fatalf("%s empty accounts: changed=%v list=%v", protocol, changed, list)
		}
		var sentinel struct {
			User string `json:"user"`
			Pass string `json:"pass"`
		}
		if err := json.Unmarshal(list[0], &sentinel); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(sentinel.User, denyAccountUserPrefix) || len(sentinel.Pass) < 32 {
			t.Fatalf("%s sentinel = %+v", protocol, sentinel)
		}
		// 再次规范化保持不变，避免配置同步抖动。
		if again, changedAgain := ensureDenyAccounts(protocol, list); changedAgain || len(again) != 1 {
			t.Fatalf("%s sentinel not stable: changed=%v list=%v", protocol, changedAgain, again)
		}
		// 有真实账号时移除哨兵。
		realEntry := json.RawMessage(`{"user":"real-user","pass":"11111111-2222-3333-4444-555555555555"}`)
		withReal, changedReal := ensureDenyAccounts(protocol, append(append([]json.RawMessage{}, list...), realEntry))
		if !changedReal || len(withReal) != 1 || string(withReal[0]) != string(realEntry) {
			t.Fatalf("%s real accounts should drop sentinel: changed=%v list=%v", protocol, changedReal, withReal)
		}
		// 所有真实账号删除后重新注入哨兵。
		realOnly, changedRealOnly := ensureDenyAccounts(protocol, []json.RawMessage{realEntry})
		if changedRealOnly || len(realOnly) != 1 || string(realOnly[0]) != string(realEntry) {
			t.Fatalf("%s real-only list should remain real: changed=%v list=%v", protocol, changedRealOnly, realOnly)
		}
		noReal, changedNoReal := ensureDenyAccounts(protocol, nil)
		if !changedNoReal || len(noReal) != 1 {
			t.Fatalf("%s no real accounts must get sentinel", protocol)
		}
	}
	// 非 socks/http 协议不注入哨兵（clients 列表语义不同）。
	if list, changed := ensureDenyAccounts(shared.ProtocolVLESS, nil); changed || len(list) != 0 {
		t.Fatalf("vless must not get deny sentinel: changed=%v list=%v", changed, list)
	}
}

func TestSyncInboundNodeClientsInjectsDenyWhenLastUserRemoved(t *testing.T) {
	raw := json.RawMessage(`{"tag":"node_1","protocol":"http","settings":{"accounts":[{"user":"legacy","pass":"legacy"}]}}`)
	params := shared.UserNodeParams{Protocol: shared.ProtocolHTTP}
	updated, _, changed := syncInboundNodeClients(raw, params, nil, nil)
	if !changed {
		t.Fatal("removing last HTTP account should change config")
	}
	var ib struct {
		Settings struct {
			Accounts []map[string]any `json:"accounts"`
		} `json:"settings"`
	}
	if err := json.Unmarshal(updated, &ib); err != nil {
		t.Fatal(err)
	}
	if len(ib.Settings.Accounts) != 1 || !strings.HasPrefix(ib.Settings.Accounts[0]["user"].(string), denyAccountUserPrefix) {
		t.Fatalf("HTTP inbound left open after removing last account: %+v", ib.Settings.Accounts)
	}
	// 重新同步期望为空应保持同一哨兵且无变化（不抖动）。
	if _, _, changedAgain := syncInboundNodeClients(updated, params, nil, nil); changedAgain {
		t.Fatal("stable empty desired sync should not churn deny sentinel")
	}
	// 加入真实用户后移除哨兵。
	withDeviceUpdated, _, changedDevice := syncInboundNodeClients(updated, params, nil, []shared.ClientCredential{{
		ID: "11111111-2222-3333-4444-555555555555", Email: "device:abcdef",
	}})
	if !changedDevice {
		t.Fatal("adding device account should change config")
	}
	if err := json.Unmarshal(withDeviceUpdated, &ib); err != nil {
		t.Fatal(err)
	}
	if len(ib.Settings.Accounts) != 1 || ib.Settings.Accounts[0]["user"].(string) != "device:abcdef" {
		t.Fatalf("real account should replace deny sentinel: %+v", ib.Settings.Accounts)
	}
}
