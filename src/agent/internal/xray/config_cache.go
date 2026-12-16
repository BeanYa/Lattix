package xray

import (
	"encoding/json"
	"log"
	"os"
	"strings"
	"time"
)

// configCacheState caches the parsed in-memory config alongside the on-disk
// file metadata and content hash. m.configMu protects it; callers holding
// m.mu may lock m.configMu (lock order: m.mu → m.configMu), never the reverse.
type fileIdentity struct {
	inode uint64
	ctime time.Time
	valid bool
}

type configCacheState struct {
	valid    bool
	parsed   fullConfig
	raw      []byte
	hash     string
	modTime  time.Time
	size     int64
	identity fileIdentity
}

// metadataMatches verifies mtime+size plus inode/ctime (ctime cannot be forged
// through os.Chtimes, catching same-size external edits that preserve mtime).
// Platforms without stat identity fall back to reading and comparing sha256.
func (c *configCacheState) metadataMatches(info os.FileInfo) bool {
	if !c.valid || len(c.raw) == 0 || info == nil {
		return false
	}
	if !info.ModTime().Equal(c.modTime) || info.Size() != c.size {
		return false
	}
	current := fileIdentityFromInfo(info)
	if !c.identity.valid || !current.valid {
		return false
	}
	return c.identity.inode == current.inode && c.identity.ctime.Equal(current.ctime)
}

const validationCacheLimit = 128

func (m *Manager) invalidateConfigCache() {
	m.configMu.Lock()
	m.configCache = configCacheState{}
	m.configMu.Unlock()
}

func (m *Manager) storeConfigCache(parsed fullConfig, raw []byte, hash string) {
	info, err := os.Stat(m.configPath)
	m.configMu.Lock()
	defer m.configMu.Unlock()
	if err != nil {
		m.configCache = configCacheState{}
		return
	}
	m.configCache = configCacheState{
		valid: true, parsed: parsed, raw: append([]byte(nil), raw...),
		hash: hash, modTime: info.ModTime(), size: info.Size(),
		identity: fileIdentityFromInfo(info),
	}
}

// peekConfig returns the current parsed config (read-only view) without
// creating a skeleton for a missing file or quarantining corrupt content.
func (m *Manager) peekConfig() (fullConfig, bool) {
	m.configMu.Lock()
	defer m.configMu.Unlock()
	info, err := os.Stat(m.configPath)
	if err != nil {
		return nil, false
	}
	if m.configCache.metadataMatches(info) {
		return m.configCache.parsed, true
	}
	b, err := os.ReadFile(m.configPath)
	if err != nil {
		return nil, false
	}
	h := hashBytes(b)
	if m.configCache.valid && m.configCache.hash == h {
		m.configCache.modTime = info.ModTime()
		m.configCache.size = info.Size()
		m.configCache.raw = b
		m.configCache.identity = fileIdentityFromInfo(info)
		return m.configCache.parsed, true
	}
	var fc fullConfig
	if err := json.Unmarshal(b, &fc); err != nil {
		return nil, false
	}
	m.configCache = configCacheState{
		valid: true, parsed: fc, raw: b, hash: h,
		modTime: info.ModTime(), size: info.Size(),
		identity: fileIdentityFromInfo(info),
	}
	return fc, true
}

// previousConfigBytes returns the bytes currently on disk for the rollback
// backup without an extra read when the cache matches the file metadata.
func (m *Manager) previousConfigBytes() ([]byte, error) {
	m.configMu.Lock()
	defer m.configMu.Unlock()
	info, err := os.Stat(m.configPath)
	if err != nil {
		return nil, err
	}
	if m.configCache.metadataMatches(info) {
		return append([]byte(nil), m.configCache.raw...), nil
	}
	return os.ReadFile(m.configPath)
}

// configHashForStat returns the current disk config hash, refreshing cache
// metadata when content is unchanged and invalidating the parsed cache when a
// different external write is observed.
func (m *Manager) configHashForStat(info os.FileInfo) (string, error) {
	m.configMu.Lock()
	defer m.configMu.Unlock()
	if m.configCache.metadataMatches(info) {
		return m.configCache.hash, nil
	}
	b, err := os.ReadFile(m.configPath)
	if err != nil {
		return "", err
	}
	h := hashBytes(b)
	if m.configCache.valid && m.configCache.hash == h {
		m.configCache.modTime = info.ModTime()
		m.configCache.size = info.Size()
		m.configCache.raw = b
		m.configCache.identity = fileIdentityFromInfo(info)
		return h, nil
	}
	// External change: drop the parsed snapshot so the next loadConfig re-reads
	// and applies drift sanitization instead of serving stale parsed state.
	m.configCache = configCacheState{}
	return h, nil
}

// configFileMatchesHash reports whether the current disk file still matches a
// validated candidate hash (used to skip no-op rewrites/validation).
func (m *Manager) configFileMatchesHash(hash string) bool {
	m.configMu.Lock()
	defer m.configMu.Unlock()
	if !m.configCache.valid || m.configCache.hash != hash {
		return false
	}
	info, err := os.Stat(m.configPath)
	if err != nil {
		return false
	}
	if !m.configCache.metadataMatches(info) {
		return false
	}
	if info.Mode().Perm() != 0o600 {
		if err := os.Chmod(m.configPath, 0o600); err != nil {
			return false
		}
		if refreshed, err := os.Stat(m.configPath); err == nil {
			info = refreshed
			m.configCache.modTime = info.ModTime()
			m.configCache.size = info.Size()
			m.configCache.identity = fileIdentityFromInfo(info)
		}
	}
	return true
}

// guardianConfigUsable reports whether config.json exists and parses as JSON,
// so the crash guardian never loops restarting xray against a missing config.
func (m *Manager) guardianConfigUsable() bool {
	fc, ok := m.peekConfig()
	return ok && fc != nil
}

func (m *Manager) validationCached(hash string) bool {
	m.validationMu.Lock()
	defer m.validationMu.Unlock()
	_, ok := m.validationCache[hash]
	return ok
}

func (m *Manager) rememberValidated(hash string) {
	m.validationMu.Lock()
	defer m.validationMu.Unlock()
	if m.validationCache == nil {
		m.validationCache = make(map[string]struct{})
	}
	if _, ok := m.validationCache[hash]; ok {
		return
	}
	if len(m.validationOrder) >= validationCacheLimit {
		oldest := m.validationOrder[0]
		m.validationOrder = m.validationOrder[1:]
		delete(m.validationCache, oldest)
	}
	m.validationCache[hash] = struct{}{}
	m.validationOrder = append(m.validationOrder, hash)
}

func (m *Manager) clearValidationCache() {
	m.validationMu.Lock()
	m.validationCache = nil
	m.validationOrder = nil
	m.validationMu.Unlock()
}

// sanitizeDriftedConfig builds a clean skeleton retaining only managed node
// inbounds (external drift repair base), then merges persisted chain pieces.
func (m *Manager) sanitizeDriftedConfig(fc fullConfig) fullConfig {
	san := m.skeleton()
	var kept []json.RawMessage
	for _, raw := range fc.inbounds() {
		if strings.HasPrefix(inboundTag(raw), "node_") {
			kept = append(kept, raw)
		}
	}
	san.setInbounds(kept)
	log.Printf("xray: 配置漂移修复，以净化配置为基（保留 %d 个节点 inbound）", len(kept))
	return m.mergePieces(san)
}
