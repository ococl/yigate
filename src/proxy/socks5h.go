package proxy

import (
	"errors"
	"fmt"
	"net"
)

const socks5hRoutePrefix = "socks5h:"

// ErrSocks5HNoUpstream 表示当前没有任何启用的 SOCKS5 上游可用于重定向。
// 调用方据此把 socks5h_redirect 当作未开启处理，静默回退到普通路由。
var ErrSocks5HNoUpstream = errors.New("no socks5 upstream available for socks5h redirect")

// SetSocks5HAvailable 注入"当前是否存在可用 SOCKS5 上游"的判定。
// 未注入时按配置字面值生效（兼容不装配 UpstreamManager 的场景）。
func (r *Router) SetSocks5HAvailable(fn func(names []string) bool) {
	if r == nil {
		return
	}
	r.socks5hAvail = fn
}

// Socks5HEnabled 报告 socks5h 重定向是否应生效。
//
// 配置开启但没有任何可用 SOCKS5 上游时等价于未开启：直接走普通路由，
// 既不做无谓的拨号尝试，也不产生"socks5h redirect failed"的告警噪音。
func (r *Router) Socks5HEnabled() bool {
	if r == nil || !r.socks5h.Enabled {
		return false
	}
	if fn := r.socks5hAvail; fn != nil && !fn(r.socks5h.Upstreams) {
		return false
	}
	return true
}

// Socks5HApplies 报告当前路由决策是否允许启用 socks5h 重定向。
//
// socks5h 把域名交给上游解析，本质上等价于走代理，因此只能在决策允许走代理时启用：
//   - proxy / proxy_first：允许
//   - auto：跟随全局 auto.mode，proxy_first 时允许
//   - direct / direct_first / deny：禁止，避免绕过直连规则
//
// 入口必须先 Decide 再用本方法判断，确保 direct 规则不会被 socks5h 抢先绕过。
func (r *Router) Socks5HApplies(decision RouteDecision) bool {
	if !r.Socks5HEnabled() {
		return false
	}
	switch decision.Action {
	case ActionProxy, ActionProxyFirst:
		return true
	case ActionAuto:
		return r.autoMode(decision) == "proxy_first"
	default:
		return false
	}
}

func (r *Router) DialSocks5H(target string, mgr *UpstreamManager, sourceIP ...string) (net.Conn, error) {
	if r == nil || !r.socks5h.Enabled {
		return nil, fmt.Errorf("socks5h redirect is disabled")
	}
	// 没有任何可用的 SOCKS5 上游：返回可识别的哨兵错误，让调用方
	// 静默回退，而不是当成一次真实的重定向失败去告警。
	if mgr == nil || mgr.Socks5AttemptCount(r.socks5h.Upstreams) == 0 {
		return nil, ErrSocks5HNoUpstream
	}
	if err := r.CheckTarget(target); err != nil {
		return nil, err
	}
	sip := ""
	if len(sourceIP) > 0 {
		sip = sourceIP[0]
	}
	key := socks5hRoutePrefix + routeCacheKeyFor(target, "", sip, r.socks5h.Upstreams)
	if entry, ok := r.cache.Get(key); ok && entry.Action == ActionProxy && entry.UpstreamName != "" {
		if up := mgr.Socks5ByName(entry.UpstreamName); up != nil {
			conn, err := up.DialSOCKS5H(target)
			if err == nil {
				mgr.markAlive(up)
				return tagUpstream(conn, up.Name), nil
			}
			r.cache.Delete(key)
			if IsNodeFailure(err) {
				mgr.markPassiveFailure(up)
			}
		}
	}

	var lastErr error
	names := r.socks5h.Upstreams
	tried := make(map[*Upstream]struct{})
	for i := 0; i < mgr.Socks5AttemptCount(names); i++ {
		// 采用排除式选择：least_connections/哈希策略会反复选中同一个节点，
		// 仅用 tried 跳过重复项会让重试次数耗尽却始终没有换节点。
		var up *Upstream
		if sip != "" {
			up = mgr.selectSocks5Internal(names, sip, false, false, tried)
		} else {
			up = mgr.selectSocks5Internal(names, "", false, false, tried)
		}
		if up == nil {
			break
		}
		tried[up] = struct{}{}
		conn, err := up.DialSOCKS5H(target)
		if err == nil {
			mgr.markAlive(up)
			r.cache.SetProxy(key, up.Name, r.auto.CacheTTL)
			return tagUpstream(conn, up.Name), nil
		}
		lastErr = err
		if IsNodeFailure(err) {
			mgr.markPassiveFailure(up)
		}
	}
	if lastErr == nil {
		lastErr = ErrSocks5HNoUpstream
	}
	return nil, lastErr
}
