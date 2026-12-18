package xray

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/xtls/xray-core/app/proxyman/command"

	"lattix/shared"
)

func writeCountingXrayBinary(t *testing.T, dir string) (bin, countPath string) {
	t.Helper()
	bin = filepath.Join(dir, "xray")
	countPath = filepath.Join(dir, "test-calls")
	script := fmt.Sprintf(`#!/bin/sh
case "$1" in
  version) echo "Xray 26.10.1 (Xray, Penetrates Everything.)";;
  run) echo run >> %q; exit 0;;
esac
`, countPath)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, countPath
}

func countInvocations(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatal(err)
	}
	return len(strings.Fields(string(raw)))
}

func TestLoadConfigCachesParsedModelAndDetectsExternalChanges(t *testing.T) {
	dir := t.TempDir()
	bin, _ := writeCountingXrayBinary(t, dir)
	configPath := filepath.Join(dir, "xray.json")
	mgr := NewManager(bin, configPath, "127.0.0.1:10085", newCountingRunner(true, "inst"))

	initial := `{"log":{"loglevel":"warning"},"stats":{},"inbounds":[{"tag":"node_1","protocol":"vless","port":10001}],"outbounds":[{"protocol":"freedom","tag":"direct"}]}`
	if err := os.WriteFile(configPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := mgr.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(first.inbounds()) != 1 || inboundTag(first.inbounds()[0]) != "node_1" {
		t.Fatalf("initial load inbounds = %+v", first.inbounds())
	}
	mgr.configMu.Lock()
	cacheValid := mgr.configCache.valid && mgr.configCache.hash == hashBytes([]byte(initial)) && len(mgr.configCache.parsed) > 0
	mgr.configMu.Unlock()
	if !cacheValid {
		t.Fatal("loadConfig did not populate the in-memory config cache")
	}

	// Repeated loads hit the cache and return independent clones.
	second, err := mgr.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	second["stats"] = json.RawMessage(`{"tampered":true}`)
	third, err := mgr.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if string(third["stats"]) != `{}` {
		t.Fatalf("mutating a loaded config corrupted the cache: stats=%s", third["stats"])
	}

	// External rewrite changes mtime/size and must be re-read, not served stale.
	updated := `{"log":{"loglevel":"warning"},"stats":{},"inbounds":[{"tag":"node_2","protocol":"vless","port":10002}],"outbounds":[{"protocol":"freedom","tag":"direct"}]}`
	if err := os.WriteFile(configPath, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(configPath, time.Now(), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	reloaded, err := mgr.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	inbounds := reloaded.inbounds()
	if len(inbounds) != 1 || inboundTag(inbounds[0]) != "node_2" {
		t.Fatalf("external change not reloaded: inbounds=%+v", inbounds)
	}

	// Corrupt external content still gets quarantined to .broken and rebuilt.
	if err := os.WriteFile(configPath, []byte(`{"inbounds":[`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(configPath, time.Now(), time.Now().Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	rebuilt, err := mgr.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(rebuilt.inbounds()) != 0 {
		t.Fatalf("rebuilt skeleton should have no inbounds: %+v", rebuilt.inbounds())
	}
	if _, err := os.Stat(configPath + ".broken"); err != nil {
		t.Fatalf("corrupt config not backed up to .broken: %v", err)
	}
}

func TestTelemetryFeaturesSatisfiedTracksCachedConfig(t *testing.T) {
	dir := t.TempDir()
	bin, _ := writeCountingXrayBinary(t, dir)
	configPath := filepath.Join(dir, "xray.json")
	mgr := NewManager(bin, configPath, "127.0.0.1:10085", newCountingRunner(true, "inst"))
	ready := `{"stats":{},"policy":{"levels":{"0":{"statsUserUplink":true,"statsUserDownlink":true,"statsUserOnline":true}},"system":{"statsInboundUplink":true,"statsInboundDownlink":true}},"api":{"tag":"api","listen":"127.0.0.1:10085","services":["HandlerService","StatsService"]},"inbounds":[]}`
	if err := os.WriteFile(configPath, []byte(ready), 0o600); err != nil {
		t.Fatal(err)
	}
	if !mgr.TelemetryFeaturesSatisfied() {
		t.Fatal("fresh telemetry-ready config reported unsatisfied")
	}
	if err := os.WriteFile(configPath, []byte(`{"stats":{},"policy":{},"api":{},"inbounds":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(configPath, time.Now(), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if mgr.TelemetryFeaturesSatisfied() {
		t.Fatal("cache did not pick up external config downgrade")
	}
}

func TestCommitConfigCachesValidationAndSkipsNoopRewrite(t *testing.T) {
	dir := t.TempDir()
	bin, countPath := writeCountingXrayBinary(t, dir)
	configPath := filepath.Join(dir, "xray.json")
	mgr := NewManager(bin, configPath, "127.0.0.1:10085", newCountingRunner(true, "inst"))

	configA := fullConfig{"log": json.RawMessage(`{"loglevel":"warning"}`)}
	configB := fullConfig{"log": json.RawMessage(`{"loglevel":"error"}`)}
	if err := mgr.commitConfig(configA); err != nil {
		t.Fatal(err)
	}
	if got := countInvocations(t, countPath); got != 1 {
		t.Fatalf("first commit validation invocations = %d, want 1", got)
	}
	infoBefore, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	// No-op commit: identical content must not rewrite the file or spawn xray.
	if err := mgr.commitConfig(configA); err != nil {
		t.Fatal(err)
	}
	infoAfter, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !infoAfter.ModTime().Equal(infoBefore.ModTime()) {
		t.Fatal("identical commit rewrote config.json")
	}
	if got := countInvocations(t, countPath); got != 1 {
		t.Fatalf("no-op commit validation invocations = %d, want 1", got)
	}

	if err := mgr.commitConfig(configB); err != nil {
		t.Fatal(err)
	}
	if got := countInvocations(t, countPath); got != 2 {
		t.Fatalf("second distinct config validation invocations = %d, want 2", got)
	}
	// Returning to a previously validated config hash reuses the cached result.
	if err := mgr.commitConfig(configA); err != nil {
		t.Fatal(err)
	}
	if got := countInvocations(t, countPath); got != 2 {
		t.Fatalf("cached hash validation invocations = %d, want 2", got)
	}
	if raw, err := os.ReadFile(configPath); err != nil || !strings.Contains(string(raw), "warning") {
		t.Fatalf("config after cached commit = %s err=%v", raw, err)
	}
	// Binary upgrades clear the validation cache; the next commit validates again.
	mgr.clearValidationCache()
	if err := mgr.commitConfig(configB); err != nil {
		t.Fatal(err)
	}
	if got := countInvocations(t, countPath); got != 3 {
		t.Fatalf("validation invocations after cache clear = %d, want 3", got)
	}
}

func TestCommitConfigDoesNotRememberFailedValidation(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "xray")
	countPath := filepath.Join(dir, "test-calls")
	script := fmt.Sprintf(`#!/bin/sh
echo run >> %q
if [ -f %q ]; then exit 0; fi
exit 1
`, countPath, filepath.Join(dir, "allow"))
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "xray.json")
	mgr := NewManager(bin, configPath, "127.0.0.1:10085", newCountingRunner(true, "inst"))
	cand := fullConfig{"log": json.RawMessage(`{"loglevel":"warning"}`)}
	if err := mgr.commitConfig(cand); err == nil {
		t.Fatal("expected validation failure")
	}
	if _, err := os.Stat(configPath); !os.IsNotExist(err) {
		t.Fatalf("failed commit left config file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "allow"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mgr.commitConfig(cand); err != nil {
		t.Fatalf("retry after allowing validation: %v", err)
	}
	if got := countInvocations(t, countPath); got != 2 {
		t.Fatalf("failed validation was cached: invocations=%d, want 2", got)
	}
}

type recordingAlter struct {
	Tag   string
	Kind  string
	Email string
}

type recordingHandlerService struct {
	command.UnimplementedHandlerServiceServer
	alters atomic.Int32
	mu     sync.Mutex
	events []recordingAlter
}

func (h *recordingHandlerService) AlterInbound(_ context.Context, req *command.AlterInboundRequest) (*command.AlterInboundResponse, error) {
	h.alters.Add(1)
	event := recordingAlter{Tag: req.GetTag()}
	if op := req.GetOperation(); op != nil {
		switch {
		case strings.Contains(op.GetType(), "AddUserOperation"):
			var add command.AddUserOperation
			if proto.Unmarshal(op.GetValue(), &add) == nil && add.GetUser() != nil {
				event.Kind = "add"
				event.Email = add.GetUser().GetEmail()
			}
		case strings.Contains(op.GetType(), "RemoveUserOperation"):
			var remove command.RemoveUserOperation
			if proto.Unmarshal(op.GetValue(), &remove) == nil {
				event.Kind = "remove"
				event.Email = remove.GetEmail()
			}
		}
	}
	h.mu.Lock()
	h.events = append(h.events, event)
	h.mu.Unlock()
	return &command.AlterInboundResponse{}, nil
}

func (h *recordingHandlerService) snapshot() []recordingAlter {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]recordingAlter(nil), h.events...)
}

func startRecordingHandler(t *testing.T) (string, *recordingHandlerService) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	handler := &recordingHandlerService{}
	server := grpc.NewServer()
	command.RegisterHandlerServiceServer(server, handler)
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(func() {
		server.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String(), handler
}

func seedUserBatchConfig(t *testing.T, m *Manager, seedUUIDs []string) {
	t.Helper()
	clients := make([]map[string]any, 0, len(seedUUIDs))
	for _, uuid := range seedUUIDs {
		clients = append(clients, map[string]any{"id": uuid, "email": uuid})
	}
	inbounds := make([]json.RawMessage, 0, 2)
	for _, tag := range []string{"node_1", "node_2"} {
		raw, err := json.Marshal(map[string]any{
			"tag": tag, "listen": "0.0.0.0", "port": 10001, "protocol": "vless",
			"settings": map[string]any{"clients": clients, "decryption": "none"},
		})
		if err != nil {
			t.Fatal(err)
		}
		inbounds = append(inbounds, raw)
	}
	fc := m.skeleton()
	fc.setInbounds(inbounds)
	b, err := json.MarshalIndent(fc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.configPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	m.invalidateConfigCache()
}

func TestApplyUserMutationsBatchesConfigCommitAndHotConnection(t *testing.T) {
	dir := t.TempDir()
	bin, countPath := writeCountingXrayBinary(t, dir)
	apiAddr, handler := startRecordingHandler(t)
	runner := newCountingRunner(true, "inst")
	mgr := NewManager(bin, filepath.Join(dir, "xray.json"), apiAddr, runner)
	seedUUIDs := []string{"seed-0", "seed-1", "seed-2", "seed-3", "seed-4"}
	seedUserBatchConfig(t, mgr, seedUUIDs)

	origGRPC := newGRPCClient
	defer func() { newGRPCClient = origGRPC }()
	var created atomic.Int32
	newGRPCClient = func(target string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
		created.Add(1)
		return origGRPC(target, opts...)
	}

	params := map[string]shared.UserNodeParams{
		"node_1": {Protocol: shared.ProtocolVLESS},
		"node_2": {Protocol: shared.ProtocolVLESS},
	}
	var mutations []UserMutation
	for i := 0; i < 20; i++ {
		mutations = append(mutations, UserMutation{
			UUID: fmt.Sprintf("user-%02d", i), Add: true, Params: params,
		})
	}
	for _, uuid := range seedUUIDs {
		mutations = append(mutations, UserMutation{UUID: uuid, Add: false, Params: params})
	}
	errs := mgr.ApplyUserMutations(mutations)
	for i, err := range errs {
		if err != nil {
			t.Fatalf("mutation %d failed: %v", i, err)
		}
	}
	if got := countInvocations(t, countPath); got != 1 {
		t.Fatalf("batch validation invocations = %d, want 1", got)
	}
	if got := created.Load(); got != 1 {
		t.Fatalf("hot gRPC connections created = %d, want 1 reused singleton", got)
	}
	if got := handler.alters.Load(); got != int32(len(mutations)*2) {
		t.Fatalf("AlterInbound calls = %d, want %d", got, len(mutations)*2)
	}
	raw, err := os.ReadFile(mgr.configPath)
	if err != nil {
		t.Fatal(err)
	}
	var fc fullConfig
	if err := json.Unmarshal(raw, &fc); err != nil {
		t.Fatal(err)
	}
	for _, inbound := range fc.inbounds() {
		var parsed struct {
			Tag      string `json:"tag"`
			Settings struct {
				Clients []struct {
					Email string `json:"email"`
				} `json:"clients"`
			} `json:"settings"`
		}
		if err := json.Unmarshal(inbound, &parsed); err != nil {
			t.Fatal(err)
		}
		if len(parsed.Settings.Clients) != 20 {
			t.Fatalf("%s clients = %d, want 20", parsed.Tag, len(parsed.Settings.Clients))
		}
		seen := map[string]bool{}
		for _, client := range parsed.Settings.Clients {
			if strings.HasPrefix(client.Email, "seed-") {
				t.Fatalf("removed seed user still present on %s: %s", parsed.Tag, client.Email)
			}
			seen[client.Email] = true
		}
		for i := 0; i < 20; i++ {
			if !seen[fmt.Sprintf("user-%02d", i)] {
				t.Fatalf("added user missing on %s", parsed.Tag)
			}
		}
	}

	// Re-applying already-present users is a no-op: no new validation subprocess.
	again := []UserMutation{{UUID: "user-00", Add: true, Params: params}}
	if errs := mgr.ApplyUserMutations(again); len(errs) != 1 || errs[0] != nil {
		t.Fatalf("idempotent batch errs = %v", errs)
	}
	if got := countInvocations(t, countPath); got != 1 {
		t.Fatalf("idempotent user batch invoked validation: %d", got)
	}

	// A later single user mutation still uses the same cached model/connection
	// and validates each newly distinct candidate once.
	if err := mgr.AddUser("user-extra", params); err != nil {
		t.Fatal(err)
	}
	if got := countInvocations(t, countPath); got != 2 {
		t.Fatalf("editing validation invocations = %d, want 2", got)
	}
	if got := created.Load(); got != 1 {
		t.Fatalf("hot gRPC connections created after follow-up = %d, want 1", got)
	}

	// Failure rollback: unreachable hot API + failing restart must restore the
	// exact pre-batch config and report an error for every changed mutation.
	mgr2 := NewManager(bin, filepath.Join(dir, "xray2.json"), "127.0.0.1:1", &failingRestartRunner{})
	seedUserBatchConfig(t, mgr2, seedUUIDs)
	before, err := os.ReadFile(mgr2.configPath)
	if err != nil {
		t.Fatal(err)
	}
	failed := mgr2.ApplyUserMutations([]UserMutation{{UUID: "rollback-user", Add: true, Params: params}})
	if len(failed) != 1 || failed[0] == nil {
		t.Fatalf("expected rollback error, got %v", failed)
	}
	after, err := os.ReadFile(mgr2.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("failed batch did not restore previous config:\nbefore=%s\nafter=%s", before, after)
	}
}
