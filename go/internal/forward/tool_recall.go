package forward

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"sync"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
)

// 本文件实现 OpenAI-compatible Chat 工具轮次的保守字段补齐。
//
// 动机：部分 Chat 上游在工具调用回复里返回 reasoning_content（或 reasoning），
// 而客户端回传同一 assistant tool_calls 轮次时漏掉该字段。只有在同租户/密钥、
// 可信稳定会话、同实际供应商/凭据/目标模型/端点、且 call id/名称/参数与完整配对
// 全部吻合时，才把上游原始字段原样补回缺失项；任何不确定情况都不猜。
//
// 内存不变量：只保存在进程内短 TTL 的有界表中，只存字段值（回放所需）与
// 调用元数据的哈希；不落盘、不进日志、不进 Redis、不改变响应正文。
//
// 不能恢复的精确边界：未认证（缺 user/key）、无可信稳定会话（含逐请求生成态）、
// 保留策略关闭（ShouldPersistDebugArtifacts 为假）、非 Chat 目标线、缺目标模型/
// 凭据/端点、scope 不匹配、call id/名称/参数不吻合、同组不是完整配对或存在孤立/重复
// 结果、响应取消/错误/未结束/超限/竞速败者，以及条目已过期或被驱逐。
// 客户端已有非空字段绝不覆盖；空串/null 仅替换为上游原值；不新增任何调用或结果。
const (
	toolRecallTTL              = 10 * time.Minute
	toolRecallMaxEntries       = 512
	toolRecallMaxBytes         = 4 << 20
	toolRecallMaxEntryBytes    = 256 << 10
	toolRecallMaxEntryCalls    = 32
	toolRecallMaxCaptureBytes  = 2 << 20
	toolRecallMaxLineBytes     = 1 << 20
	toolRecallMaxCallIDLength  = 256
	toolRecallMaxCallNameBytes = 256
)

// toolRecallFieldNames 只认 Chat 线常见的思考原字段；其余私有字段一律不保留。
var toolRecallFieldNames = []string{"reasoning_content", "reasoning"}

type toolRecallRequest struct {
	userID    int64
	keyID     int64
	sessionID string
	allowed   bool
}

type toolRecallRequestKey struct{}

func bindToolRecall(ctx context.Context, pc *pctx.Context) context.Context {
	if ctx == nil || pc == nil {
		return ctx
	}
	auth, hasAuth := pc.Auth()
	session, hasSession := pc.StableSession()
	req := toolRecallRequest{
		userID:    auth.UserID,
		keyID:     auth.KeyID,
		sessionID: session,
		allowed: hasAuth && auth.UserID > 0 && auth.KeyID > 0 && hasSession && session != "" &&
			pc.ShouldPersistDebugArtifacts(),
	}
	if !req.allowed {
		return ctx
	}
	return context.WithValue(ctx, toolRecallRequestKey{}, req)
}

func toolRecallRequestFrom(ctx context.Context) (toolRecallRequest, bool) {
	if ctx == nil {
		return toolRecallRequest{}, false
	}
	req, ok := ctx.Value(toolRecallRequestKey{}).(toolRecallRequest)
	return req, ok && req.allowed
}

type toolRecallCall struct {
	idHash   [32]byte
	nameHash [32]byte
	argsHash [32]byte
}

type toolRecallField struct {
	name  string
	value string
}

type toolRecallEntry struct {
	scope  string
	fields []toolRecallField
	calls  []toolRecallCall
	bytes  int
	at     time.Time
	el     *list.Element
}

type toolRecallDiag struct {
	recorded   uint64
	backfilled uint64
	discarded  uint64
	skipped    map[string]uint64
}

type toolRecallStore struct {
	mu      sync.Mutex
	entries map[string]*toolRecallEntry
	scopes  map[string]int
	order   *list.List
	size    int
	now     func() time.Time
	diag    toolRecallDiag
}

var toolRecallDefault = &toolRecallStore{}

func (s *toolRecallStore) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *toolRecallStore) has(scope string) bool {
	if s == nil || scope == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	return s.scopes[scope] > 0
}

func (s *toolRecallStore) remember(scope string, fields []toolRecallField, calls []toolRecallCall) bool {
	if s == nil || scope == "" || len(fields) == 0 || len(calls) == 0 || len(calls) > toolRecallMaxEntryCalls {
		return false
	}
	if len(fields) > len(toolRecallFieldNames) {
		return false
	}
	seenFields := map[string]bool{}
	kept := make([]toolRecallField, 0, len(fields))
	size := 0
	for _, field := range fields {
		if field.value == "" || !toolRecallAllowedField(field.name) || seenFields[field.name] {
			continue
		}
		seenFields[field.name] = true
		kept = append(kept, toolRecallField{name: field.name, value: field.value})
		size += len(field.name) + len(field.value) + 16
	}
	if len(kept) == 0 || size > toolRecallMaxEntryBytes {
		return false
	}
	seenCalls := map[[32]byte]bool{}
	for _, call := range calls {
		if seenCalls[call.idHash] {
			return false
		}
		seenCalls[call.idHash] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	if s.entries == nil {
		s.entries = map[string]*toolRecallEntry{}
		s.scopes = map[string]int{}
	}
	if s.order == nil {
		s.order = list.New()
	}
	for _, call := range calls {
		key := toolRecallEntryKey(scope, call.idHash)
		if old := s.entries[key]; old != nil {
			s.dropLocked(old)
		}
	}
	entry := &toolRecallEntry{
		scope:  scope,
		fields: kept,
		calls:  calls,
		bytes:  size,
		at:     s.clock(),
	}
	for _, call := range calls {
		s.entries[toolRecallEntryKey(scope, call.idHash)] = entry
	}
	entry.el = s.order.PushBack(entry)
	s.scopes[scope]++
	s.size += entry.bytes
	for s.order.Len() > toolRecallMaxEntries || s.size > toolRecallMaxBytes {
		front := s.order.Front()
		if front == nil {
			break
		}
		s.dropLocked(front.Value.(*toolRecallEntry))
	}
	s.diag.recorded++
	return true
}

func (s *toolRecallStore) lookup(scope string, call toolRecallCall) (*toolRecallEntry, bool) {
	if s == nil || scope == "" {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	entry := s.entries[toolRecallEntryKey(scope, call.idHash)]
	if entry == nil {
		return nil, false
	}
	return entry, true
}

func (s *toolRecallStore) expireLocked() {
	if s.order == nil {
		return
	}
	now := s.clock()
	for front := s.order.Front(); front != nil; front = s.order.Front() {
		entry := front.Value.(*toolRecallEntry)
		if now.Sub(entry.at) < toolRecallTTL {
			return
		}
		s.dropLocked(entry)
	}
}

func (s *toolRecallStore) dropLocked(entry *toolRecallEntry) {
	if entry == nil || entry.el == nil {
		return
	}
	if s.order != nil {
		s.order.Remove(entry.el)
	}
	entry.el = nil
	for _, call := range entry.calls {
		key := toolRecallEntryKey(entry.scope, call.idHash)
		if s.entries[key] == entry {
			delete(s.entries, key)
		}
	}
	if s.scopes[entry.scope]--; s.scopes[entry.scope] <= 0 {
		delete(s.scopes, entry.scope)
	}
	s.size -= entry.bytes
	if s.size < 0 {
		s.size = 0
	}
}

func (s *toolRecallStore) note(reason string) {
	if s == nil || reason == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.diag.skipped == nil {
		s.diag.skipped = map[string]uint64{}
	}
	s.diag.skipped[reason]++
}

func (s *toolRecallStore) noteDiscarded(reason string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.diag.discarded++
	if reason != "" {
		if s.diag.skipped == nil {
			s.diag.skipped = map[string]uint64{}
		}
		s.diag.skipped[reason]++
	}
	s.mu.Unlock()
}

func (s *toolRecallStore) noteBackfilled() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.diag.backfilled++
	s.mu.Unlock()
}

func (s *toolRecallStore) reset() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = nil
	s.scopes = nil
	s.order = nil
	s.size = 0
	s.now = nil
	s.diag = toolRecallDiag{}
}

func (s *toolRecallStore) diagCount(name string) uint64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.diag.skipped == nil {
		return 0
	}
	return s.diag.skipped[name]
}

func toolRecallEntryKey(scope string, idHash [32]byte) string {
	return scope + "\x00" + hex.EncodeToString(idHash[:])
}

func toolRecallAllowedField(name string) bool {
	for _, allowed := range toolRecallFieldNames {
		if name == allowed {
			return true
		}
	}
	return false
}

func toolRecallCanonicalArgs(args string) string {
	if args == "" {
		return "{}"
	}
	return args
}

func toolRecallCallHash(id, name, args string) toolRecallCall {
	return toolRecallCall{
		idHash:   sha256.Sum256([]byte(id)),
		nameHash: sha256.Sum256([]byte(name)),
		argsHash: sha256.Sum256([]byte(toolRecallCanonicalArgs(args))),
	}
}

func toolRecallScopeFor(plan *Plan, outcome *AttemptOutcome, req toolRecallRequest) (string, bool) {
	if !req.allowed || plan == nil || plan.Protocol != convert.ProtocolOpenAIChat {
		return "", false
	}
	providerID := int64(0)
	endpointID := int64(0)
	if outcome != nil {
		providerID = outcome.ProviderID
		endpointID = outcome.EndpointID
	}
	if plan.planInput != nil {
		if providerID == 0 {
			providerID = plan.planInput.Target.Provider.ID
		}
		if endpointID == 0 {
			endpointID = plan.planInput.Target.Endpoint.ID
		}
	}
	if providerID <= 0 {
		return "", false
	}
	model := ""
	if plan.Redirect != nil && plan.Redirect.Target != "" {
		model = plan.Redirect.Target
	}
	if model == "" && plan.planInput != nil {
		model = plan.planInput.Client.Model
	}
	if model == "" {
		return "", false
	}
	credential := ""
	if plan.planInput != nil {
		credential = plan.planInput.Target.Provider.Key
	}
	if credential == "" {
		credential = plan.Headers.Get("Authorization")
	}
	if credential == "" {
		credential = plan.Headers.Get("x-api-key")
	}
	if credential == "" {
		return "", false
	}
	hasher := sha256.New()
	write := func(label, value string) {
		hasher.Write([]byte(label))
		hasher.Write([]byte{0})
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(value)))
		hasher.Write(length[:])
		hasher.Write([]byte(value))
	}
	write("user", strconv.FormatInt(req.userID, 10))
	write("key", strconv.FormatInt(req.keyID, 10))
	write("session", req.sessionID)
	write("provider", strconv.FormatInt(providerID, 10))
	write("endpoint_id", strconv.FormatInt(endpointID, 10))
	write("endpoint", plan.URL)
	write("model", model)
	credHash := sha256.Sum256([]byte(credential))
	write("cred", hex.EncodeToString(credHash[:]))
	return hex.EncodeToString(hasher.Sum(nil)), true
}

// applyToolRecallPlan 按已记住的证据补齐发往 Chat 上游的最终正文。
//
// 返回的是浅拷贝计划（原计划的分段/共享字节不被改写）；未补齐时原样返回 plan。
func applyToolRecallPlan(ctx context.Context, plan *Plan, outcome *AttemptOutcome) (*Plan, string) {
	req, ok := toolRecallRequestFrom(ctx)
	if !ok || plan == nil {
		return plan, ""
	}
	scope, ok := toolRecallScopeFor(plan, outcome, req)
	if !ok || !toolRecallDefault.has(scope) {
		return plan, ""
	}
	body := toolRecallPlanBody(plan)
	if len(body) == 0 || !bytes.Contains(body, []byte(`"tool_calls"`)) {
		return plan, ""
	}
	updated, changed, reason := backfillToolRecallChat(body, scope)
	if !changed {
		return plan, reason
	}
	clone := *plan
	clone.Body = updated
	clone.parts = nil
	clone.ContentLength = int64(len(updated))
	toolRecallDefault.noteBackfilled()
	return &clone, ""
}

func toolRecallPlanBody(plan *Plan) []byte {
	if plan == nil {
		return nil
	}
	if plan.Body != nil {
		return plan.Body
	}
	if plan.parts != nil {
		return plan.parts.materialize()
	}
	return nil
}

type toolRecallFieldState struct {
	present  bool
	nonEmpty bool
	valid    bool
}

func (s *toolRecallFieldState) UnmarshalJSON(data []byte) error {
	s.present = true
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		s.valid = true
		return nil
	}
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		s.valid = true
		s.nonEmpty = len(trimmed) > 2
		return nil
	}
	s.valid = false
	s.nonEmpty = true
	return nil
}

type toolRecallWireCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type toolRecallWireMessage struct {
	Role             string               `json:"role"`
	ToolCalls        []toolRecallWireCall `json:"tool_calls"`
	ToolCallID       string               `json:"tool_call_id"`
	ReasoningContent toolRecallFieldState `json:"reasoning_content"`
	Reasoning        toolRecallFieldState `json:"reasoning"`
}

type toolRecallCandidate struct {
	index int
	calls []toolRecallCall
	state [2]toolRecallFieldState
	add   []toolRecallField
}

func backfillToolRecallChat(body []byte, scope string) ([]byte, bool, string) {
	var parsed struct {
		Messages []toolRecallWireMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || len(parsed.Messages) == 0 {
		return body, false, ""
	}
	candidates, anomaly := scanToolRecallMessages(parsed.Messages)
	if anomaly != "" {
		toolRecallDefault.note(anomaly)
		return body, false, anomaly
	}
	var edits []toolRecallEdit
	skipCode := ""
	for _, candidate := range candidates {
		var missing [2]bool
		uncertain := false
		need := false
		for i := range toolRecallFieldNames {
			state := candidate.state[i]
			if state.present && !state.valid {
				uncertain = true
				break
			}
			if state.nonEmpty {
				continue
			}
			missing[i] = true
			need = true
		}
		if uncertain {
			skipCode = "field_type"
			toolRecallDefault.note(skipCode)
			continue
		}
		if !need {
			continue
		}
		entry, ok := toolRecallDefault.lookup(scope, candidate.calls[0])
		if !ok {
			continue
		}
		if !toolRecallEntryMatches(entry, candidate.calls) {
			skipCode = "call_mismatch"
			toolRecallDefault.note(skipCode)
			continue
		}
		var add []toolRecallField
		replace := false
		for _, field := range entry.fields {
			index := toolRecallFieldIndex(field.name)
			if index >= 0 && missing[index] {
				add = append(add, field)
				if candidate.state[index].present {
					replace = true
				}
			}
		}
		if len(add) == 0 {
			continue
		}
		edits = append(edits, toolRecallEdit{index: candidate.index, fields: add, replace: replace})
	}
	if len(edits) == 0 {
		return body, false, skipCode
	}
	updated, ok := insertToolRecallFields(body, edits)
	if !ok {
		return body, false, skipCode
	}
	return updated, true, ""
}

func toolRecallFieldIndex(name string) int {
	for i, candidate := range toolRecallFieldNames {
		if candidate == name {
			return i
		}
	}
	return -1
}

func toolRecallEntryMatches(entry *toolRecallEntry, calls []toolRecallCall) bool {
	if entry == nil || len(entry.calls) != len(calls) {
		return false
	}
	used := make([]bool, len(entry.calls))
	for _, call := range calls {
		matched := false
		for i, expected := range entry.calls {
			if !used[i] && expected == call {
				used[i] = true
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func scanToolRecallMessages(messages []toolRecallWireMessage) ([]toolRecallCandidate, string) {
	var candidates []toolRecallCandidate
	var pending map[string]bool
	var answered map[string]bool
	pendingOpen := false
	pendingCount := 0
	answeredCount := 0
	for i, message := range messages {
		switch message.Role {
		case "assistant":
			if pendingOpen {
				return nil, "unpaired_tool_calls"
			}
			if message.ToolCallID != "" {
				return nil, "orphan_tool_result"
			}
			if len(message.ToolCalls) == 0 {
				continue
			}
			if len(message.ToolCalls) > toolRecallMaxEntryCalls {
				return nil, "malformed_tool_calls"
			}
			seen := map[string]bool{}
			calls := make([]toolRecallCall, 0, len(message.ToolCalls))
			for _, call := range message.ToolCalls {
				if call.ID == "" || len(call.ID) > toolRecallMaxCallIDLength ||
					call.Function.Name == "" || len(call.Function.Name) > toolRecallMaxCallNameBytes ||
					seen[call.ID] {
					return nil, "malformed_tool_calls"
				}
				seen[call.ID] = true
				calls = append(calls, toolRecallCallHash(call.ID, call.Function.Name, call.Function.Arguments))
			}
			pending = seen
			answered = map[string]bool{}
			pendingOpen = true
			pendingCount = len(calls)
			answeredCount = 0
			candidate := toolRecallCandidate{index: i, calls: calls}
			candidate.state[0] = message.ReasoningContent
			candidate.state[1] = message.Reasoning
			candidates = append(candidates, candidate)
		case "tool":
			if !pendingOpen || message.ToolCallID == "" || !pending[message.ToolCallID] {
				return nil, "orphan_tool_result"
			}
			if answered[message.ToolCallID] {
				return nil, "duplicate_tool_result"
			}
			answered[message.ToolCallID] = true
			answeredCount++
			if answeredCount == pendingCount {
				pendingOpen = false
				pending = nil
				answered = nil
				pendingCount = 0
				answeredCount = 0
			}
		default:
			if pendingOpen {
				return nil, "unpaired_tool_calls"
			}
			if message.ToolCallID != "" {
				return nil, "orphan_tool_result"
			}
		}
	}
	if pendingOpen {
		return nil, "unpaired_tool_calls"
	}
	return candidates, ""
}

type toolRecallEdit struct {
	index   int
	fields  []toolRecallField
	replace bool
}

type toolRecallSpan struct {
	start int
	end   int
}

func insertToolRecallFields(body []byte, edits []toolRecallEdit) ([]byte, bool) {
	spans, ok := locateToolRecallMessageSpans(body)
	if !ok {
		return body, false
	}
	total := len(body)
	for _, edit := range edits {
		if edit.index < 0 || edit.index >= len(spans) {
			return body, false
		}
		for _, field := range edit.fields {
			encoded, err := json.Marshal(field.value)
			if err != nil {
				return body, false
			}
			total += len(field.name) + len(encoded) + 4
		}
	}
	out := make([]byte, 0, total)
	last := 0
	editIndex := 0
	for i, span := range spans {
		if editIndex >= len(edits) || edits[editIndex].index != i {
			continue
		}
		edit := edits[editIndex]
		if span.start <= last || span.end <= span.start || span.end > len(body) {
			return body, false
		}
		if edit.replace {
			var object map[string]json.RawMessage
			if json.Unmarshal(body[span.start:span.end], &object) != nil {
				return body, false
			}
			if object == nil {
				return body, false
			}
			for _, field := range edit.fields {
				value, err := json.Marshal(field.value)
				if err != nil {
					return body, false
				}
				object[field.name] = json.RawMessage(value)
			}
			marshaled, err := json.Marshal(object)
			if err != nil {
				return body, false
			}
			out = append(out, body[last:span.start]...)
			out = append(out, marshaled...)
			last = span.end
			editIndex++
			continue
		}
		brace := span.end - 1
		if brace < last || body[brace] != '}' {
			return body, false
		}
		out = append(out, body[last:brace]...)
		for _, field := range edit.fields {
			key, err := json.Marshal(field.name)
			if err != nil {
				return body, false
			}
			value, err := json.Marshal(field.value)
			if err != nil {
				return body, false
			}
			out = append(out, ',')
			out = append(out, key...)
			out = append(out, ':')
			out = append(out, value...)
		}
		out = append(out, body[brace:span.end]...)
		last = span.end
		editIndex++
	}
	out = append(out, body[last:]...)
	if !json.Valid(out) {
		return body, false
	}
	return out, true
}

func locateToolRecallMessageSpans(body []byte) ([]toolRecallSpan, bool) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	tok, err := decoder.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, false
	}
	var spans []toolRecallSpan
	seen := false
	for decoder.More() {
		keyTok, err := decoder.Token()
		if err != nil {
			return nil, false
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, false
		}
		if key != "messages" {
			if err := skipToolRecallJSONValue(decoder); err != nil {
				return nil, false
			}
			continue
		}
		if seen {
			return nil, false
		}
		seen = true
		startTok, err := decoder.Token()
		if err != nil || startTok != json.Delim('[') {
			return nil, false
		}
		for decoder.More() {
			rawStart := int(decoder.InputOffset())
			if err := skipToolRecallJSONValue(decoder); err != nil {
				return nil, false
			}
			end := int(decoder.InputOffset())
			start := rawStart
			for start < end {
				switch body[start] {
				case ' ', '\t', '\n', '\r', ',':
					start++
					continue
				}
				break
			}
			for end > start {
				switch body[end-1] {
				case ' ', '\t', '\n', '\r':
					end--
					continue
				}
				break
			}
			spans = append(spans, toolRecallSpan{start: start, end: end})
		}
		closeTok, err := decoder.Token()
		if err != nil || closeTok != json.Delim(']') {
			return nil, false
		}
	}
	if !seen {
		return nil, false
	}
	return spans, true
}

func skipToolRecallJSONValue(decoder *json.Decoder) error {
	tok, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok || (delim != '{' && delim != '[') {
		return nil
	}
	depth := 1
	for depth > 0 {
		tok, err := decoder.Token()
		if err != nil {
			return err
		}
		if inner, ok := tok.(json.Delim); ok {
			switch inner {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
	}
	return nil
}
