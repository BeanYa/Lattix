package sub

import (
	"context"

	"lattix/backend/internal/store"
)

// catalogSnapshot 是一次构建、严格只读的订阅目录视图：在 RegenerateAll / 批量
// 发布批次内由全部并发 worker 共享，避免按用户重复查询 servers/chains/nodes/
// endpoints/rules/templates/settings 等目录数据。构造完成后不写入任何字段/map，
// 因此并发只读访问无需加锁（-race 验证）。
type catalogSnapshot struct {
	data        *store.SubscriptionCatalog
	nodesByID   map[int64]store.Node
	loadedEpoch uint64
}

func (s *Server) loadSubscriptionCatalog(ctx context.Context) (*catalogSnapshot, error) {
	if s == nil || s.st == nil {
		return &catalogSnapshot{data: &store.SubscriptionCatalog{}, nodesByID: map[int64]store.Node{}}, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		epoch := s.catalogEpoch.Load()
		data, err := s.st.LoadSubscriptionCatalog(ctx)
		if err != nil {
			return nil, err
		}
		nodesByID := make(map[int64]store.Node, len(data.Nodes))
		for _, node := range data.Nodes {
			nodesByID[node.ID] = node
		}
		snapshot := &catalogSnapshot{data: data, nodesByID: nodesByID, loadedEpoch: epoch}
		// 加载期间若目录/入队代数已推进，重新读取，保证返回的共享快照不落后于最新变更。
		if s.catalogEpoch.Load() == epoch {
			return snapshot, nil
		}
	}
}

// freshCatalog 确保返回的目录快照不落后于当前 catalogEpoch 与调用方要求的最小
// 代数（如 pending job 入队时的 epoch）；落后时必须重新加载最新目录，禁止用过期
// 快照计算 sourceSHA 或走 allowSkip。
func (s *Server) freshCatalog(ctx context.Context, catalog *catalogSnapshot, minEpoch uint64) (*catalogSnapshot, error) {
	current := s.catalogEpoch.Load()
	if catalog != nil && catalog.loadedEpoch >= current && catalog.loadedEpoch >= minEpoch {
		return catalog, nil
	}
	return s.loadSubscriptionCatalog(ctx)
}

func (c *catalogSnapshot) nodes() []store.Node {
	if c == nil || c.data == nil {
		return nil
	}
	return c.data.Nodes
}

func (c *catalogSnapshot) serverByID(id int64) (store.Server, error) {
	if c != nil && c.data != nil {
		if server, ok := c.data.Servers[id]; ok {
			return server, nil
		}
	}
	return store.Server{}, store.ErrNotFound
}

func (c *catalogSnapshot) nodeByID(id int64) (store.Node, error) {
	if c != nil {
		if node, ok := c.nodesByID[id]; ok {
			return node, nil
		}
	}
	return store.Node{}, store.ErrNotFound
}

func (c *catalogSnapshot) chains() []store.Chain {
	if c == nil || c.data == nil {
		return nil
	}
	return c.data.Chains
}

func (c *catalogSnapshot) chainRevision(chainID int64) (store.ChainRevision, error) {
	if c != nil && c.data != nil {
		if revision, ok := c.data.ChainRevisions[chainID]; ok {
			return revision, nil
		}
	}
	return store.ChainRevision{}, store.ErrNotFound
}

func (c *catalogSnapshot) endpointByID(id int64) (store.SharedEndpoint, error) {
	if c != nil && c.data != nil {
		if endpoint, ok := c.data.Endpoints[id]; ok {
			return endpoint, nil
		}
	}
	return store.SharedEndpoint{}, store.ErrNotFound
}

func (c *catalogSnapshot) externalSubscriptions() []store.ExternalSubscription {
	if c == nil || c.data == nil {
		return nil
	}
	return c.data.ExternalSubscriptions
}

func (c *catalogSnapshot) externalChains(subscriptionID int64) []store.ExternalChain {
	if c == nil || c.data == nil {
		return nil
	}
	return c.data.ExternalChains[subscriptionID]
}

func (c *catalogSnapshot) templateByID(id string) (store.SubscriptionTemplate, error) {
	if c != nil && c.data != nil {
		if template, ok := c.data.Templates[id]; ok {
			return template, nil
		}
	}
	return store.SubscriptionTemplate{}, store.ErrNotFound
}

func (c *catalogSnapshot) templateRules(templateID, templateSHA string) []store.SubscriptionTemplateRule {
	if c == nil || c.data == nil {
		return nil
	}
	return c.data.RulesForTemplate(templateID, templateSHA)
}

func (c *catalogSnapshot) defaultConfig() store.SubscriptionDefaultConfig {
	if c == nil || c.data == nil {
		return store.SubscriptionDefaultConfig{}
	}
	return c.data.DefaultConfig
}

func (c *catalogSnapshot) panelShort() string {
	if c == nil || c.data == nil {
		return ""
	}
	return c.data.PanelShort
}

func (c *catalogSnapshot) chainExitNodeIDs() map[int64]bool {
	if c == nil || c.data == nil {
		return nil
	}
	return c.data.ChainExitNodeIDs
}

// chainItemLookup 抽象链路条目构造所需的三类目录查询，供普通 store 路径与
// 共享目录快照路径复用同一套构造/校验逻辑。
type chainItemLookup struct {
	endpoint func(id int64) (store.SharedEndpoint, error)
	server   func(id int64) (store.Server, error)
	node     func(id int64) (store.Node, error)
}

func (s *Server) storeChainItemLookup(ctx context.Context) chainItemLookup {
	return chainItemLookup{
		endpoint: func(id int64) (store.SharedEndpoint, error) {
			endpoint, err := s.st.SharedEndpointByID(ctx, id)
			if err != nil {
				return store.SharedEndpoint{}, err
			}
			return *endpoint, nil
		},
		server: func(id int64) (store.Server, error) {
			server, err := s.st.ServerByID(ctx, id)
			if err != nil {
				return store.Server{}, err
			}
			return *server, nil
		},
		node: func(id int64) (store.Node, error) {
			node, err := s.st.NodeByID(ctx, id)
			if err != nil {
				return store.Node{}, err
			}
			return *node, nil
		},
	}
}

func (c *catalogSnapshot) chainItemLookup() chainItemLookup {
	return chainItemLookup{
		endpoint: c.endpointByID,
		server:   c.serverByID,
		node:     c.nodeByID,
	}
}
