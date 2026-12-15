package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"lattix/backend/internal/store"
	"lattix/shared"
)

func listServerDTOs(t *testing.T, serverAPI *Server) []serverDTO {
	t.Helper()
	rec := httptest.NewRecorder()
	serverAPI.handleListServers(rec, httptest.NewRequest(http.MethodGet, "/api/server/list", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/server/list = %d", rec.Code)
	}
	env := decodeRPC(t, rec)
	if env.Code != shared.CodeOK {
		t.Fatalf("GET /api/server/list code = %s (%s)", env.Code, env.Message)
	}
	var out []serverDTO
	if err := json.Unmarshal(env.Data, &out); err != nil {
		t.Fatalf("unmarshal server list: %v", err)
	}
	return out
}

func assertServerDTOOrder(t *testing.T, servers []serverDTO, wantIDs ...int64) {
	t.Helper()
	if len(servers) != len(wantIDs) {
		t.Fatalf("server count = %d, want %d", len(servers), len(wantIDs))
	}
	for i, wantID := range wantIDs {
		if servers[i].ID != wantID {
			t.Fatalf("servers[%d].ID = %d, want %d (all=%+v)", i, servers[i].ID, wantID, servers)
		}
		if servers[i].SortOrder != i+1 {
			t.Fatalf("servers[%d].SortOrder = %d, want %d", i, servers[i].SortOrder, i+1)
		}
	}
}

func TestReorderServersEndpointAndPersistence(t *testing.T) {
	ctx := context.Background()
	st, serverAPI, m1, e1 := externalChainFixture(t)
	m2, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "entry-b", Address: "b.example.com", BootstrapToken: "tok-b",
		MachineType: store.MachineTypeDirect, CountryCode: "SG",
	})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := st.CreateServer(ctx, store.ServerDraft{
		Alias: "exit-http", Address: "http.example.com", BootstrapToken: "tok-e2",
		MachineType: store.MachineTypeNAT, CountryCode: "US", Kind: store.ServerKindExternal,
	})
	if err != nil {
		t.Fatal(err)
	}

	assertServerDTOOrder(t, listServerDTOs(t, serverAPI), m1, e1, m2, e2)

	// 仅重排托管节点子集：外部节点保持各自槽位。
	code, env := postJSON(t, serverAPI.handleReorderServers, "/api/server/reorder", map[string]any{
		"server_ids": []int64{m2, m1},
	})
	if code != http.StatusOK || env.Code != shared.CodeOK {
		t.Fatalf("reorder managed = %d %s %s", code, env.Code, env.Message)
	}
	assertServerDTOOrder(t, listServerDTOs(t, serverAPI), m2, e1, m1, e2)

	// 仅重排外部节点子集：托管节点保持新顺序 [m2, m1]。
	code, env = postJSON(t, serverAPI.handleReorderServers, "/api/server/reorder", map[string]any{
		"server_ids": []int64{e2, e1},
	})
	if code != http.StatusOK || env.Code != shared.CodeOK {
		t.Fatalf("reorder external = %d %s %s", code, env.Code, env.Message)
	}
	assertServerDTOOrder(t, listServerDTOs(t, serverAPI), m2, e2, m1, e1)

	// 全量重排后新建服务器：新服务器应排在末尾。
	code, env = postJSON(t, serverAPI.handleReorderServers, "/api/server/reorder", map[string]any{
		"server_ids": []int64{e1, m1, e2, m2},
	})
	if code != http.StatusOK || env.Code != shared.CodeOK {
		t.Fatalf("reorder all = %d %s %s", code, env.Code, env.Message)
	}
	code, env = postJSON(t, serverAPI.handleCreateServer, "/api/server/create", map[string]any{
		"alias": "entry-c", "machine_type": "direct", "country_code": "JP", "location": "Osaka",
	})
	if code != http.StatusOK || env.Code != shared.CodeOK {
		t.Fatalf("create server = %d %s %s", code, env.Code, env.Message)
	}
	var created struct {
		Server serverDTO `json:"server"`
	}
	if err := json.Unmarshal(env.Data, &created); err != nil {
		t.Fatal(err)
	}
	assertServerDTOOrder(t, listServerDTOs(t, serverAPI), e1, m1, e2, m2, created.Server.ID)
}

func TestReorderServersEndpointValidation(t *testing.T) {
	_, serverAPI, m1, _ := externalChainFixture(t)

	for _, tc := range []struct {
		name     string
		body     any
		wantCode string
	}{
		{name: "empty", body: map[string]any{"server_ids": []int64{}}, wantCode: shared.CodeInvalidArgument},
		{name: "duplicate", body: map[string]any{"server_ids": []int64{m1, m1}}, wantCode: shared.CodeInvalidArgument},
		{name: "non_positive", body: map[string]any{"server_ids": []int64{0, m1}}, wantCode: shared.CodeInvalidArgument},
		{name: "not_found", body: map[string]any{"server_ids": []int64{m1, 99999}}, wantCode: shared.CodeNotFound},
	} {
		_, env := postJSON(t, serverAPI.handleReorderServers, "/api/server/reorder", tc.body)
		if env.Code != tc.wantCode {
			t.Fatalf("%s: code = %s (%s), want %s", tc.name, env.Code, env.Message, tc.wantCode)
		}
	}
}
