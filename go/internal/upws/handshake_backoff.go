package upws

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// DowngradeHandshakeBackoff：同一（供应商、端点、出站凭据）组合连续远端握手失败后，
// 本轮仍在退避窗口内，未发起握手，按原路径直接回落 HTTP。
//
// 这是**内部原因**：Attempted 为假，调用方不写降级留痕（与端点负缓存同语义），
// 故不进入面向仪表盘的 Node `downgradeReason` 取值域——取值带 internal 后缀是为了
// 让读日志的人一眼看出它不是那个跨语言数据契约的一部分。
const DowngradeHandshakeBackoff Downgrade = "ws_handshake_backoff_internal"

const (
	// handshakeBackoffThreshold 是触发退避所需的连续远端失败次数：前两次仍照常尝试，
	// 第三次失败后才开始等待——单次抖动（偶发 5xx 或一次探测超时）不值得退避。
	handshakeBackoffThreshold = 3
	// handshakeBackoffBase 是首次退避等待。
	handshakeBackoffBase = 15 * time.Second
	// handshakeBackoffMax 是退避等待上限：与端点负缓存同量级，不把端点长期钉死。
	handshakeBackoffMax = 5 * time.Minute
	// handshakeBackoffIdleTTL 是失败状态的空闲过期：超过这么久没有新的失败就整体丢弃，
	// 下次失败从零计数。必须显著大于 handshakeBackoffMax，否则探测者还没等到窗口到期，
	// 状态就先被清掉、退避形同虚设。
	handshakeBackoffIdleTTL = 10 * time.Minute
	// maxHandshakeBackoffEntries 是退避表容量上界（固定容量，满载淘汰最早过期项）。
	maxHandshakeBackoffEntries = 1024
)

// credentialHeaderNames 是参与隔离指纹的凭据头（与 forward.ProtectedAuthHeaderNames 同集合）。
//
// 只取凭据：session-id / thread-id / x-client-request-id 等逐轮变化的头一旦纳入，
// 每次请求都会算出新键，退避永远累积不起来；而不同凭据之间必须隔离——
// 一条密钥被拒（401/403）不该让同端点上的其它密钥跟着少走 WS。
var credentialHeaderNames = []string{"authorization", "x-api-key", "x-goog-api-key"}

// handshakeBackoffEntry 是一个隔离键上的连续失败状态。字段只在 Dialer.mu 内读写。
type handshakeBackoffEntry struct {
	// failures 是连续远端握手失败次数；握手成功即整条删除。
	failures int
	// nextProbeAt 之前不放行新握手；到达后放行**一次**探测（由 probing 互斥）。
	nextProbeAt time.Time
	// probing 为真表示已有一条探测握手在途：并发请求不得再拨，避免失败时蜂拥。
	probing bool
	// expiresAt 是空闲过期时刻，只由失败时间推进。
	expiresAt time.Time
}

// handshakeBackoffDelay 计算第 failures 次连续失败后的等待：15s 起倍增，封顶 5 分钟。
func handshakeBackoffDelay(failures int) time.Duration {
	if failures <= handshakeBackoffThreshold {
		return handshakeBackoffBase
	}
	delay := handshakeBackoffBase
	for step := handshakeBackoffThreshold; step < failures; step++ {
		delay *= 2
		if delay >= handshakeBackoffMax {
			return handshakeBackoffMax
		}
	}
	return delay
}

// handshakeBackoffKey 生成退避状态的隔离键：供应商、端点、目标 URL、出站凭据指纹。
//
// 指纹只保留 SHA-256 十六进制摘要：退避表常驻进程内存，任何原始密钥都不得落进来。
func handshakeBackoffKey(req Request, target string) string {
	sum := sha256.New()
	fmt.Fprintf(sum, "provider=%d\nendpoint=%d\nendpoint_url=%s\ntarget=%s\n",
		req.ProviderID, req.EndpointID, endpointKey(req.EndpointURL), target)
	for _, name := range credentialHeaderNames {
		values := headerValuesFold(req.Headers, name)
		if len(values) == 0 {
			continue
		}
		sort.Strings(values)
		fmt.Fprintf(sum, "%s:", name)
		for _, value := range values {
			sum.Write([]byte(strings.TrimSpace(value)))
			sum.Write([]byte{0x1f})
		}
		sum.Write([]byte{'\n'})
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// headerValuesFold 按名大小写无关地收集头的全部取值。
func headerValuesFold(header http.Header, name string) []string {
	var values []string
	for key, entries := range header {
		if !strings.EqualFold(key, name) {
			continue
		}
		values = append(values, entries...)
	}
	return values
}

// shouldRecordHandshakeFailure 判定一次握手失败是否计入退避。
//
// 不计的两类：
//   - 端点明确不支持升级（404/405/426/501）：它走既有的 5 分钟端点级负缓存，
//     两套状态不混用，否则同一次失败会被两处记忆、语义互相污染。
//   - 本地请求构造错误（例如鉴权头含非法字符）：问题在**本次请求**，不代表远端连续失败。
//
// 计入的是「不明确但确实落在远端」的失败：非 101 但非明确不支持的拒绝、握手超时、连上即断。
func shouldRecordHandshakeFailure(err error, resp *http.Response) bool {
	if err == nil || isLocalHandshakeError(err) {
		return false
	}
	return !isUpgradeUnsupportedResponse(resp)
}

// allowHandshake 判定本轮能否新建握手；放行探测时占用 probing 名额。
//
// 只在「已有连续失败且未到探测时刻」时返回 false。锁内只做常数级状态推进，
// 网络 IO 一律在锁外——这把锁同时保护端点负缓存，不能跨拨号持有。
func (d *Dialer) allowHandshake(key string) bool {
	if d == nil || key == "" {
		return true
	}
	now := d.options.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	entry := d.backoff[key]
	if entry == nil {
		return true
	}
	if !now.Before(entry.expiresAt) {
		delete(d.backoff, key)
		return true
	}
	if entry.failures < handshakeBackoffThreshold {
		return true
	}
	if now.Before(entry.nextProbeAt) || entry.probing {
		return false
	}
	entry.probing = true
	return true
}

// recordHandshakeFailure 记一次可归因的远端握手失败，并推进退避窗口。
func (d *Dialer) recordHandshakeFailure(key string) {
	if d == nil || key == "" {
		return
	}
	now := d.options.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	entry := d.backoff[key]
	if entry == nil {
		d.expireBackoffLocked(now)
		entry = &handshakeBackoffEntry{}
		d.backoff[key] = entry
	}
	entry.failures++
	entry.probing = false
	entry.expiresAt = now.Add(handshakeBackoffIdleTTL)
	entry.nextProbeAt = time.Time{}
	if entry.failures >= handshakeBackoffThreshold {
		entry.nextProbeAt = now.Add(handshakeBackoffDelay(entry.failures))
	}
}

// recordHandshakeSuccess 清掉该键的失败状态：握手真的通了，退避立刻结束。
func (d *Dialer) recordHandshakeSuccess(key string) {
	if d == nil || key == "" {
		return
	}
	d.mu.Lock()
	delete(d.backoff, key)
	d.mu.Unlock()
}

// releaseHandshakeProbe 在不可归因的结果（上下文取消等）后归还探测名额：
// 这类结果不算失败，也不该继续占着单探测位。
func (d *Dialer) releaseHandshakeProbe(key string) {
	if d == nil || key == "" {
		return
	}
	d.mu.Lock()
	if entry := d.backoff[key]; entry != nil {
		entry.probing = false
	}
	d.mu.Unlock()
}

// expireBackoffLocked 先清过期项；仍在上界处则淘汰最早到期的条目（失败计数与到期同向）。
func (d *Dialer) expireBackoffLocked(now time.Time) {
	if len(d.backoff) < maxHandshakeBackoffEntries {
		return
	}
	for key, entry := range d.backoff {
		if !now.Before(entry.expiresAt) {
			delete(d.backoff, key)
		}
	}
	if len(d.backoff) < maxHandshakeBackoffEntries {
		return
	}
	evictKey := ""
	var evictAt time.Time
	for key, entry := range d.backoff {
		if evictKey == "" || entry.expiresAt.Before(evictAt) {
			evictKey, evictAt = key, entry.expiresAt
		}
	}
	if evictKey != "" {
		delete(d.backoff, evictKey)
	}
}
