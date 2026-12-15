package dataplane

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/egress"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/guard"
	"github.com/fanxcv/claude-code-hub-go/go/internal/route"
)

const (
	checkpointOriginTTL        = 24 * time.Hour
	checkpointOriginMaxEntries = 4096
	checkpointDigestMaxItems   = 64
)

// checkpointDigest 是加密检查点内容的强摘要；只存摘要，不保留正文。
type checkpointDigest [32]byte

func checkpointDigestOf(encrypted string) checkpointDigest {
	digest := sha256.New()
	writeScopePart(digest, "checkpoint-digest:v1")
	writeScopePart(digest, encrypted)
	var out checkpointDigest
	copy(out[:], digest.Sum(nil))
	return out
}

func (i compactionItem) checkpointDigest() (checkpointDigest, bool) {
	if !i.valid() {
		return checkpointDigest{}, false
	}
	return checkpointDigestOf(i.EncryptedContent), true
}

// checkpointOrigin 是可证实的签发归属：供应商、账号凭据摘要与端点摘要。
type checkpointOrigin struct {
	providerID int64
	credential [32]byte
	endpointID int64
	endpoint   [32]byte
}

type checkpointOriginEntry struct {
	origin  checkpointOrigin
	model   string
	expires time.Time
}

type checkpointOriginKey [32]byte

type checkpointOriginCache struct {
	mu      sync.Mutex
	entries map[checkpointOriginKey]checkpointOriginEntry
	now     func() time.Time
}

func newCheckpointOriginCache(now func() time.Time) *checkpointOriginCache {
	if now == nil {
		now = time.Now
	}
	return &checkpointOriginCache{entries: map[checkpointOriginKey]checkpointOriginEntry{}, now: now}
}

func checkpointOriginCacheKey(userID, keyID int64, digest checkpointDigest) checkpointOriginKey {
	hasher := sha256.New()
	writeScopePart(hasher, "checkpoint-origin-key:v1")
	writeScopePart(hasher, strconv.FormatInt(userID, 10))
	writeScopePart(hasher, strconv.FormatInt(keyID, 10))
	writeScopePart(hasher, string(digest[:]))
	var out checkpointOriginKey
	copy(out[:], hasher.Sum(nil))
	return out
}

func (c *checkpointOriginCache) put(userID, keyID int64, digest checkpointDigest, origin checkpointOrigin, model string) {
	if c == nil || userID <= 0 || keyID <= 0 || model == "" {
		return
	}
	now := c.now()
	key := checkpointOriginCacheKey(userID, keyID, digest)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneLocked(now)
	if _, exists := c.entries[key]; !exists && len(c.entries) >= checkpointOriginMaxEntries {
		c.evictOldestLocked()
	}
	c.entries[key] = checkpointOriginEntry{
		origin:  origin,
		model:   model,
		expires: now.Add(checkpointOriginTTL),
	}
}

func (c *checkpointOriginCache) lookup(userID, keyID int64, digest checkpointDigest) (checkpointOriginEntry, bool) {
	if c == nil || userID <= 0 || keyID <= 0 {
		return checkpointOriginEntry{}, false
	}
	now := c.now()
	key := checkpointOriginCacheKey(userID, keyID, digest)
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return checkpointOriginEntry{}, false
	}
	if !now.Before(entry.expires) {
		delete(c.entries, key)
		return checkpointOriginEntry{}, false
	}
	return entry, true
}

func (c *checkpointOriginCache) pruneLocked(now time.Time) {
	for key, entry := range c.entries {
		if !now.Before(entry.expires) {
			delete(c.entries, key)
		}
	}
}

func (c *checkpointOriginCache) evictOldestLocked() {
	var oldestKey checkpointOriginKey
	var oldest time.Time
	first := true
	for key, entry := range c.entries {
		if first || entry.expires.Before(oldest) {
			oldestKey, oldest, first = key, entry.expires, false
		}
	}
	if !first {
		delete(c.entries, oldestKey)
	}
}

type checkpointConstraintKind uint8

const (
	checkpointConstraintNone checkpointConstraintKind = iota
	checkpointConstraintOrigin
	checkpointConstraintConflict
	checkpointConstraintModelMismatch
)

type checkpointConstraint struct {
	kind   checkpointConstraintKind
	origin checkpointOrigin
}

func (c checkpointConstraint) active() bool {
	return c.kind != checkpointConstraintNone
}

func (c checkpointConstraint) allowsProvider(p route.Provider) bool {
	switch c.kind {
	case checkpointConstraintNone:
		return true
	case checkpointConstraintOrigin:
		if p.ID != c.origin.providerID {
			return false
		}
		if p.CredentialDigest != c.origin.credential {
			return false
		}
		if c.origin.endpointID == 0 && checkpointEndpointFingerprint(0, p.URL) != c.origin.endpoint {
			return false
		}
		return true
	default:
		return false
	}
}

func (c checkpointConstraint) message() string {
	switch c.kind {
	case checkpointConstraintConflict:
		return "请求携带的 compaction checkpoint 归属冲突：包含多个签发上游的检查点，无法安全路由；请只保留同一签发方的 checkpoint，或移除后新开会话重试"
	case checkpointConstraintModelMismatch:
		return "请求携带的 compaction checkpoint 与当前模型不匹配，无法证实可由上游读取；请改用原模型，或移除该 checkpoint 后新开会话重试"
	default:
		return "请求携带的 compaction checkpoint 只能由原签发上游读取，但当前没有可用的兼容路由；请恢复原上游的权限、分组、模型与端点配置，或移除该 checkpoint 后新开会话重试"
	}
}

func isCheckpointResponsesPath(path string) bool {
	switch strings.ToLower(egress.NormalizePath(path)) {
	case "/v1/responses", "/v1/responses/compact":
		return true
	default:
		return false
	}
}

func checkpointFrameEventType(data string) string {
	decoder := json.NewDecoder(strings.NewReader(data))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return ""
	}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return ""
		}
		key, ok := keyToken.(string)
		if !ok {
			return ""
		}
		if key == "type" {
			var kind string
			if decoder.Decode(&kind) != nil {
				return ""
			}
			return strings.TrimSpace(kind)
		}
		var skip json.RawMessage
		if decoder.Decode(&skip) != nil {
			return ""
		}
	}
	return ""
}

func extractRequestCheckpointDigests(tree map[string]any) []checkpointDigest {
	input, ok := tree["input"].([]any)
	if !ok || len(input) == 0 {
		return nil
	}
	digests := make([]checkpointDigest, 0, 2)
	seen := map[checkpointDigest]bool{}
	for _, raw := range input {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		kind, _ := item["type"].(string)
		if kind != "compaction" {
			continue
		}
		encrypted, _ := item["encrypted_content"].(string)
		if strings.TrimSpace(encrypted) == "" {
			continue
		}
		digest := checkpointDigestOf(encrypted)
		if seen[digest] {
			continue
		}
		seen[digest] = true
		digests = append(digests, digest)
		if len(digests) >= checkpointDigestMaxItems {
			break
		}
	}
	return digests
}

func checkpointDigestsFromResponseBody(body []byte) []checkpointDigest {
	if len(body) == 0 {
		return nil
	}
	var payload compactionPayload
	if json.Unmarshal(body, &payload) != nil || !payload.completed() {
		return nil
	}
	items := payload.checkpointItems()
	digests := make([]checkpointDigest, 0, len(items))
	for _, item := range items {
		digest, ok := item.checkpointDigest()
		if !ok {
			continue
		}
		duplicate := false
		for _, existing := range digests {
			if existing == digest {
				duplicate = true
				break
			}
		}
		if !duplicate && len(digests) < checkpointDigestMaxItems {
			digests = append(digests, digest)
		}
	}
	return digests
}

func normalizeCheckpointEndpointURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return strings.TrimRight(trimmed, "/")
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.Fragment = ""
	return parsed.String()
}

func checkpointEndpointFingerprint(endpointID int64, rawURL string) [32]byte {
	digest := sha256.New()
	writeScopePart(digest, "checkpoint-endpoint:v1")
	writeScopePart(digest, strconv.FormatInt(endpointID, 10))
	writeScopePart(digest, normalizeCheckpointEndpointURL(rawURL))
	var out [32]byte
	copy(out[:], digest.Sum(nil))
	return out
}

func checkpointOriginFromAnswer(provider forward.Provider, endpoint forward.Endpoint) (checkpointOrigin, bool) {
	if provider.ID <= 0 {
		return checkpointOrigin{}, false
	}
	baseURL := endpoint.URL
	if baseURL == "" {
		baseURL = provider.URL
	}
	if baseURL == "" && endpoint.ID == 0 {
		return checkpointOrigin{}, false
	}
	return checkpointOrigin{
		providerID: provider.ID,
		credential: route.CredentialDigest(provider.Key),
		endpointID: endpoint.ID,
		endpoint:   checkpointEndpointFingerprint(endpoint.ID, baseURL),
	}, true
}

func filterCandidateForCheckpoint(candidate *forward.Candidate, origin checkpointOrigin) (*forward.Candidate, bool) {
	if candidate == nil || candidate.Provider.ID != origin.providerID {
		return nil, false
	}
	if route.CredentialDigest(candidate.Provider.Key) != origin.credential {
		return nil, false
	}
	if len(candidate.Endpoints) == 0 {
		if checkpointEndpointFingerprint(0, candidate.Provider.URL) != origin.endpoint {
			return nil, false
		}
		return candidate, true
	}
	matched := make([]forward.Endpoint, 0, len(candidate.Endpoints))
	for _, endpoint := range candidate.Endpoints {
		if checkpointEndpointFingerprint(endpoint.ID, endpoint.URL) == origin.endpoint {
			matched = append(matched, endpoint)
		}
	}
	if len(matched) == 0 {
		return nil, false
	}
	if len(matched) == len(candidate.Endpoints) {
		return candidate, true
	}
	clone := *candidate
	clone.Endpoints = matched
	clone.Provider = candidate.Provider
	clone.Provider.Endpoints = matched
	return &clone, true
}

func (h *Handler) checkpointProviderFilter(state *RequestState, body *bodyAccess) func(route.Provider) bool {
	if h == nil || state == nil || state.PC == nil || !isCheckpointResponsesPath(state.PC.Path()) {
		return nil
	}
	return func(provider route.Provider) bool {
		return h.checkpointConstraintFor(state, body).allowsProvider(provider)
	}
}

func (h *Handler) checkpointConstraintFor(state *RequestState, body *bodyAccess) checkpointConstraint {
	if h == nil || state == nil {
		return checkpointConstraint{}
	}
	state.checkpointOnce.Do(func() {
		state.checkpoint = h.calculateCheckpointConstraint(state, body)
	})
	return state.checkpoint
}

func (h *Handler) calculateCheckpointConstraint(state *RequestState, body *bodyAccess) checkpointConstraint {
	if h == nil || h.checkpoints == nil || state == nil || state.PC == nil || body == nil {
		return checkpointConstraint{}
	}
	if !isCheckpointResponsesPath(state.PC.Path()) {
		return checkpointConstraint{}
	}
	auth, ok := state.PC.Auth()
	if !ok || auth.UserID <= 0 || auth.KeyID <= 0 {
		return checkpointConstraint{}
	}
	tree, err := body.json()
	if err != nil || tree == nil {
		return checkpointConstraint{}
	}
	digests := extractRequestCheckpointDigests(tree)
	if len(digests) == 0 {
		return checkpointConstraint{}
	}
	model := strings.TrimSpace(bodyModel(tree))
	constraint := checkpointConstraint{}
	for _, digest := range digests {
		entry, found := h.checkpoints.lookup(auth.UserID, auth.KeyID, digest)
		if !found {
			continue
		}
		if model == "" || entry.model != model {
			return checkpointConstraint{kind: checkpointConstraintModelMismatch}
		}
		if constraint.kind == checkpointConstraintNone {
			constraint = checkpointConstraint{kind: checkpointConstraintOrigin, origin: entry.origin}
			continue
		}
		if constraint.origin != entry.origin {
			return checkpointConstraint{kind: checkpointConstraintConflict}
		}
	}
	return constraint
}

func (h *Handler) rejectCheckpointConstraint(
	writer http.ResponseWriter,
	ctx context.Context,
	state *RequestState,
	constraint checkpointConstraint,
) {
	message := constraint.message()
	path := ""
	if state != nil && state.PC != nil {
		path = state.PC.Path()
	}
	h.logger.Warn("dataplane.checkpoint_origin_rejected", map[string]any{
		"path":     path,
		"conflict": constraint.kind == checkpointConstraintConflict || constraint.kind == checkpointConstraintModelMismatch,
	})
	h.settleFailure(ctx, state, http.StatusBadRequest, message)
	h.writeGuardResponse(writer, state, guard.BuildError(http.StatusBadRequest, message, ""))
}

func (h *Handler) registerCheckpointOrigin(
	state *RequestState,
	provider forward.Provider,
	endpoint forward.Endpoint,
	digests []checkpointDigest,
) {
	if h == nil || h.checkpoints == nil || state == nil || state.PC == nil || len(digests) == 0 {
		return
	}
	if !isCheckpointResponsesPath(state.PC.Path()) {
		return
	}
	auth, ok := state.PC.Auth()
	if !ok || auth.UserID <= 0 || auth.KeyID <= 0 {
		return
	}
	model := strings.TrimSpace(state.Model)
	if model == "" {
		return
	}
	origin, ok := checkpointOriginFromAnswer(provider, endpoint)
	if !ok {
		return
	}
	for _, digest := range digests {
		h.checkpoints.put(auth.UserID, auth.KeyID, digest, origin, model)
	}
}

func (h *Handler) recordCheckpointOriginResult(state *RequestState, result *forward.StreamResult, err error) {
	if h == nil || state == nil || state.PC == nil || result == nil || err != nil || result.Stream != nil {
		return
	}
	if !isCheckpointResponsesPath(state.PC.Path()) || !isSuccessStatus(result.StatusCode) {
		return
	}
	digests := checkpointDigestsFromResponseBody(result.Body)
	if len(digests) == 0 {
		return
	}
	h.registerCheckpointOrigin(state, result.Provider, result.Endpoint, digests)
}

func (h *Handler) recordCheckpointOriginStream(
	state *RequestState,
	outcome forward.StreamOutcome,
	detector *compactionStreamDetector,
) {
	if h == nil || state == nil || state.PC == nil || detector == nil {
		return
	}
	if !isCheckpointResponsesPath(state.PC.Path()) {
		return
	}
	if outcome.ClientAbort || outcome.Kind != forward.TerminalCompleted {
		return
	}
	if detector.hasInvalidTerminal() {
		return
	}
	if outcome.StatusCode != 0 && !isSuccessStatus(outcome.StatusCode) {
		return
	}
	digests := detector.checkpointDigests()
	if len(digests) == 0 {
		return
	}
	h.registerCheckpointOrigin(state, outcome.Provider, outcome.Endpoint, digests)
}
