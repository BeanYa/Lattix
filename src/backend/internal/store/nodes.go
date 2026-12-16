package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// 节点状态机（§6）：pending → applying → active | failed。
const (
	NodeStatusPending  = "pending"
	NodeStatusApplying = "applying"
	NodeStatusActive   = "active"
	NodeStatusFailed   = "failed"
)

// Node 是 nodes 表的一行（§4）；ServerAlias、ServerAddress 来自 servers 联表。
type Node struct {
	ID             int64
	Name           string
	ServerID       int64
	ServerAlias    string
	ServerAddress  string // 服务器公网地址（订阅用，§9）
	Protocol       string
	Port           *int // nil = Agent 自动挑选空闲端口（§7）
	ConfigTemplate json.RawMessage
	RealizedConfig json.RawMessage // nil = 尚未生效
	Status         string
	Error          string
	CreatedAt      time.Time
}

const nodeCols = `n.id, n.name, n.server_id, s.alias, s.address, n.protocol, n.port, n.config_template, n.realized_config, n.status, n.error, n.created_at`

func scanNode(row interface{ Scan(...any) error }) (*Node, error) {
	var n Node
	var port sql.NullInt64
	var tmpl string
	var realized, nerr sql.NullString
	err := row.Scan(&n.ID, &n.Name, &n.ServerID, &n.ServerAlias, &n.ServerAddress, &n.Protocol, &port, &tmpl, &realized, &n.Status, &nerr, &n.CreatedAt)
	if err != nil {
		return nil, err
	}
	if port.Valid {
		p := int(port.Int64)
		n.Port = &p
	}
	n.ConfigTemplate = json.RawMessage(tmpl)
	if realized.Valid {
		n.RealizedConfig = json.RawMessage(realized.String)
	}
	n.Error = nerr.String
	return &n, nil
}

// InsertNode 插入一个节点（pending），port 为 nil 表示 Agent 自动挑选空闲端口（§7）。
func (s *Store) InsertNode(ctx context.Context, name string, serverID int64, protocol string, port *int, template json.RawMessage) (int64, error) {
	res, err := s.conn.ExecContext(ctx,
		`INSERT INTO nodes (name, server_id, protocol, port, config_template) VALUES (?, ?, ?, ?, ?)`,
		name, serverID, protocol, port, string(template))
	if err != nil {
		return 0, fmt.Errorf("insert node: %w", err)
	}
	return res.LastInsertId()
}

// ListNodes 列出全部节点（联表带服务器别名，按 id 升序）。
func (s *Store) ListNodes(ctx context.Context) ([]Node, error) {
	rows, err := s.conn.QueryContext(ctx,
		`SELECT `+nodeCols+` FROM nodes n JOIN servers s ON s.id = n.server_id ORDER BY n.id`)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	defer rows.Close()
	var out []Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, fmt.Errorf("scan node: %w", err)
		}
		out = append(out, *n)
	}
	return out, rows.Err()
}

// NodeByID 按 id 查找节点。
func (s *Store) NodeByID(ctx context.Context, id int64) (*Node, error) {
	n, err := scanNode(s.conn.QueryRowContext(ctx,
		`SELECT `+nodeCols+` FROM nodes n JOIN servers s ON s.id = n.server_id WHERE n.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query node: %w", err)
	}
	return n, nil
}

// SetNodeApplying 节点进入 applying（apply_node 已下发）。
// pending/failed/active 可转入：active 为管理员修复（repair）重放生效配置（§17）。
func (s *Store) SetNodeApplying(ctx context.Context, id int64) error {
	result, err := s.conn.ExecContext(ctx,
		`UPDATE nodes SET status = ?, error = NULL WHERE id = ? AND status IN (?, ?, ?)`,
		NodeStatusApplying, id, NodeStatusPending, NodeStatusFailed, NodeStatusActive)
	if err != nil {
		return err
	}
	if n, nerr := result.RowsAffected(); nerr != nil {
		return nerr
	} else if n == 0 {
		return fmt.Errorf("%w: node %d cannot transition to applying", ErrStateTransition, id)
	}
	return nil
}

// SetNodeActive 节点生效，记录 Agent 上报的实际生效值（§7）。
// 仅 pending/applying 可转入；终态回执（重复 ack/死信后迟到回执）不得翻写。
func (s *Store) SetNodeActive(ctx context.Context, id int64, realized json.RawMessage) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx,
		`UPDATE nodes SET status = ?, realized_config = ?, error = NULL
		 WHERE id = ? AND status IN (?, ?)`,
		NodeStatusActive, string(realized), id, NodeStatusPending, NodeStatusApplying)
	if err != nil {
		return err
	}
	if n, nerr := result.RowsAffected(); nerr != nil {
		return nerr
	} else if n == 0 {
		return fmt.Errorf("%w: node %d cannot transition to active", ErrStateTransition, id)
	}
	if err := enqueuePublishOutboxTx(ctx, tx, fmt.Sprintf("node:%d:active", id),
		OutboxKindNodePublished, id, map[string]any{"node_id": id}); err != nil {
		return err
	}
	return tx.Commit()
}

// SetNodeFailed 节点失败，携带错误详情（面板提供重试按钮，§6）。
// 仅 pending/applying/active 可转入（active 失败保留重试入口；测试夹具亦依赖）。
func (s *Store) SetNodeFailed(ctx context.Context, id int64, errMsg string) error {
	result, err := s.conn.ExecContext(ctx,
		`UPDATE nodes SET status = ?, error = ? WHERE id = ? AND status IN (?, ?, ?)`,
		NodeStatusFailed, errMsg, id, NodeStatusPending, NodeStatusApplying, NodeStatusActive)
	if err != nil {
		return err
	}
	if n, nerr := result.RowsAffected(); nerr != nil {
		return nerr
	} else if n == 0 {
		return fmt.Errorf("%w: node %d cannot transition to failed", ErrStateTransition, id)
	}
	return nil
}

// DeleteNode 删除一个节点（remove_node 已由面板先行下发，§5）；同时清理用户关联（§16）。
func (s *Store) DeleteNode(ctx context.Context, id int64) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM user_nodes WHERE node_id = ?`,
		`DELETE FROM nodes WHERE id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return fmt.Errorf("delete node: %w", err)
		}
	}
	return tx.Commit()
}
