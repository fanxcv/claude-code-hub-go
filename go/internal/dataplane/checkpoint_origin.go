package dataplane

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/egress"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/gate"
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

type checkpointOriginPending struct {
	entry checkpointOriginEntry
	token uint64
}

type checkpointOriginKey [32]byte

type checkpointOriginCache struct {
	mu       sync.Mutex
	entries  map[checkpointOriginKey]checkpointOriginEntry
	pending  map[checkpointOriginKey]checkpointOriginPending
	tokenSeq uint64
	now      func() time.Time
}

func newCheckpointOriginCache(now func() time.Time) *checkpointOriginCache {
	if now == nil {
		now = time.Now
	}
	return &checkpointOriginCache{
		entries: map[checkpointOriginKey]checkpointOriginEntry{},
		pending: map[checkpointOriginKey]checkpointOriginPending{},
		now:     now,
	}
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
	delete(c.pending, key)
}

func (c *checkpointOriginCache) newToken() uint64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tokenSeq++
	if c.tokenSeq == 0 {
		c.tokenSeq++
	}
	return c.tokenSeq
}

func (c *checkpointOriginCache) putPending(key checkpointOriginKey, origin checkpointOrigin, model string, token uint64) bool {
	if c == nil || token == 0 || model == "" {
		return false
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneLocked(now)
	if _, exists := c.entries[key]; exists {
		return false
	}
	if _, exists := c.pending[key]; exists {
		return false
	}
	if len(c.pending) >= checkpointOriginMaxEntries {
		c.evictOldestPendingLocked()
	}
	c.pending[key] = checkpointOriginPending{
		entry: checkpointOriginEntry{origin: origin, model: model, expires: now.Add(checkpointOriginTTL)},
		token: token,
	}
	return true
}

func (c *checkpointOriginCache) dropPending(key checkpointOriginKey, token uint64) {
	if c == nil || token == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if pending, ok := c.pending[key]; ok && pending.token == token {
		delete(c.pending, key)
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
	if entry, ok := c.entries[key]; ok {
		if !now.Before(entry.expires) {
			delete(c.entries, key)
		} else {
			return entry, true
		}
	}
	if pending, ok := c.pending[key]; ok {
		if now.Before(pending.entry.expires) {
			return pending.entry, true
		}
		delete(c.pending, key)
	}
	return checkpointOriginEntry{}, false
}

func (c *checkpointOriginCache) pruneLocked(now time.Time) {
	for key, entry := range c.entries {
		if !now.Before(entry.expires) {
			delete(c.entries, key)
		}
	}
	for key, pending := range c.pending {
		if !now.Before(pending.entry.expires) {
			delete(c.pending, key)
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

func (c *checkpointOriginCache) evictOldestPendingLocked() {
	var oldestKey checkpointOriginKey
	var oldest time.Time
	first := true
	for key, pending := range c.pending {
		if first || pending.entry.expires.Before(oldest) {
			oldestKey, oldest, first = key, pending.entry.expires, false
		}
	}
	if !first {
		delete(c.pending, oldestKey)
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
	// replaySafe 记录这条锁定续写的正文能否安全地再次发送（口径见
	// checkpointContinuationReplaySafe）。默认 false：不确定即按不可重放处理——放行一次不安全的
	// 重放会让上游重复执行服务端工具，代价远高于少补试一次。
	replaySafe bool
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

// pushBeforeDelivery 在交付前推进流观察器：若本块完成有效终态，返回当前累计的检查点摘要，
// 供调用方在客户端可见终态帧之前登记在途约束。
func (d *compactionStreamDetector) pushBeforeDelivery(chunk []byte) ([]checkpointDigest, bool) {
	if d == nil || d.indeterminate || len(chunk) == 0 {
		return nil, false
	}
	terminated := false
	if _, err := d.parser.Visit(chunk, func(frame gate.Frame) bool {
		if !d.visit(frame) {
			return false
		}
		if checkpointFrameCompletesTerminal(frame) {
			terminated = true
		}
		return true
	}); err != nil {
		d.indeterminate = true
		return nil, false
	}
	if !terminated || d.invalidTerminal {
		return nil, false
	}
	digests := d.checkpointDigests()
	if len(digests) == 0 {
		return nil, false
	}
	return digests, true
}

func checkpointFrameCompletesTerminal(frame gate.Frame) bool {
	data := strings.TrimSpace(frame.Data)
	if data == "" || data == "[DONE]" {
		return false
	}
	event := strings.TrimSpace(frame.Event)
	if event == "" {
		event = checkpointFrameEventType(data)
	}
	if event != "response.completed" && event != "response.done" {
		return false
	}
	var payload compactionPayload
	return json.Unmarshal([]byte(data), &payload) == nil && payload.completed()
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
	if constraint.kind == checkpointConstraintOrigin {
		constraint.replaySafe = checkpointContinuationReplaySafe(state.PC.Path(), tree)
	}
	return constraint
}

// checkpointContinuationReplaySafe 判定一条签发方锁定续写能否安全地再次发送。
//
// 只在普通 /v1/responses（压缩端点与末尾 compaction_trigger 都不算）且正文未声明托管/外部
// 副作用工具时成立。判定必须在这一处做一次并压成 bool：正文树在转发前就被释放
// （body.releaseTree），转发层若要再判一次就得把整个大请求重新解析一遍。
func checkpointContinuationReplaySafe(path string, tree map[string]any) bool {
	if !strings.EqualFold(egress.NormalizePath(path), "/v1/responses") {
		return false
	}
	return !hasCompactionTrigger(tree) && !requestsHostedTool(tree)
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
	h.writeGuardResponse(writer, state, guard.BuildErrorWithDetails(
		http.StatusBadRequest, message, "", checkpointRejectionDetails(constraint), "",
	))
}

// 受限诊断的稳定标识：reason 说明「为什么只能这样」，recovery 说明「客户端还能做什么」。
//
// 客户端此前只看到一句笼统的 gate_error 或一段人话，分不清「上游一时抽风，稍后重试」
// 与「原签发渠道或模型已不可用，得恢复配置或用完整历史重建上下文」。
const (
	checkpointReasonIssuerPinnedGateError = "issuer_pinned_gate_error"
	checkpointReasonIssuerUnavailable     = "issuer_unavailable"
	checkpointReasonIssuerConflict        = "issuer_conflict"
	checkpointReasonModelMismatch         = "model_mismatch"

	checkpointRecoveryRetryLater    = "retry_later"
	checkpointRecoveryRestoreIssuer = "restore_origin_or_rebuild_context"

	// 只有这两个上游 code 允许出现在受限诊断里：server_error 是上游自述的临时故障，
	// model_not_found 可证「签发方已不认识该模型」。其余取值一律省略。
	checkpointCodeServerError   = "server_error"
	checkpointCodeModelNotFound = "model_not_found"
)

// checkpointRejectionDetails 给三种检查点拒绝补机器可读引导。
//
// 只多给稳定标识，与那句人话同义（恢复原签发方，或移除 checkpoint 后重开会话）：不写渠道
// id、URL、凭据与密文，拒绝体的既有文案与 400 状态码逐字不变。
func checkpointRejectionDetails(constraint checkpointConstraint) map[string]any {
	reason := checkpointReasonIssuerUnavailable
	switch constraint.kind {
	case checkpointConstraintConflict:
		reason = checkpointReasonIssuerConflict
	case checkpointConstraintModelMismatch:
		reason = checkpointReasonModelMismatch
	}
	return map[string]any{"checkpoint": map[string]any{
		"reason":   reason,
		"recovery": checkpointRecoveryRestoreIssuer,
	}}
}

// checkpointGateErrorDetails 给「签发方锁定的续写在提交前收到 gate_error」补受限定位信息。
//
// 为什么需要：这类请求的候选被检查点钉在唯一签发方（见 checkpointConstraintOrigin），失败后
// 不能换渠道重试，而客户端只看到一句笼统的 gate_error。这里只补机器可读事实
// （error.details.checkpoint）：受限原因、真实提交次数、可证的上游 code 与恢复方向。
// 文案、状态码、code/type、session 注入与脱敏开关一概不动；其余任何路径都进不了本函数。
func checkpointGateErrorDetails(
	constraint checkpointConstraint,
	result *forward.StreamResult,
	failure *forward.Failure,
) map[string]any {
	if constraint.kind != checkpointConstraintOrigin || failure == nil {
		return nil
	}
	if result != nil && result.Stream != nil {
		// 已提交的流走水泵，客户端已见过内容：那不是「提交前失败」，也不给恢复指引。
		return nil
	}
	var precommit *gate.PrecommitError
	if !errors.As(failure.Err, &precommit) || precommit.Reason != gate.FailGateError {
		return nil
	}
	code := checkpointProvenUpstreamCode(failure)
	facts := map[string]any{
		"reason":   checkpointReasonIssuerPinnedGateError,
		"attempts": checkpointRealAttempts(result),
		"recovery": checkpointRecoveryRestoreIssuer,
	}
	if code == checkpointCodeServerError {
		facts["recovery"] = checkpointRecoveryRetryLater
	}
	if code != "" {
		facts["upstream_code"] = code
	}
	return map[string]any{"checkpoint": facts}
}

// checkpointProvenUpstreamCode 取可证的上游错误码：只认两个白名单取值，其余省略。
//
// server_error 直接用 forward 已算好的结构化判定（response.failed + 白名单 code），不重复解码；
// model_not_found 只能按固定路径从上游错误帧里解出来（帧体已在 forward 里截断留存），解不出
// 就省略——不从自由文案里猜。
func checkpointProvenUpstreamCode(failure *forward.Failure) string {
	if failure == nil {
		return ""
	}
	if failure.TransientUpstreamError {
		return checkpointCodeServerError
	}
	if failure.Body == "" {
		return ""
	}
	var frame map[string]any
	if json.Unmarshal([]byte(failure.Body), &frame) != nil {
		return ""
	}
	for _, path := range [...]string{"response.error.code", "error.code"} {
		if code, ok := gate.ResolvePath(frame, path).(string); ok && code == checkpointCodeModelNotFound {
			return code
		}
	}
	return ""
}

// checkpointRealAttempts 数真实发出去的尝试次数。
//
// 竞速启动与 WS 切换在尝试留痕里是信息性条目（没有计划、没有状态码），它们不是一次发送：
// 算进「已发起尝试数」等于告诉客户端「我们重试过了」，而事实是没有。
func checkpointRealAttempts(result *forward.StreamResult) int {
	if result == nil {
		return 0
	}
	attempts := 0
	for _, outcome := range result.Attempts {
		switch outcome.Reason {
		case forward.ReasonHedgeLaunched, forward.ReasonResponsesWSAttempted, forward.ReasonResponsesWSFallback:
			continue
		}
		attempts++
	}
	return attempts
}

// checkpointStreamOrigin 保存一条在途流的检查点归属：终态交付前先以在途约束供下一请求
// 使用，流确认成功后才转正；失败、取消、不可判断或写失败时只撤销自己登记的在途项。
type checkpointStreamOrigin struct {
	cache  *checkpointOriginCache
	token  uint64
	userID int64
	keyID  int64
	model  string
	origin checkpointOrigin
	owned  []checkpointOriginKey
}

func (h *Handler) newCheckpointStreamOrigin(state *RequestState, result *forward.StreamResult) *checkpointStreamOrigin {
	if h == nil || h.checkpoints == nil || state == nil || state.PC == nil || result == nil {
		return nil
	}
	if !isCheckpointResponsesPath(state.PC.Path()) {
		return nil
	}
	if result.StatusCode != 0 && !isSuccessStatus(result.StatusCode) {
		return nil
	}
	auth, ok := state.PC.Auth()
	if !ok || auth.UserID <= 0 || auth.KeyID <= 0 {
		return nil
	}
	model := strings.TrimSpace(state.Model)
	if model == "" {
		return nil
	}
	origin, ok := checkpointOriginFromAnswer(result.Provider, result.Endpoint)
	if !ok {
		return nil
	}
	token := h.checkpoints.newToken()
	if token == 0 {
		return nil
	}
	return &checkpointStreamOrigin{
		cache:  h.checkpoints,
		token:  token,
		userID: auth.UserID,
		keyID:  auth.KeyID,
		model:  model,
		origin: origin,
	}
}

func (s *checkpointStreamOrigin) publish(digests []checkpointDigest) {
	if s == nil {
		return
	}
	for _, digest := range digests {
		key := checkpointOriginCacheKey(s.userID, s.keyID, digest)
		if s.cache.putPending(key, s.origin, s.model, s.token) {
			s.owned = append(s.owned, key)
		}
	}
}

func (s *checkpointStreamOrigin) discard() {
	if s == nil {
		return
	}
	for _, key := range s.owned {
		s.cache.dropPending(key, s.token)
	}
	s.owned = nil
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
	lease *checkpointStreamOrigin,
) {
	if lease != nil {
		defer lease.discard()
	}
	if h == nil || state == nil || state.PC == nil || detector == nil {
		return
	}
	if !isCheckpointResponsesPath(state.PC.Path()) {
		return
	}
	if outcome.ClientAbort || outcome.Kind != forward.TerminalCompleted {
		return
	}
	if detector.hasInvalidTerminal() || detector.isIndeterminate() {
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
