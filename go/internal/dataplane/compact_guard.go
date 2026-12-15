package dataplane

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"hash"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/egress"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/gate"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/session"
)

// 压缩连续失败保护：同一作用域的压缩在窗口内连续失败到阈值后短期短路。
//
// 只装饰数据面的请求与结果，不改变转发协议：普通对话完全不走这里的识别与观察。
const (
	compactFailureThreshold = 3
	compactFailureWindow    = 5 * time.Minute
	compactGuardMaxEntries  = 1024
	compactFrameBufferMax   = 4 << 20
	compactMaxIdentityLen   = 512
)

type compactionOperation string

const (
	compactionEndpoint compactionOperation = "responses/compact"
	compactionTrigger  compactionOperation = "responses/compaction_trigger"
)

// compactionRequest 是从已通过守卫的结构化正文里识别出的压缩请求。
type compactionRequest struct {
	operation      compactionOperation
	model          string
	conversationID string
}

// detectCompactionRequest 只认两种压缩：/v1/responses/compact 原始路径，或 /v1/responses
// 顶层 input 最后一项是 type=compaction_trigger 的对象。历史里的 compaction、上下文管理
// 设置与用户文本都不算。
func detectCompactionRequest(pc *pctx.Context, tree map[string]any) (compactionRequest, bool) {
	if pc == nil || pc.Method() != http.MethodPost || tree == nil {
		return compactionRequest{}, false
	}
	var operation compactionOperation
	switch strings.ToLower(egress.NormalizePath(pc.Path())) {
	case "/v1/responses/compact":
		operation = compactionEndpoint
	case "/v1/responses":
		if !hasCompactionTrigger(tree) {
			return compactionRequest{}, false
		}
		operation = compactionTrigger
	default:
		return compactionRequest{}, false
	}
	model, _ := tree["model"].(string)
	model = strings.TrimSpace(model)
	if model == "" {
		return compactionRequest{}, false
	}
	return compactionRequest{
		operation:      operation,
		model:          model,
		conversationID: compactConversationID(pc, tree),
	}, true
}

func hasCompactionTrigger(tree map[string]any) bool {
	input, ok := tree["input"].([]any)
	if !ok || len(input) == 0 {
		return false
	}
	last, ok := input[len(input)-1].(map[string]any)
	if !ok {
		return false
	}
	kind, _ := last["type"].(string)
	return kind == "compaction_trigger"
}

func compactConversationID(pc *pctx.Context, tree map[string]any) string {
	headers := pc.Headers()
	if id := compactIdentityValue(headers.Get("x-cch-responses-ws-session")); id != "" {
		return id
	}
	if id := compactIdentityValue(tree["thread_id"]); id != "" {
		return id
	}
	if id := compactIdentityValue(tree["session_id"]); id != "" {
		return id
	}
	if metadata, ok := tree["metadata"].(map[string]any); ok {
		if id := compactIdentityValue(metadata["session_id"]); id != "" {
			return id
		}
	}
	// Codex 补全生成的 header/prompt_cache_key 不是客户端稳定身份，不能用来聚合。
	if completion, ok := pc.CodexSessionCompletion(); ok {
		if completion.Source == session.SourceGeneratedUUIDV7 || completion.Source == session.SourceFingerprintCache {
			return ""
		}
	}
	if id := compactIdentityValue(headers.Get("session_id")); id != "" {
		return id
	}
	if id := compactIdentityValue(headers.Get("x-session-id")); id != "" {
		return id
	}
	if id := compactIdentityValue(tree["prompt_cache_key"]); id != "" && !compactBodyFieldInjected(pc, "prompt_cache_key") {
		return id
	}
	return ""
}

func compactIdentityValue(value any) string {
	text, ok := value.(string)
	if !ok {
		return ""
	}
	text = strings.TrimSpace(text)
	if text == "" || len(text) > compactMaxIdentityLen {
		return ""
	}
	return text
}

func compactBodyFieldInjected(pc *pctx.Context, field string) bool {
	for _, name := range pc.GatewayInjectedBodyFields() {
		if name == field {
			return true
		}
	}
	return false
}

// compactScope 保存已哈希的作用域身份（不含原始用户、密钥、会话或正文）。
type compactScope struct {
	base [32]byte
}

func newCompactScope(auth pctx.AuthState, req compactionRequest) (compactScope, bool) {
	if auth.UserID <= 0 || auth.KeyID <= 0 || req.model == "" || req.conversationID == "" || req.operation == "" {
		return compactScope{}, false
	}
	digest := sha256.New()
	writeScopePart(digest, "compact-guard:v1")
	writeScopePart(digest, strconv.FormatInt(auth.UserID, 10))
	writeScopePart(digest, strconv.FormatInt(auth.KeyID, 10))
	writeScopePart(digest, req.conversationID)
	writeScopePart(digest, req.model)
	writeScopePart(digest, string(req.operation))
	var base [32]byte
	copy(base[:], digest.Sum(nil))
	return compactScope{base: base}, true
}

func (s compactScope) key(providerID int64) [32]byte {
	digest := sha256.New()
	writeScopePart(digest, "compact-guard:scope")
	_, _ = digest.Write(s.base[:])
	writeScopePart(digest, strconv.FormatInt(providerID, 10))
	var key [32]byte
	copy(key[:], digest.Sum(nil))
	return key
}

func writeScopePart(digest hash.Hash, value string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = digest.Write(length[:])
	_, _ = digest.Write([]byte(value))
}

type compactFailure struct {
	count int
	last  time.Time
}

// compactFailGuard 是一个 Handler 实例内的有界短期失败计数。
type compactFailGuard struct {
	mu       sync.Mutex
	failures map[[32]byte]compactFailure
	now      func() time.Time
}

func newCompactFailGuard(now func() time.Time) *compactFailGuard {
	if now == nil {
		now = time.Now
	}
	return &compactFailGuard{failures: map[[32]byte]compactFailure{}, now: now}
}

// held 报告该作用域是否仍在短路窗口内。窗口过期即放行并清理；被拦截的请求不写回，
// 故不会延长窗口。
func (g *compactFailGuard) held(key [32]byte) (time.Duration, bool) {
	if g == nil {
		return 0, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	entry, ok := g.failures[key]
	if !ok || entry.count < compactFailureThreshold {
		return 0, false
	}
	elapsed := g.now().Sub(entry.last)
	if elapsed >= compactFailureWindow {
		delete(g.failures, key)
		return 0, false
	}
	remaining := compactFailureWindow - elapsed
	if remaining > compactFailureWindow {
		remaining = compactFailureWindow
	}
	return remaining, true
}

func (g *compactFailGuard) failed(key [32]byte) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	entry := g.failures[key]
	if !entry.last.IsZero() && now.Sub(entry.last) >= compactFailureWindow {
		entry = compactFailure{}
	}
	entry.count++
	entry.last = now
	g.failures[key] = entry
	g.pruneLocked(now)
}

func (g *compactFailGuard) done(key [32]byte) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.failures, key)
}

func (g *compactFailGuard) pruneLocked(now time.Time) {
	for key, entry := range g.failures {
		if now.Sub(entry.last) >= compactFailureWindow {
			delete(g.failures, key)
		}
	}
	for len(g.failures) > compactGuardMaxEntries {
		var oldestKey [32]byte
		var oldest time.Time
		first := true
		for key, entry := range g.failures {
			if first || entry.last.Before(oldest) {
				oldestKey, oldest, first = key, entry.last, false
			}
		}
		delete(g.failures, oldestKey)
	}
}

func compactBlockedMessage(wait time.Duration) string {
	if wait < time.Second {
		wait = time.Second
	}
	seconds := (wait + time.Second - 1) / time.Second
	return "compaction is temporarily blocked for this conversation after repeated failures; do not retry for " +
		(time.Duration(seconds) * time.Second).String()
}

func (h *Handler) checkCompactGuard(state *RequestState, providerID int64, body *bodyAccess) (time.Duration, bool) {
	if h == nil || h.compact == nil || state == nil || state.PC == nil || providerID == 0 || body == nil {
		return 0, false
	}
	path := strings.ToLower(egress.NormalizePath(state.PC.Path()))
	if state.PC.Method() != http.MethodPost || (path != "/v1/responses" && path != "/v1/responses/compact") {
		return 0, false
	}
	tree, err := body.json()
	if err != nil || tree == nil {
		return 0, false
	}
	req, ok := detectCompactionRequest(state.PC, tree)
	if !ok {
		return 0, false
	}
	auth, ok := state.PC.Auth()
	if !ok {
		return 0, false
	}
	scope, ok := newCompactScope(auth, req)
	if !ok {
		return 0, false
	}
	if wait, blocked := h.compact.held(scope.key(providerID)); blocked {
		return wait, true
	}
	state.compactScope = &scope
	return 0, false
}

func (h *Handler) compactProviderBlocked(state *RequestState, providerID int64) (time.Duration, bool) {
	if h == nil || h.compact == nil || state == nil || state.compactScope == nil || providerID == 0 {
		return 0, false
	}
	return h.compact.held(state.compactScope.key(providerID))
}

// compactionItem 是 Responses 协议里有效检查点的最小形状。
type compactionItem struct {
	Type             string `json:"type"`
	EncryptedContent string `json:"encrypted_content"`
}

func (i compactionItem) valid() bool {
	return i.Type == "compaction" && strings.TrimSpace(i.EncryptedContent) != ""
}

type compactionResponse struct {
	Type   string           `json:"type"`
	Status string           `json:"status"`
	Error  json.RawMessage  `json:"error"`
	Output []compactionItem `json:"output"`
	Item   *compactionItem  `json:"item"`
}

type compactionPayload struct {
	Type             string              `json:"type"`
	EncryptedContent string              `json:"encrypted_content"`
	Status           string              `json:"status"`
	Error            json.RawMessage     `json:"error"`
	Output           []compactionItem    `json:"output"`
	Item             *compactionItem     `json:"item"`
	Response         *compactionResponse `json:"response"`
}

func (p compactionPayload) checkpointItems() []compactionItem {
	items := make([]compactionItem, 0, 4+len(p.Output))
	if item := (compactionItem{Type: p.Type, EncryptedContent: p.EncryptedContent}); item.valid() {
		items = append(items, item)
	}
	if p.Item != nil && p.Item.valid() {
		items = append(items, *p.Item)
	}
	for _, item := range p.Output {
		if item.valid() {
			items = append(items, item)
		}
	}
	if p.Response != nil {
		if p.Response.Item != nil && p.Response.Item.valid() {
			items = append(items, *p.Response.Item)
		}
		for _, item := range p.Response.Output {
			if item.valid() {
				items = append(items, item)
			}
		}
	}
	return items
}

func (p compactionPayload) hasCheckpoint() bool {
	return len(p.checkpointItems()) > 0
}

func (p compactionPayload) completed() bool {
	if !jsonNullOrAbsent(p.Error) {
		return false
	}
	if p.Status != "" && p.Status != "completed" {
		return false
	}
	if p.Response != nil {
		if !jsonNullOrAbsent(p.Response.Error) {
			return false
		}
		if p.Response.Status != "" && p.Response.Status != "completed" {
			return false
		}
	}
	return true
}

func jsonNullOrAbsent(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed == "" || trimmed == "null"
}

// compactionResponseHasCheckpoint 判定非流式压缩响应是否带有效 compaction item。
func compactionResponseHasCheckpoint(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	var payload compactionPayload
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	return payload.hasCheckpoint()
}

func compactionResponseHasCompletedCheckpoint(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	var payload compactionPayload
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	return payload.completed() && payload.hasCheckpoint()
}

// compactionStreamDetector 以有界 SSE 分帧器观察已交付的标准完整帧，不缓存整段响应。
type compactionStreamDetector struct {
	parser          *gate.Parser
	found           bool
	indeterminate   bool
	invalidTerminal bool
	checkpoints     []checkpointDigest
}

func newCompactionStreamDetector() *compactionStreamDetector {
	return &compactionStreamDetector{
		parser: gate.NewParser(gate.ParserOptions{MaxBufferedBytes: compactFrameBufferMax}),
	}
}

func (d *compactionStreamDetector) push(chunk []byte) {
	if d == nil || d.indeterminate || len(chunk) == 0 {
		return
	}
	if _, err := d.parser.Visit(chunk, d.visit); err != nil {
		d.indeterminate = true
	}
}

func (d *compactionStreamDetector) finish() {
	if d == nil || d.indeterminate {
		return
	}
	if _, err := d.parser.FinishVisit(d.visit); err != nil {
		d.indeterminate = true
	}
}

func (d *compactionStreamDetector) addItem(item compactionItem) {
	digest, ok := item.checkpointDigest()
	if !ok {
		return
	}
	d.found = true
	if len(d.checkpoints) >= checkpointDigestMaxItems {
		return
	}
	for _, existing := range d.checkpoints {
		if existing == digest {
			return
		}
	}
	d.checkpoints = append(d.checkpoints, digest)
}

func (d *compactionStreamDetector) visit(frame gate.Frame) bool {
	data := strings.TrimSpace(frame.Data)
	if data == "" || data == "[DONE]" {
		return true
	}
	event := strings.TrimSpace(frame.Event)
	if event == "" {
		event = checkpointFrameEventType(data)
	}
	switch event {
	case "response.output_item.done":
		var payload compactionPayload
		if json.Unmarshal([]byte(data), &payload) != nil {
			return true
		}
		if payload.Item != nil {
			d.addItem(*payload.Item)
		}
	case "response.completed", "response.done":
		var payload compactionPayload
		if json.Unmarshal([]byte(data), &payload) != nil {
			return true
		}
		if !payload.completed() {
			d.invalidTerminal = true
			return true
		}
		for _, item := range payload.checkpointItems() {
			d.addItem(item)
		}
	}
	return true
}

func (d *compactionStreamDetector) hasCheckpoint() bool {
	return d != nil && d.found
}

func (d *compactionStreamDetector) isIndeterminate() bool {
	return d != nil && d.indeterminate
}

func (d *compactionStreamDetector) hasInvalidTerminal() bool {
	return d != nil && d.invalidTerminal
}

func (d *compactionStreamDetector) checkpointDigests() []checkpointDigest {
	if d == nil {
		return nil
	}
	return append([]checkpointDigest(nil), d.checkpoints...)
}

func compactFailureStatusExcluded(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden,
		http.StatusBadRequest, http.StatusRequestEntityTooLarge,
		http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity,
		499:
		return true
	default:
		return false
	}
}

func compactFailureCategoryExcluded(category forward.Category) bool {
	switch category {
	case forward.CategoryClientAbort, forward.CategoryLocalOverload, forward.CategoryNonRetryableClientError:
		return true
	default:
		return false
	}
}

func (h *Handler) recordCompactOutcome(state *RequestState, providerID int64, success bool) {
	if h == nil || h.compact == nil || state == nil || state.compactScope == nil || providerID == 0 {
		return
	}
	key := state.compactScope.key(providerID)
	if success {
		h.compact.done(key)
		return
	}
	h.compact.failed(key)
}

func (h *Handler) recordCompactForwardResult(state *RequestState, result *forward.StreamResult, err error) {
	if state == nil || h == nil || result == nil {
		return
	}
	if len(result.Attempts) == 0 {
		return
	}
	if err == nil {
		status := result.StatusCode
		if status == 0 {
			status = http.StatusOK
		}
		if isSuccessStatus(status) && compactionResponseHasCompletedCheckpoint(result.Body) {
			forward.RememberCompactTriggerSuccess(result.Provider, result.Endpoint, result.Plan)
		}
	}
	if state.compactScope == nil || h.compact == nil {
		return
	}
	if err != nil {
		last := result.Attempts[len(result.Attempts)-1]
		if last.ProviderID == 0 || compactFailureCategoryExcluded(last.Category) {
			return
		}
		if compactFailureStatusExcluded(last.StatusCode) {
			return
		}
		h.recordCompactOutcome(state, last.ProviderID, false)
		return
	}
	providerID := result.Provider.ID
	if providerID == 0 {
		providerID = result.Attempts[len(result.Attempts)-1].ProviderID
	}
	if providerID == 0 {
		return
	}
	status := result.StatusCode
	if status == 0 {
		status = http.StatusOK
	}
	if compactFailureStatusExcluded(status) {
		return
	}
	if isSuccessStatus(status) {
		h.recordCompactOutcome(state, providerID, compactionResponseHasCheckpoint(result.Body))
		return
	}
	h.recordCompactOutcome(state, providerID, false)
}

func (h *Handler) recordCompactStreamOutcome(
	state *RequestState,
	result *forward.StreamResult,
	outcome forward.StreamOutcome,
	found bool,
	indeterminate bool,
) {
	if h == nil {
		return
	}
	if outcome.ClientAbort || outcome.Kind == forward.TerminalClientAborted {
		return
	}
	provider := outcome.Provider
	if provider.ID == 0 && result != nil {
		provider = result.Provider
	}
	status := outcome.StatusCode
	if status == 0 && result != nil {
		status = result.StatusCode
	}
	if status == 0 {
		status = http.StatusOK
	}
	if outcome.Kind == forward.TerminalCompleted && found && !indeterminate && isSuccessStatus(status) {
		endpoint := outcome.Endpoint
		if endpoint.ID == 0 && endpoint.URL == "" && result != nil {
			endpoint = result.Endpoint
		}
		forward.RememberCompactTriggerSuccess(provider, endpoint, outcome.Plan)
	}
	if state == nil || state.compactScope == nil || h.compact == nil {
		return
	}
	providerID := provider.ID
	if providerID == 0 {
		return
	}
	if compactFailureStatusExcluded(status) {
		return
	}
	switch outcome.Kind {
	case forward.TerminalCompleted:
		if found {
			h.recordCompactOutcome(state, providerID, true)
			return
		}
		if indeterminate {
			return
		}
		h.recordCompactOutcome(state, providerID, false)
	case forward.TerminalIncomplete, forward.TerminalUpstreamError,
		forward.TerminalUpstreamTruncated, forward.TerminalIdleTimeout:
		h.recordCompactOutcome(state, providerID, false)
	default:
		// 本地读取/写入错误不能证实上游终态，不计数。
	}
}
