package store

import (
	"context"
	"sync"
	"time"

	"lattix/shared"
)

// storeCaches 保存低频只读设置、热点派生值与身份缓存的进程内副本。所有缓存均
// 由对应写入路径精准失效（SetSetting / DeleteSetting / ApplySettings / 更新方法）。
type storeCaches struct {
	settingsMu sync.RWMutex
	settings   map[string]string

	panelIDMu  sync.RWMutex
	panelID    string
	panelIDSet bool

	trafficLocMu    sync.RWMutex
	trafficLocValid bool
	trafficLocName  string
	trafficLoc      *time.Location

	timezoneLocMu    sync.RWMutex
	timezoneLocValid bool
	timezoneLocName  string
	timezoneLoc      *time.Location

	agentMu    sync.RWMutex
	agentValid bool
	agent      shared.AgentSettings

	defaultServerMu    sync.RWMutex
	defaultServerValid bool
	defaultServer      shared.ServerSettings
	defaultServerRev   int64

	exchangeMu          sync.RWMutex
	exchangeValid       bool
	exchange            []ExchangeRate
	customExchangeMu    sync.RWMutex
	customExchangeValid bool
	customExchange      []CustomExchangeRate
}

// cachedSettingKeys 是允许进程内缓存的低频只读设置键（热路径每次请求读取，写少读多）。
// 认证密钥类（admin_pass_bcrypt / session_secret）刻意不缓存，保持数据库不可用时
// 失败关闭的语义。
var cachedSettingKeys = map[string]bool{
	SettingTimezone:                     true,
	SettingTrafficTimezone:              true,
	SettingReportingCurrency:            true,
	SettingExchangeInspection:           true,
	SettingExchangeRateCache:            true,
	SettingAgentSettings:                true,
	SettingServerSettings:               true,
	SettingReleaseInspection:            true,
	SettingBillingInspection:            true,
	SettingSubDefaultConfig:             true,
	SettingPanelShort:                   true,
	SettingPublicURL:                    true,
	SettingSubTitle:                     true,
	SettingSubAnnouncement:              true,
	SettingSubUpdateInterval:            true,
	SettingSubPlanName:                  true,
	SettingSubAppURL:                    true,
	SettingRequestLogLevel:              true,
	SettingOperationLogLimit:            true,
	SettingRequestLogMaxMB:              true,
	SettingClientCacheTTL:               true,
	SettingTrafficHistoryKeep:           true,
	SettingTrafficStatsRetentionDays:    true,
	SettingCatalogProbeRegion:           true,
	SettingCDNNodeCatalog:               true,
	SettingCDNNodeCatalogStatus:         true,
	SettingSubscriptionReconcileVersion: true,
}

func (s *Store) invalidateSetting(key string) {
	s.caches.settingsMu.Lock()
	if s.caches.settings != nil {
		delete(s.caches.settings, key)
	}
	s.caches.settingsMu.Unlock()
	switch key {
	case SettingAgentSettings:
		s.caches.agentMu.Lock()
		s.caches.agentValid = false
		s.caches.agent = shared.AgentSettings{}
		s.caches.agentMu.Unlock()
	case SettingServerSettings:
		s.caches.defaultServerMu.Lock()
		s.caches.defaultServerValid = false
		s.caches.defaultServer = shared.ServerSettings{}
		s.caches.defaultServerRev = 0
		s.caches.defaultServerMu.Unlock()
	case SettingTrafficTimezone:
		s.caches.trafficLocMu.Lock()
		s.caches.trafficLocValid = false
		s.caches.trafficLoc = nil
		s.caches.trafficLocName = ""
		s.caches.trafficLocMu.Unlock()
	case SettingTimezone:
		s.caches.timezoneLocMu.Lock()
		s.caches.timezoneLocValid = false
		s.caches.timezoneLoc = nil
		s.caches.timezoneLocName = ""
		s.caches.timezoneLocMu.Unlock()
	}
}

func (s *Store) cacheSetting(key, value string) {
	if !cachedSettingKeys[key] {
		return
	}
	s.caches.settingsMu.Lock()
	if s.caches.settings == nil {
		s.caches.settings = map[string]string{}
	}
	s.caches.settings[key] = value
	s.caches.settingsMu.Unlock()
}

func (s *Store) trafficLocation(ctx context.Context) (string, *time.Location) {
	s.caches.trafficLocMu.RLock()
	if s.caches.trafficLocValid {
		name, loc := s.caches.trafficLocName, s.caches.trafficLoc
		s.caches.trafficLocMu.RUnlock()
		return name, loc
	}
	s.caches.trafficLocMu.RUnlock()

	name, _ := s.GetSetting(ctx, SettingTrafficTimezone)
	if name == "" {
		name = DefaultTrafficTimezone
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		name = DefaultTrafficTimezone
		loc = mustLocation(DefaultTrafficTimezone)
	}
	s.caches.trafficLocMu.Lock()
	if !s.caches.trafficLocValid {
		s.caches.trafficLocName = name
		s.caches.trafficLoc = loc
		s.caches.trafficLocValid = true
	}
	s.caches.trafficLocMu.Unlock()
	return name, loc
}

// TimezoneLocation 返回面板显示/计费时区（SettingTimezone，未设置或非法 = time.Local），
// 结果按设置变更失效缓存，避免每次遥测/列表渲染重复 LoadLocation。
func (s *Store) TimezoneLocation(ctx context.Context) *time.Location {
	s.caches.timezoneLocMu.RLock()
	if s.caches.timezoneLocValid {
		loc := s.caches.timezoneLoc
		s.caches.timezoneLocMu.RUnlock()
		return loc
	}
	s.caches.timezoneLocMu.RUnlock()

	name, _ := s.GetSetting(ctx, SettingTimezone)
	var loc *time.Location = time.Local
	if name != "" {
		if loaded, err := time.LoadLocation(name); err == nil {
			loc = loaded
		}
	}
	s.caches.timezoneLocMu.Lock()
	if !s.caches.timezoneLocValid {
		s.caches.timezoneLocName = name
		s.caches.timezoneLoc = loc
		s.caches.timezoneLocValid = true
	}
	s.caches.timezoneLocMu.Unlock()
	return loc
}
