package xray

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/xtls/xray-core/app/proxyman/command"
	statscommand "github.com/xtls/xray-core/app/stats/command"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/proxy/trojan"
	"github.com/xtls/xray-core/proxy/vless"
	"github.com/xtls/xray-core/proxy/vmess"

	"lattix/shared"
)

// rpcTimeout 是单次 gRPC 调用的超时。
const rpcTimeout = 5 * time.Second

// HotClient 是 xray gRPC API 客户端（§6 热操作主路径）：
// AddInbound / AlterInbound（AddUser/RemoveUserOperation，零重启增删用户）/ RemoveInbound，
// 以及 StatsService 流量计数器查询（§13 遥测）。
// gRPC ClientConn 为单例长连接：懒建连、跨越多次 RPC 复用，出错时重建，Close 清理（RC3）。
type HotClient struct {
	addr string

	mu   sync.Mutex
	conn *grpc.ClientConn
}

// newGRPCClient 便于测试统计/注入连接创建行为。
var newGRPCClient = grpc.NewClient

// NewHotClient 创建指向 api inbound（dokodemo-door）的客户端。
func NewHotClient(addr string) *HotClient {
	return &HotClient{addr: addr}
}

func (c *HotClient) getConn() (*grpc.ClientConn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		return c.conn, nil
	}
	conn, err := newGRPCClient(c.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	c.conn = conn
	return conn, nil
}

func (c *HotClient) resetConn(bad *grpc.ClientConn) {
	c.mu.Lock()
	if c.conn == bad {
		c.conn = nil
	}
	c.mu.Unlock()
	if bad != nil {
		_ = bad.Close()
	}
}

// Close 关闭并清理持久化 gRPC 连接（可重复调用）。
func (c *HotClient) Close() error {
	c.mu.Lock()
	conn := c.conn
	c.conn = nil
	c.mu.Unlock()
	if conn == nil {
		return nil
	}
	return conn.Close()
}

// Reset 主动失效当前持久化 gRPC 连接；下一次热操作会懒建新连接。
// xray 重启/升级/重建后由 Manager 调用，避免复用半开或指向旧进程的连接。
func (c *HotClient) Reset() {
	_ = c.Close()
}

// Invalidate 与 Reset 等价，便于语义化调用。
func (c *HotClient) Invalidate() {
	c.Reset()
}

func (c *HotClient) callConn(fn func(ctx context.Context, conn *grpc.ClientConn) error) error {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		conn, err := c.getConn()
		if err != nil {
			cancel()
			return err
		}
		err = fn(ctx, conn)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		if !shouldResetHotConn(err) {
			return err
		}
		c.resetConn(conn)
		if attempt == 0 && shouldRetryHotCall(err) {
			// 连接可能因 xray 重启进入半开/瞬态错误：重建连接后安全重试一次，
			// 再失败才交由 Manager 降级重启。
			continue
		}
		return err
	}
	return lastErr
}

// shouldResetHotConn 在传输/连接类错误后重建持久化连接；业务/兼容性错误保留连接。
func shouldResetHotConn(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled {
		return false
	}
	switch status.Code(err) {
	case codes.Unimplemented, codes.InvalidArgument, codes.NotFound,
		codes.AlreadyExists, codes.FailedPrecondition, codes.PermissionDenied:
		return false
	default:
		return true
	}
}

// shouldRetryHotCall 判断是否值得在重建连接后重试一次：仅连接断开/瞬态传输错误
// 重试，业务错误与不可用语义错误不重试。
func shouldRetryHotCall(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Aborted, codes.Unknown:
		return true
	default:
		return false
	}
}

func (c *HotClient) call(fn func(ctx context.Context, h command.HandlerServiceClient) error) error {
	return c.callConn(func(ctx context.Context, conn *grpc.ClientConn) error {
		return fn(ctx, command.NewHandlerServiceClient(conn))
	})
}

// QueryStats 拉取 xray 全部流量计数器（计数器名 → 自 xray 启动的累计值，§13）。
func (c *HotClient) QueryStats() (map[string]int64, error) {
	out := map[string]int64{}
	err := c.callConn(func(ctx context.Context, conn *grpc.ClientConn) error {
		resp, err := statscommand.NewStatsServiceClient(conn).QueryStats(ctx, &statscommand.QueryStatsRequest{})
		if err != nil {
			return err
		}
		for _, s := range resp.GetStat() {
			out[s.GetName()] = s.GetValue()
		}
		return nil
	})
	return out, err
}

// QueryOnlineUsers 拉取全部在线用户及源 IP（StatsService.GetUsersStats，一次 RPC 覆盖全部用户）。
// 老 xray 核心无 GetUsersStats API 时（如 latest 对齐的 v26.3.27）回退到
// GetAllOnlineUsers + GetStatsOnlineIpList（在线 IP 集合语义一致，代价为每在线用户一次 RPC）；
// 更老核心（无在线用户 API）返回 Unimplemented 等错误，由调用方降级。
func (c *HotClient) QueryOnlineUsers() ([]shared.OnlineUserStat, error) {
	out := []shared.OnlineUserStat{}
	err := c.callConn(func(ctx context.Context, conn *grpc.ClientConn) error {
		client := statscommand.NewStatsServiceClient(conn)
		resp, err := client.GetUsersStats(ctx, &statscommand.GetUsersStatsRequest{})
		if err != nil {
			if status.Code(err) == codes.Unimplemented {
				out, err = queryOnlineUsersLegacy(ctx, client)
				return err
			}
			return err
		}
		for _, u := range resp.GetUsers() {
			if u == nil || u.Email == "" {
				continue
			}
			stat := shared.OnlineUserStat{User: u.Email}
			for _, ip := range u.GetIps() {
				if ip == nil || ip.Ip == "" {
					continue
				}
				stat.IPs = append(stat.IPs, ip.Ip)
				if ip.LastSeen > 0 {
					if stat.LastSeen == nil {
						stat.LastSeen = map[string]int64{}
					}
					if ip.LastSeen > stat.LastSeen[ip.Ip] {
						stat.LastSeen[ip.Ip] = ip.LastSeen
					}
				}
			}
			sort.Strings(stat.IPs)
			out = append(out, stat)
		}
		return nil
	})
	return out, err
}

// queryOnlineUsersLegacy 老核心回退实现：GetAllOnlineUsers 一次 RPC 拿在线用户集合，
// 再逐个 GetStatsOnlineIpList 拿该用户在线 IP 列表。老核心返回的在线用户是完整
// online map key（user>>>email>>>online），需切出 email；查询间隙用户下线等竞态
// 导致单用户失败时跳过该用户，不中断整帧。
func queryOnlineUsersLegacy(ctx context.Context, client statscommand.StatsServiceClient) ([]shared.OnlineUserStat, error) {
	usersResp, err := client.GetAllOnlineUsers(ctx, &statscommand.GetAllOnlineUsersRequest{})
	if err != nil {
		return nil, err
	}
	out := []shared.OnlineUserStat{}
	for _, key := range usersResp.GetUsers() {
		if ctx.Err() != nil {
			break
		}
		_, rest, _ := strings.Cut(key, ">>>")
		email, _, _ := strings.Cut(rest, ">>>")
		if email == "" {
			continue
		}
		ipsResp, err := client.GetStatsOnlineIpList(ctx, &statscommand.GetStatsRequest{Name: key})
		if err != nil {
			continue
		}
		stat := shared.OnlineUserStat{User: email}
		for ip, lastSeen := range ipsResp.GetIps() {
			stat.IPs = append(stat.IPs, ip)
			if lastSeen > 0 {
				if stat.LastSeen == nil {
					stat.LastSeen = map[string]int64{}
				}
				if lastSeen > stat.LastSeen[ip] {
					stat.LastSeen[ip] = lastSeen
				}
			}
		}
		sort.Strings(stat.IPs)
		out = append(out, stat)
	}
	return out, nil
}

// ReplaceInbound 幂等地下发 inbound：先移除同 tag 旧 inbound（不存在属预期），再添加。
// inbound 为填充后的 xray inbound JSON，经 infra/conf 转为 protobuf。
func (c *HotClient) ReplaceInbound(tag string, inbound json.RawMessage) error {
	return c.call(func(ctx context.Context, h command.HandlerServiceClient) error {
		_, _ = h.RemoveInbound(ctx, &command.RemoveInboundRequest{Tag: tag})
		var ic conf.InboundDetourConfig
		if err := json.Unmarshal(inbound, &ic); err != nil {
			return fmt.Errorf("解析 inbound 配置: %w", err)
		}
		pb, err := ic.Build()
		if err != nil {
			return fmt.Errorf("构建 inbound 配置: %w", err)
		}
		if _, err := h.AddInbound(ctx, &command.AddInboundRequest{Inbound: pb}); err != nil {
			return fmt.Errorf("AddInbound: %w", err)
		}
		return nil
	})
}

// RemoveInbound 热删除一个 inbound。
func (c *HotClient) RemoveInbound(tag string) error {
	return c.call(func(ctx context.Context, h command.HandlerServiceClient) error {
		if _, err := h.RemoveInbound(ctx, &command.RemoveInboundRequest{Tag: tag}); err != nil {
			return fmt.Errorf("RemoveInbound: %w", err)
		}
		return nil
	})
}

// AddUser 向指定 inbound 热加入一个用户（AlterInbound AddUserOperation，零重启，§6）。
// 仅 vless/vmess/trojan 支持热操作；其余协议返回错误，由 Manager 回退重启兜底。
func (c *HotClient) AddUser(tag string, p shared.UserNodeParams, uuid string) error {
	return c.AddUserCredential(tag, p, shared.ClientCredential{ID: uuid, Email: uuid})
}

// RemoveUser 从指定 inbound 热移除一个用户（RemoveUserOperation 按 email 匹配）。
func (c *HotClient) RemoveUser(tag string, p shared.UserNodeParams, uuid string) error {
	return c.RemoveUserCredential(tag, p, shared.ClientCredential{ID: uuid, Email: uuid})
}

// AddUserCredential 热加入带独立凭据/统计身份的用户（设备专属凭据）。
func (c *HotClient) AddUserCredential(tag string, p shared.UserNodeParams, credential shared.ClientCredential) error {
	return c.alterCredential(tag, p, credential, true)
}

// RemoveUserCredential 按统计身份（email）热移除用户；设备身份只需 Email。
func (c *HotClient) RemoveUserCredential(tag string, p shared.UserNodeParams, credential shared.ClientCredential) error {
	return c.alterCredential(tag, p, credential, false)
}

func (c *HotClient) alterCredential(tag string, p shared.UserNodeParams, credential shared.ClientCredential, add bool) error {
	if p.Protocol != shared.ProtocolVLESS &&
		p.Protocol != shared.ProtocolVMess && p.Protocol != shared.ProtocolTrojan {
		return fmt.Errorf("协议 %s 不支持热操作用户", p.Protocol)
	}
	identity := credential.Email
	if identity == "" {
		identity = credential.ID
	}
	if add && credential.ID == "" {
		return fmt.Errorf("热加用户缺少凭据 ID")
	}
	return c.call(func(ctx context.Context, h command.HandlerServiceClient) error {
		var op *serial.TypedMessage
		if add {
			op = serial.ToTypedMessage(&command.AddUserOperation{
				User: &protocol.User{
					Email:   identity,
					Account: userAccount(p, credential.ID),
				},
			})
		} else {
			op = serial.ToTypedMessage(&command.RemoveUserOperation{Email: identity})
		}
		if _, err := h.AlterInbound(ctx, &command.AlterInboundRequest{Tag: tag, Operation: op}); err != nil {
			return fmt.Errorf("AlterInbound(%s): %w", tag, err)
		}
		return nil
	})
}

// userAccount 按协议构造热加用户的 account（与 config 文件中的用户条目一致）。
func userAccount(p shared.UserNodeParams, credentialID string) *serial.TypedMessage {
	switch p.Protocol {
	case shared.ProtocolVMess:
		return serial.ToTypedMessage(&vmess.Account{Id: credentialID})
	case shared.ProtocolTrojan:
		return serial.ToTypedMessage(&trojan.Account{Password: credentialID})
	default: // vless
		return serial.ToTypedMessage(&vless.Account{Id: credentialID, Flow: p.Flow})
	}
}
