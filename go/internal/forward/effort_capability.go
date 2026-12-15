package forward

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/rectify"
	"github.com/fanxcv/claude-code-hub-go/go/internal/specialsettings"
)

// 本文件把「这家渠道 × 实际模型 × 端点/凭据 × 协议 实际支持的思考档位枚举」
// 做成短期、有界、可过期的进程内记忆。它只做两件事：
//   - 收到明确的 400/422 支持档枚举拒绝时记住上游声明的支持档集合；
//   - 后续同范围请求的档位不在该集合内时，发往该渠道前跳过拨号，改走既有选路换支持的候选。
// 绝不改写下发强度：关闭/降档不在本文件职责内。

const (
	effortCapabilityTTL        = 15 * time.Minute
	effortCapabilityMaxEntries = 1024
)

type effortCapabilityKey struct {
	providerID     int64
	providerType   convert.ProviderType
	modelHash      [32]byte
	endpointID     int64
	endpointHash   [32]byte
	credentialHash [32]byte
	protocol       convert.WireProtocol
}

type effortCapabilityEntry struct {
	supported []string
	expiresAt time.Time
}

type effortCapabilityCache struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	entries    map[effortCapabilityKey]effortCapabilityEntry
}

func newEffortCapabilityCache(ttl time.Duration, maxEntries int) *effortCapabilityCache {
	if ttl <= 0 {
		ttl = effortCapabilityTTL
	}
	if maxEntries <= 0 {
		maxEntries = effortCapabilityMaxEntries
	}
	return &effortCapabilityCache{
		ttl:        ttl,
		maxEntries: maxEntries,
		entries:    make(map[effortCapabilityKey]effortCapabilityEntry),
	}
}

var defaultEffortCapabilityCache = newEffortCapabilityCache(effortCapabilityTTL, effortCapabilityMaxEntries)

func (c *effortCapabilityCache) lookup(key effortCapabilityKey, now time.Time) ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if !now.Before(entry.expiresAt) {
		delete(c.entries, key)
		return nil, false
	}
	return entry.supported, true
}

func (c *effortCapabilityCache) remember(key effortCapabilityKey, supported []string, now time.Time) {
	if len(supported) == 0 {
		return
	}
	copied := append([]string(nil), supported...)
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.maxEntries {
		c.evictLocked(now)
	}
	c.entries[key] = effortCapabilityEntry{supported: copied, expiresAt: now.Add(c.ttl)}
}

func (c *effortCapabilityCache) evictLocked(now time.Time) {
	for key, entry := range c.entries {
		if !now.Before(entry.expiresAt) {
			delete(c.entries, key)
		}
	}
	for len(c.entries) >= c.maxEntries {
		var oldestKey effortCapabilityKey
		var oldest time.Time
		found := false
		for key, entry := range c.entries {
			if !found || entry.expiresAt.Before(oldest) {
				oldestKey = key
				oldest = entry.expiresAt
				found = true
			}
		}
		if !found {
			return
		}
		delete(c.entries, oldestKey)
	}
}

func planBodyContains(plan *Plan, needle []byte) bool {
	if plan.Body != nil {
		return bytes.Contains(plan.Body, needle)
	}
	if plan.parts != nil {
		return plan.parts.contains(needle)
	}
	return false
}

func planBodyMayCarryEffort(plan *Plan) bool {
	switch plan.Protocol {
	case convert.ProtocolAnthropicMessages:
		return planBodyContains(plan, []byte(`"output_config"`)) && planBodyContains(plan, []byte("effort"))
	case convert.ProtocolOpenAIResponses:
		return planBodyContains(plan, []byte(`"reasoning"`)) && planBodyContains(plan, []byte("effort"))
	case convert.ProtocolOpenAIChat:
		if planBodyContains(plan, []byte(`"reasoning_effort"`)) {
			return true
		}
		return planBodyContains(plan, []byte(`"reasoning"`)) && planBodyContains(plan, []byte("effort"))
	default:
		return false
	}
}

func planEffortBody(plan *Plan) []byte {
	if plan == nil || !planBodyMayCarryEffort(plan) {
		return nil
	}
	if plan.Body == nil && plan.parts != nil {
		return plan.MaterializedBody()
	}
	return plan.Body
}

func planActualEffort(plan *Plan) string {
	if plan == nil {
		return ""
	}
	body := planEffortBody(plan)
	if len(body) == 0 {
		return ""
	}
	forwarded := specialsettings.ForwardedTrimmedEffort(plan.Protocol, body)
	if !forwarded.Present {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(forwarded.Effort))
}

func planEffortKey(plan *Plan) (effortCapabilityKey, string, bool) {
	if plan == nil || plan.planInput == nil {
		return effortCapabilityKey{}, "", false
	}
	effort := planActualEffort(plan)
	if effort == "" {
		return effortCapabilityKey{}, "", false
	}
	model := ""
	if plan.Redirect != nil && strings.TrimSpace(plan.Redirect.Target) != "" {
		model = strings.TrimSpace(plan.Redirect.Target)
	} else {
		model = strings.TrimSpace(plan.planInput.Client.Model)
	}
	if model == "" {
		if text, ok := planBodyModel(plan); ok {
			model = text
		}
	}
	if model == "" {
		return effortCapabilityKey{}, "", false
	}
	provider := plan.planInput.Target.Provider
	endpoint := plan.planInput.Target.Endpoint
	baseURL := strings.TrimSpace(endpoint.URL)
	if baseURL == "" {
		baseURL = strings.TrimSpace(provider.URL)
	}
	if baseURL == "" {
		baseURL = plan.URL
	}
	key := effortCapabilityKey{
		providerID:     provider.ID,
		providerType:   provider.Type,
		modelHash:      sha256.Sum256([]byte(model)),
		endpointID:     endpoint.ID,
		endpointHash:   sha256.Sum256([]byte(baseURL)),
		credentialHash: sha256.Sum256([]byte(provider.Key)),
		protocol:       plan.Protocol,
	}
	return key, effort, true
}

func planBodyModel(plan *Plan) (string, bool) {
	body := plan.Body
	if body == nil && plan.parts != nil {
		body = plan.MaterializedBody()
	}
	if len(body) == 0 {
		return "", false
	}
	tree, err := convert.ParseJSON(body)
	if err != nil || !tree.IsObject() {
		return "", false
	}
	text, ok := tree.StringField("model")
	if !ok {
		return "", false
	}
	text = strings.TrimSpace(text)
	return text, text != ""
}

func lookupKnownUnsupportedEffort(plan *Plan, now time.Time) (string, []string, bool) {
	key, effort, ok := planEffortKey(plan)
	if !ok {
		return "", nil, false
	}
	supported, found := defaultEffortCapabilityCache.lookup(key, now)
	if !found || slices.Contains(supported, effort) {
		return "", nil, false
	}
	return effort, supported, true
}

func effortCapabilityMessage(effort string, supported []string) string {
	message := fmt.Sprintf("思考强度参数不匹配：reasoning.effort / reasoning_effort=%q 不受当前可用渠道支持", effort)
	if len(supported) > 0 {
		message += "（支持档位: " + strings.Join(supported, ", ") + "）"
	}
	return message + "，请改用受支持的档位或其他可用渠道"
}

func newEffortCapabilityFailure(plan *Plan, provider Provider, endpoint Endpoint, attempt int, effort string, supported []string) *Failure {
	endpointURL := ""
	if plan != nil {
		endpointURL = plan.URL
	}
	return &Failure{
		Category:     CategoryProviderUnsupportedInput,
		StatusCode:   http.StatusBadRequest,
		Message:      effortCapabilityMessage(effort, supported),
		Internal:     true,
		ProviderID:   provider.ID,
		ProviderName: provider.Name,
		EndpointID:   endpoint.ID,
		EndpointURL:  endpointURL,
		Attempt:      attempt,
	}
}

// effortCapabilityFailure 是唯一的学习入口：真实 400/422 明确拒绝且列枚举时记住，
// 并返回不含原始错误体/凭据的安全诊断失败。
func (d Deps) effortCapabilityFailure(plan *Plan, outcome *AttemptOutcome, status int, body string) *Failure {
	key, effort, ok := planEffortKey(plan)
	if !ok {
		return nil
	}
	supported, refused := rectify.DetectReasoningEffortRefusal(status, body, effort)
	if !refused {
		return nil
	}
	defaultEffortCapabilityCache.remember(key, supported, d.now())

	provider := plan.planInput.Target.Provider
	endpoint := plan.planInput.Target.Endpoint
	providerID := provider.ID
	providerName := provider.Name
	endpointID := endpoint.ID
	attempt := 0
	if outcome != nil {
		if outcome.ProviderID != 0 {
			providerID = outcome.ProviderID
		}
		if outcome.ProviderName != "" {
			providerName = outcome.ProviderName
		}
		if outcome.EndpointID != 0 {
			endpointID = outcome.EndpointID
		}
		attempt = outcome.Attempt
	}
	d.logger().Warn("forward.effort_capability.refused", map[string]any{
		"provider_id": providerID,
		"endpoint_id": endpointID,
		"protocol":    string(plan.Protocol),
		"effort":      effort,
		"supported":   supported,
	})
	return newEffortCapabilityFailure(plan, Provider{ID: providerID, Name: providerName}, Endpoint{ID: endpointID}, attempt, effort, supported)
}
