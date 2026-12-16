package route

import (
	"crypto/sha256"
	"sync"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
)

// 提示表的三道上限：短 TTL、隔离维度上限、单维度渠道上限。
// 键来自请求，不设上限会被刷模型名撑爆内存；没有 TTL 则一次缺模型永久排开一家。
const (
	modelUnavailableTTL          = 60 * time.Second
	modelUnavailableMaxScopes    = 512
	modelUnavailableMaxProviders = 8
)

// ModelUnavailableScope 是「上游声明不认识这个模型」提示的隔离维度。
// keyID、入站格式、请求模型缺一不可：上游对 A key 的模型表与 B key 无关，
// chat 线不认的模型也不代表 responses 线不认。
type ModelUnavailableScope struct {
	KeyID  int64
	Format convert.ClientFormat
	Model  string
}

// ModelUnavailableHints 记录「上游刚用结构化错误码声明本 key 在本渠道不认识这个模型」的
// 短时提示，供选路在有替代候选时软让位。
//
// 只在进程内、有 TTL、过期即自愈：不写 Redis/DB、不起后台任务。读侧每请求只查本请求
// 维度那一格，不扫整张表；写侧偶尔清过期项。nil 即未装配：不记也不查。
type ModelUnavailableHints struct {
	mu           sync.Mutex
	scopes       map[modelUnavailableKey]map[int64]time.Time
	clock        func() time.Time
	ttl          time.Duration
	maxScopes    int
	maxProviders int
}

// modelUnavailableKey 的模型名只以摘要参与，表里不留原文，键长也不随模型名变化。
type modelUnavailableKey struct {
	keyID  int64
	format convert.ClientFormat
	model  [sha256.Size]byte
}

// NewModelUnavailableHints 构造提示表；now 为 nil 时用 time.Now。
func NewModelUnavailableHints(now func() time.Time) *ModelUnavailableHints {
	if now == nil {
		now = time.Now
	}
	return &ModelUnavailableHints{
		scopes:       make(map[modelUnavailableKey]map[int64]time.Time),
		clock:        now,
		ttl:          modelUnavailableTTL,
		maxScopes:    modelUnavailableMaxScopes,
		maxProviders: modelUnavailableMaxProviders,
	}
}

// MarkUnavailable 记一条「该渠道对该 (key, 协议, 模型) 刚报过 model_not_found」提示。
// 只该由已证明的结构化错误调用；空模型或非法渠道 id 不记（那会变成对一家的全局封禁）。
func (h *ModelUnavailableHints) MarkUnavailable(scope ModelUnavailableScope, providerID int64) {
	if h == nil || providerID <= 0 || scope.Model == "" {
		return
	}
	key := modelUnavailableKeyOf(scope)
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.clock()
	entries, ok := h.scopes[key]
	if !ok {
		if len(h.scopes) >= h.maxScopes {
			h.evictLocked(now)
		}
		entries = make(map[int64]time.Time, 1)
		h.scopes[key] = entries
	} else if len(entries) >= h.maxProviders {
		if _, exists := entries[providerID]; !exists {
			// 单维度额度满：腾出最早到期的那家。额度取 8，正常场景远达不到。
			var oldestID int64
			var oldest time.Time
			for id, expiry := range entries {
				if oldest.IsZero() || expiry.Before(oldest) {
					oldestID, oldest = id, expiry
				}
			}
			delete(entries, oldestID)
		}
	}
	entries[providerID] = now.Add(h.ttl)
}

// UnavailableProviders 给出该隔离维度下仍在提示期内的渠道集合；无提示时返回 nil。
// 顺手清掉本格内已过期的渠道（到期即自动恢复，无需定时任务）。
func (h *ModelUnavailableHints) UnavailableProviders(scope ModelUnavailableScope) map[int64]bool {
	if h == nil || scope.Model == "" {
		return nil
	}
	key := modelUnavailableKeyOf(scope)
	h.mu.Lock()
	defer h.mu.Unlock()
	entries, ok := h.scopes[key]
	if !ok {
		return nil
	}
	now := h.clock()
	active := make(map[int64]bool, len(entries))
	for id, expiry := range entries {
		if expiry.After(now) {
			active[id] = true
			continue
		}
		delete(entries, id)
	}
	if len(entries) == 0 {
		delete(h.scopes, key)
	}
	if len(active) == 0 {
		return nil
	}
	return active
}

// evictLocked 清过期项；仍满则让最早到期的维度腾位。只在写入路径调用。
func (h *ModelUnavailableHints) evictLocked(now time.Time) {
	for key, entries := range h.scopes {
		for id, expiry := range entries {
			if !expiry.After(now) {
				delete(entries, id)
			}
		}
		if len(entries) == 0 {
			delete(h.scopes, key)
		}
	}
	if len(h.scopes) < h.maxScopes {
		return
	}
	var oldestKey modelUnavailableKey
	var oldest time.Time
	for key, entries := range h.scopes {
		for _, expiry := range entries {
			if oldest.IsZero() || expiry.Before(oldest) {
				oldestKey, oldest = key, expiry
			}
		}
	}
	delete(h.scopes, oldestKey)
}

func modelUnavailableKeyOf(scope ModelUnavailableScope) modelUnavailableKey {
	return modelUnavailableKey{
		keyID:  scope.KeyID,
		format: scope.Format,
		model:  sha256.Sum256([]byte(scope.Model)),
	}
}

// softenModelUnavailable 在基础与健康过滤之后，把命中提示的渠道从合格池里让开。
// 只有仍有一家合格候选时才真的剔除（无替代时 fail-open 保留全部）；返回实际让位的
// 渠道集，供会话绑定与前缀亲和短路核对。
func (s *Selector) softenModelUnavailable(
	req Request,
	dc *DecisionContext,
	healthy []Provider,
) ([]Provider, map[int64]bool) {
	if s.opts.ModelUnavailable == nil || req.Model == "" || len(healthy) < 2 {
		return healthy, nil
	}
	hinted := s.opts.ModelUnavailable.UnavailableProviders(ModelUnavailableScope{
		KeyID:  req.KeyID,
		Format: req.Format,
		Model:  req.Model,
	})
	if len(hinted) == 0 {
		return healthy, nil
	}
	kept := make([]Provider, 0, len(healthy))
	skipped := make(map[int64]bool, len(hinted))
	records := make([]Filtered, 0, len(hinted))
	for _, provider := range healthy {
		if !hinted[provider.ID] {
			kept = append(kept, provider)
			continue
		}
		skipped[provider.ID] = true
		records = append(records, Filtered{
			ID:      provider.ID,
			Name:    provider.Name,
			Reason:  ReasonUpstreamModelUnavailable,
			Details: string(ReasonUpstreamModelUnavailable),
		})
	}
	if len(kept) == 0 {
		// 全部合格候选都在提示期：没有可替代者，fail-open 回到合法候选。
		return healthy, nil
	}
	dc.FilteredProviders = append(dc.FilteredProviders, records...)
	return kept, skipped
}
