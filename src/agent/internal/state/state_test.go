package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestConnectionStateTransitions(t *testing.T) {
	legal := []struct{ from, to string }{
		{ConnStateConnecting, ConnStateOnline},
		{ConnStateConnecting, ConnStateBackoff},
		{ConnStateConnecting, ConnStateAuthRejected},
		{ConnStateOnline, ConnStateConnecting},
		{ConnStateOnline, ConnStateBackoff},
		{ConnStateOnline, ConnStateAuthRejected},
		{ConnStateBackoff, ConnStateConnecting},
		{ConnStateBackoff, ConnStateAuthRejected},
	}
	for _, c := range legal {
		if !ValidConnectionTransition(c.from, c.to) {
			t.Errorf("缺少转换边 %s → %s", c.from, c.to)
		}
	}
	illegal := []struct{ from, to string }{
		{ConnStateAuthRejected, ConnStateOnline},
		{ConnStateAuthRejected, ConnStateBackoff},
		{ConnStateAuthRejected, ConnStateConnecting},
		{ConnStateBackoff, ConnStateOnline}, // 退避后必须先拨号
		{ConnStateOnline, "unknown"},
		{"", ConnStateOnline},
	}
	for _, c := range illegal {
		if ValidConnectionTransition(c.from, c.to) {
			t.Errorf("非法转换未被拒绝 %s → %s", c.from, c.to)
		}
	}
	// 同状态幂等。
	if !ValidConnectionTransition(ConnStateOnline, ConnStateOnline) {
		t.Fatal("同状态转换应幂等允许")
	}
}

func TestConnectionStatusSerializesState(t *testing.T) {
	raw, err := json.Marshal(ConnectionStatus{
		Connected: true, State: ConnStateOnline, Panel: "https://panel", ServerID: 7,
		AgentVersion: "v1", PID: 42, ChangedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out["state"] != ConnStateOnline {
		t.Fatalf("state = %v", out["state"])
	}
	// 旧写入（无 state）反序列化兼容：空值合法。
	var legacy ConnectionStatus
	if err := json.Unmarshal([]byte(`{"connected":false}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.State != "" || legacy.Connected {
		t.Fatalf("legacy = %+v", legacy)
	}
}

func TestUpdatingConnectionTransitions(t *testing.T) {
	for _, edge := range [][2]string{{"online", "updating"}, {"updating", "online"}, {"updating", "backoff"}, {"updating", "connecting"}, {"updating", "auth_rejected"}} {
		if !ValidConnectionTransition(edge[0], edge[1]) {
			t.Errorf("missing upgrade transition %s -> %s", edge[0], edge[1])
		}
	}
	if ValidConnectionTransition("auth_rejected", "updating") {
		t.Fatal("terminal rejected credentials cannot start updating")
	}
}

func assertCorruptBackup(t *testing.T, path, wantContent string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("corrupt file %s still present: %v", path, err)
	}
	matches, err := filepath.Glob(path + ".corrupt.*")
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("corrupt backups = %v, want exactly one", matches)
	}
	raw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != wantContent {
		t.Fatalf("backup content = %q, want %q", raw, wantContent)
	}
	if !strings.HasPrefix(filepath.Base(matches[0]), filepath.Base(path)+".corrupt.") {
		t.Fatalf("backup name = %q", matches[0])
	}
}

func TestLoadCorruptStateBacksUpAndReturnsCleanState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	corrupt := `{"token":"long-lived-token","server_id":42,`
	if err := os.WriteFile(path, []byte(corrupt), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := Load(path)
	if err != nil {
		t.Fatalf("Load returned error for corrupt JSON: %v", err)
	}
	if st == nil || st.Token != "" || st.ServerID != 0 || len(st.ChainPieces) != 0 {
		t.Fatalf("state after corrupt load = %+v, want clean zero state", st)
	}
	assertCorruptBackup(t, path, corrupt)
}

func TestLoadCorruptSettingsBackUpAndUseDefaults(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.json")
	settingsCorrupt := `{"schema_version":1,"agent":`
	if err := os.WriteFile(settingsPath, []byte(settingsCorrupt), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := LoadSettings(settingsPath)
	if err != nil {
		t.Fatalf("LoadSettings returned error for corrupt JSON: %v", err)
	}
	if doc.SchemaVersion != 0 || doc.Agent.Revision != 0 {
		t.Fatalf("settings after corrupt load = %+v, want zero defaults", doc)
	}
	assertCorruptBackup(t, settingsPath, settingsCorrupt)

	serverPath := filepath.Join(dir, "server-settings.json")
	serverCorrupt := `{"not":"valid`
	if err := os.WriteFile(serverPath, []byte(serverCorrupt), 0o600); err != nil {
		t.Fatal(err)
	}
	serverDoc, err := LoadServerSettings(serverPath)
	if err != nil {
		t.Fatalf("LoadServerSettings returned error for corrupt JSON: %v", err)
	}
	if serverDoc.SchemaVersion != 0 || serverDoc.Revision != 0 {
		t.Fatalf("server settings after corrupt load = %+v, want zero defaults", serverDoc)
	}
	assertCorruptBackup(t, serverPath, serverCorrupt)
}

func TestLoadEmptySettingsUsesDefaultsWithoutCorruptBackup(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name string
		path string
		load func(string) error
	}{
		{
			name: "settings",
			path: filepath.Join(dir, "settings.json"),
			load: func(path string) error {
				doc, err := LoadSettings(path)
				if err != nil {
					return err
				}
				if doc.SchemaVersion != 0 || doc.Agent.Revision != 0 {
					return fmt.Errorf("non-zero defaults: %+v", doc)
				}
				return nil
			},
		},
		{
			name: "server-settings",
			path: filepath.Join(dir, "server-settings.json"),
			load: func(path string) error {
				doc, err := LoadServerSettings(path)
				if err != nil {
					return err
				}
				if doc.SchemaVersion != 0 || doc.Revision != 0 {
					return fmt.Errorf("non-zero defaults: %+v", doc)
				}
				return nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, content := range []string{"", "  \n\t"} {
				if err := os.WriteFile(tc.path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := tc.load(tc.path); err != nil {
					t.Fatalf("load empty settings: %v", err)
				}
				matches, _ := filepath.Glob(tc.path + ".corrupt.*")
				if len(matches) != 0 {
					t.Fatalf("empty settings created corrupt backups: %v", matches)
				}
			}
		})
	}
}

// The upgrade executor can publish connection.json while the session loop
// commits refreshed credentials. Run with -race to protect that boundary.
func TestConnectionServerIDDuringCredentialCommit(t *testing.T) {
	st := &State{}
	path := filepath.Join(t.TempDir(), "state.json")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := int64(1); i <= 20; i++ {
			if err := SaveWith(path, st, func(s *State) { s.ServerID = i }); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for {
		id := st.ConnectionServerID()
		if id < 0 || id > 20 {
			t.Fatalf("invalid server ID %d", id)
		}
		select {
		case <-done:
			return
		default:
		}
	}
}
