package forward

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
	"github.com/fanxcv/claude-code-hub-go/go/internal/egress"
	"github.com/fanxcv/claude-code-hub-go/go/internal/gate"
)

const (
	compactBridgeCapabilityTTL        = 24 * time.Hour
	compactBridgeCapabilityMaxEntries = 1024
	compactBridgeMaxFrameBytes        = 4 << 20
	compactBridgeReadChunk            = 32 << 10
)

type compactBridgeCapabilityEntry struct {
	triggerReady  bool
	legacyMissing bool
	expiresAt     time.Time
}

// compactBridgeCapabilityCache 只保存强摘要键；不保存账号、端点、模型或凭据原文。
type compactBridgeCapabilityCache struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	entries    map[[32]byte]compactBridgeCapabilityEntry
}

func newCompactBridgeCapabilityCache(ttl time.Duration, maxEntries int) *compactBridgeCapabilityCache {
	if ttl <= 0 {
		ttl = compactBridgeCapabilityTTL
	}
	if maxEntries <= 0 {
		maxEntries = compactBridgeCapabilityMaxEntries
	}
	return &compactBridgeCapabilityCache{
		ttl:        ttl,
		maxEntries: maxEntries,
		entries:    make(map[[32]byte]compactBridgeCapabilityEntry),
	}
}

var defaultCompactBridgeCapabilityCache = newCompactBridgeCapabilityCache(
	compactBridgeCapabilityTTL,
	compactBridgeCapabilityMaxEntries,
)

func (c *compactBridgeCapabilityCache) lookup(key [32]byte, providerType convert.ProviderType, now time.Time) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return false
	}
	if !now.Before(entry.expiresAt) {
		delete(c.entries, key)
		return false
	}
	if providerType == convert.ProviderOpenAICompatible {
		return entry.triggerReady && entry.legacyMissing
	}
	return entry.triggerReady
}

func (c *compactBridgeCapabilityCache) rememberTrigger(key [32]byte, now time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; !exists {
		c.pruneLocked(now)
	}
	entry := c.entries[key]
	entry.triggerReady = true
	entry.expiresAt = now.Add(c.ttl)
	c.entries[key] = entry
}

func (c *compactBridgeCapabilityCache) rememberLegacyMissing(key [32]byte, now time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; !exists {
		c.pruneLocked(now)
	}
	entry := c.entries[key]
	entry.legacyMissing = true
	entry.expiresAt = now.Add(c.ttl)
	c.entries[key] = entry
}

func (c *compactBridgeCapabilityCache) pruneLocked(now time.Time) {
	for key, entry := range c.entries {
		if !now.Before(entry.expiresAt) {
			delete(c.entries, key)
		}
	}
	for len(c.entries) >= c.maxEntries {
		var oldestKey [32]byte
		var oldest time.Time
		found := false
		for key, entry := range c.entries {
			if !found || entry.expiresAt.Before(oldest) {
				oldestKey, oldest, found = key, entry.expiresAt, true
			}
		}
		if !found {
			return
		}
		delete(c.entries, oldestKey)
	}
}

func writeCompactBridgePart(digest hash.Hash, value string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = digest.Write(length[:])
	_, _ = digest.Write([]byte(value))
}

func compactBridgeBaseURL(provider Provider, endpoint Endpoint) string {
	base := strings.TrimSpace(endpoint.URL)
	if base == "" {
		base = strings.TrimSpace(provider.URL)
	}
	if base == "" {
		return ""
	}
	parsed, err := url.Parse(base)
	if err != nil {
		return strings.TrimRight(base, "/")
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

func compactBridgeCapabilityKey(provider Provider, endpoint Endpoint, model string) ([32]byte, bool) {
	model = strings.TrimSpace(model)
	baseURL := compactBridgeBaseURL(provider, endpoint)
	if provider.ID <= 0 || strings.TrimSpace(provider.Key) == "" || baseURL == "" || model == "" {
		return [32]byte{}, false
	}
	digest := sha256.New()
	writeCompactBridgePart(digest, "compact-bridge-capability:v1")
	writeCompactBridgePart(digest, strconv.FormatInt(provider.ID, 10))
	writeCompactBridgePart(digest, string(provider.Type))
	writeCompactBridgePart(digest, provider.Key)
	writeCompactBridgePart(digest, strconv.FormatInt(endpoint.ID, 10))
	writeCompactBridgePart(digest, baseURL)
	writeCompactBridgePart(digest, model)
	var key [32]byte
	copy(key[:], digest.Sum(nil))
	return key, true
}

func compactBridgePlanModel(plan *Plan) string {
	if plan == nil || plan.planInput == nil {
		return ""
	}
	model := strings.TrimSpace(plan.planInput.Client.Model)
	if plan.Redirect != nil && strings.TrimSpace(plan.Redirect.Target) != "" {
		model = strings.TrimSpace(plan.Redirect.Target)
	}
	if model == "" {
		if text, ok := planBodyModel(plan); ok {
			model = text
		}
	}
	return model
}

// RememberCompactTriggerSuccess 记住同一账号、端点与实际模型上真实成功的触发式压缩。
// 由数据面在 01/02 的成功终态接缝调用；不要求稳定 session。
func RememberCompactTriggerSuccess(provider Provider, endpoint Endpoint, plan *Plan) {
	if plan == nil || !plan.isCompactionTriggerRequest() {
		return
	}
	if provider.ID == 0 && plan.planInput != nil {
		provider = plan.planInput.Target.Provider
	}
	if endpoint.ID == 0 && endpoint.URL == "" && plan.planInput != nil {
		endpoint = plan.planInput.Target.Endpoint
	}
	key, ok := compactBridgeCapabilityKey(provider, endpoint, compactBridgePlanModel(plan))
	if !ok {
		return
	}
	defaultCompactBridgeCapabilityCache.rememberTrigger(key, time.Now())
}

func isNativeCodexSubscriptionBase(baseURL string) bool {
	if baseURL == "" {
		return false
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if host != "chatgpt.com" && host != "www.chatgpt.com" {
		return false
	}
	return strings.Contains(strings.TrimRight(parsed.Path, "/"), "/backend-api/codex")
}

func unaryCompactBridgeEligible(in PlanInput, plan *Plan, redirect *ModelRedirect) bool {
	if plan == nil || plan.Conversion != nil {
		return false
	}
	if !strings.EqualFold(in.Client.Method, http.MethodPost) || in.Client.Format != convert.FormatResponse ||
		!in.Client.HasBody || in.Client.MultipartBody {
		return false
	}
	if strings.ToLower(egress.NormalizePath(in.Client.Path)) != "/v1/responses/compact" {
		return false
	}
	provider := in.Target.Provider
	switch provider.Type {
	case convert.ProviderCodex:
		if plan.Protocol != convert.ProtocolOpenAIResponses {
			return false
		}
	case convert.ProviderOpenAICompatible:
		if in.ConversionEnabled {
			return false
		}
	default:
		return false
	}
	model := strings.TrimSpace(in.Client.Model)
	if redirect != nil && strings.TrimSpace(redirect.Target) != "" {
		model = strings.TrimSpace(redirect.Target)
	}
	if model == "" {
		return false
	}
	if provider.Type == convert.ProviderCodex &&
		isNativeCodexSubscriptionBase(compactBridgeBaseURL(provider, in.Target.Endpoint)) {
		return true
	}
	key, ok := compactBridgeCapabilityKey(provider, in.Target.Endpoint, model)
	if !ok {
		return false
	}
	return defaultCompactBridgeCapabilityCache.lookup(key, provider.Type, time.Now())
}

func compactBridgeMeaningful(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) && !bytes.Equal(trimmed, []byte(`""`))
}

func compactBridgeBoolValue(raw json.RawMessage) (bool, bool) {
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, false
	}
	return value, true
}

type compactBridgeTextPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type compactBridgeUserMessage struct {
	Type    string                  `json:"type"`
	Role    string                  `json:"role"`
	Content []compactBridgeTextPart `json:"content"`
}

func compactBridgeStringInput(text string) json.RawMessage {
	encoded, err := json.Marshal(compactBridgeUserMessage{
		Type: "message",
		Role: "user",
		Content: []compactBridgeTextPart{{
			Type: "input_text",
			Text: text,
		}},
	})
	if err != nil {
		return nil
	}
	return encoded
}

type compactBridgeField struct {
	name   string
	keyRaw json.RawMessage
	value  json.RawMessage
}

func compactBridgeSkipSpace(raw []byte, index int) int {
	for index < len(raw) {
		switch raw[index] {
		case ' ', '\t', '\n', '\r':
			index++
		default:
			return index
		}
	}
	return index
}

func compactBridgeSkipString(raw []byte, index int) (int, bool) {
	index++
	for index < len(raw) {
		switch raw[index] {
		case '\\':
			index += 2
		case '"':
			return index + 1, true
		default:
			index++
		}
	}
	return 0, false
}

func compactBridgeSkipValue(raw []byte, index int) (int, bool) {
	if index >= len(raw) {
		return 0, false
	}
	switch raw[index] {
	case '"':
		return compactBridgeSkipString(raw, index)
	case '{', '[':
		depth := 0
		for index < len(raw) {
			switch raw[index] {
			case '"':
				next, ok := compactBridgeSkipString(raw, index)
				if !ok {
					return 0, false
				}
				index = next
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return index + 1, true
				}
			}
			index++
		}
		return 0, false
	default:
		start := index
		for index < len(raw) && raw[index] != ',' && raw[index] != '}' && raw[index] != ']' &&
			raw[index] != ' ' && raw[index] != '\t' && raw[index] != '\n' && raw[index] != '\r' {
			index++
		}
		if index == start {
			return 0, false
		}
		return index, true
	}
}

func compactBridgeScanObject(raw []byte) ([]compactBridgeField, bool) {
	if !json.Valid(raw) {
		return nil, false
	}
	fields := make([]compactBridgeField, 0, 8)
	seen := map[string]bool{}
	index := compactBridgeSkipSpace(raw, 0)
	if index >= len(raw) || raw[index] != '{' {
		return nil, false
	}
	index++
	for {
		index = compactBridgeSkipSpace(raw, index)
		if index >= len(raw) {
			return nil, false
		}
		if raw[index] == '}' {
			index++
			return fields, compactBridgeSkipSpace(raw, index) == len(raw)
		}
		if raw[index] != '"' {
			return nil, false
		}
		keyStart := index
		keyEnd, ok := compactBridgeSkipString(raw, index)
		if !ok {
			return nil, false
		}
		var name string
		if json.Unmarshal(raw[keyStart:keyEnd], &name) != nil || seen[name] {
			return nil, false
		}
		seen[name] = true
		index = compactBridgeSkipSpace(raw, keyEnd)
		if index >= len(raw) || raw[index] != ':' {
			return nil, false
		}
		index = compactBridgeSkipSpace(raw, index+1)
		valueStart := index
		valueEnd, ok := compactBridgeSkipValue(raw, index)
		if !ok {
			return nil, false
		}
		fields = append(fields, compactBridgeField{
			name:   name,
			keyRaw: append(json.RawMessage(nil), bytes.TrimSpace(raw[keyStart:keyEnd])...),
			value:  raw[valueStart:valueEnd],
		})
		index = compactBridgeSkipSpace(raw, valueEnd)
		if index >= len(raw) {
			return nil, false
		}
		switch raw[index] {
		case ',':
			index++
		case '}':
			index++
			return fields, compactBridgeSkipSpace(raw, index) == len(raw)
		default:
			return nil, false
		}
	}
}

func compactBridgeScanArray(raw []byte) ([]json.RawMessage, bool) {
	items := make([]json.RawMessage, 0, 4)
	index := compactBridgeSkipSpace(raw, 0)
	if index >= len(raw) || raw[index] != '[' {
		return nil, false
	}
	index++
	for {
		index = compactBridgeSkipSpace(raw, index)
		if index >= len(raw) {
			return nil, false
		}
		if raw[index] == ']' {
			index++
			return items, compactBridgeSkipSpace(raw, index) == len(raw)
		}
		if len(items) > 0 && raw[index] == ',' {
			index = compactBridgeSkipSpace(raw, index+1)
		}
		start := index
		end, ok := compactBridgeSkipValue(raw, index)
		if !ok {
			return nil, false
		}
		items = append(items, raw[start:end])
		index = compactBridgeSkipSpace(raw, end)
		if index >= len(raw) {
			return nil, false
		}
		if raw[index] == ']' {
			index++
			return items, compactBridgeSkipSpace(raw, index) == len(raw)
		}
		if raw[index] != ',' {
			return nil, false
		}
	}
}

func compactBridgeFieldValue(fields []compactBridgeField, name string) (json.RawMessage, bool) {
	for _, field := range fields {
		if field.name == name {
			return field.value, true
		}
	}
	return nil, false
}

func compactBridgeSpliceBody(fields []compactBridgeField, items []json.RawMessage) []byte {
	var buffer bytes.Buffer
	buffer.WriteByte('{')
	first := true
	for _, field := range fields {
		if field.name == "input" || field.name == "stream" || field.name == "store" {
			continue
		}
		if !first {
			buffer.WriteByte(',')
		}
		first = false
		buffer.Write(field.keyRaw)
		buffer.WriteByte(':')
		buffer.Write(field.value)
	}
	if !first {
		buffer.WriteByte(',')
	}
	buffer.WriteString(`"input":[`)
	for index, item := range items {
		if index > 0 {
			buffer.WriteByte(',')
		}
		buffer.Write(bytes.TrimSpace(item))
	}
	buffer.WriteString(`],"stream":true,"store":false}`)
	return buffer.Bytes()
}

func adaptUnaryCompactBridgeBody(body []byte) ([]byte, []json.RawMessage, bool) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil, false
	}
	fields, ok := compactBridgeScanObject(body)
	if !ok {
		return nil, nil, false
	}
	modelRaw, ok := compactBridgeFieldValue(fields, "model")
	if !ok {
		return nil, nil, false
	}
	var model string
	if json.Unmarshal(modelRaw, &model) != nil || strings.TrimSpace(model) == "" {
		return nil, nil, false
	}
	if raw, ok := compactBridgeFieldValue(fields, "previous_response_id"); ok && compactBridgeMeaningful(raw) {
		return nil, nil, false
	}
	if raw, ok := compactBridgeFieldValue(fields, "conversation"); ok && compactBridgeMeaningful(raw) {
		return nil, nil, false
	}
	for _, name := range []string{"store", "background", "stream"} {
		raw, present := compactBridgeFieldValue(fields, name)
		if !present {
			continue
		}
		value, valid := compactBridgeBoolValue(raw)
		if !valid || value {
			return nil, nil, false
		}
	}
	inputRaw, ok := compactBridgeFieldValue(fields, "input")
	if !ok {
		return nil, nil, false
	}
	trimmedInput := bytes.TrimSpace(inputRaw)
	var items []json.RawMessage
	var kept []json.RawMessage
	switch {
	case len(trimmedInput) > 0 && trimmedInput[0] == '"':
		var text string
		if json.Unmarshal(trimmedInput, &text) != nil || text == "" {
			return nil, nil, false
		}
		message := compactBridgeStringInput(text)
		if message == nil {
			return nil, nil, false
		}
		items = []json.RawMessage{message, json.RawMessage(`{"type":"compaction_trigger"}`)}
		kept = []json.RawMessage{message}
	case len(trimmedInput) > 0 && trimmedInput[0] == '[':
		scanned, ok := compactBridgeScanArray(trimmedInput)
		if !ok || len(scanned) == 0 {
			return nil, nil, false
		}
		items = scanned
		triggerCount := 0
		triggerIndex := -1
		for index, item := range items {
			trimmedItem := bytes.TrimSpace(item)
			if len(trimmedItem) == 0 || trimmedItem[0] != '{' {
				return nil, nil, false
			}
			var meta struct {
				Type string `json:"type"`
				Role string `json:"role"`
			}
			if json.Unmarshal(trimmedItem, &meta) != nil {
				return nil, nil, false
			}
			if meta.Type == "compaction_trigger" {
				triggerCount++
				triggerIndex = index
				continue
			}
			if meta.Role == "user" && (meta.Type == "message" || meta.Type == "") {
				kept = append(kept, append(json.RawMessage(nil), trimmedItem...))
			}
		}
		if triggerCount > 0 && (triggerCount != 1 || triggerIndex != len(items)-1) {
			return nil, nil, false
		}
		if triggerCount == 0 {
			items = append(items, json.RawMessage(`{"type":"compaction_trigger"}`))
		}
	default:
		return nil, nil, false
	}
	return compactBridgeSpliceBody(fields, items), kept, true
}

func bodyHasCompactionTrigger(body []byte) bool {
	if len(bytes.TrimSpace(body)) == 0 {
		return false
	}
	var top struct {
		Input json.RawMessage `json:"input"`
	}
	if json.Unmarshal(body, &top) != nil || len(bytes.TrimSpace(top.Input)) == 0 {
		return false
	}
	var items []json.RawMessage
	if json.Unmarshal(top.Input, &items) != nil || len(items) == 0 {
		return false
	}
	var last struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(items[len(items)-1], &last) != nil {
		return false
	}
	return last.Type == "compaction_trigger"
}

func (p *Plan) isCompactionTriggerRequest() bool {
	if p == nil || p.planInput == nil {
		return false
	}
	client := p.planInput.Client
	if !strings.EqualFold(client.Method, http.MethodPost) || client.Format != convert.FormatResponse {
		return false
	}
	if strings.ToLower(egress.NormalizePath(client.Path)) != "/v1/responses" {
		return false
	}
	return bodyHasCompactionTrigger(client.Body)
}

func (p *Plan) isUnaryCompactRequest() bool {
	if p == nil || p.planInput == nil {
		return false
	}
	client := p.planInput.Client
	return strings.EqualFold(client.Method, http.MethodPost) &&
		strings.ToLower(egress.NormalizePath(client.Path)) == "/v1/responses/compact" &&
		client.Format == convert.FormatResponse && !client.MultipartBody
}

var compactBridgeExplicitMissingPhrases = []string{
	"unknown endpoint",
	"endpoint not found",
	"endpoint does not exist",
	"endpoint is not supported",
	"endpoint not supported",
	"unsupported endpoint",
	"route not found",
	"route does not exist",
	"no route",
	"unknown route",
	"unknown path",
	"path not found",
	"not implemented",
	"unrecognized request url",
	"invalid url",
	"no handler",
}

func legacyCompactEndpointMissing(status int, body string) bool {
	if status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented {
		return true
	}
	if status != http.StatusNotFound && status != http.StatusBadRequest {
		return false
	}
	lower := strings.ToLower(body)
	for _, rejected := range []string{"model", "permission", "unauthorized", "forbidden"} {
		if strings.Contains(lower, rejected) {
			return false
		}
	}
	for _, phrase := range compactBridgeExplicitMissingPhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

func (d Deps) noteLegacyCompactUnsupported(plan *Plan, status int, body string) {
	if plan == nil || plan.UnaryCompactBridge || plan.Conversion != nil || !plan.isUnaryCompactRequest() {
		return
	}
	provider := plan.planInput.Target.Provider
	if provider.Type != convert.ProviderOpenAICompatible {
		return
	}
	if !legacyCompactEndpointMissing(status, body) {
		return
	}
	endpoint := plan.planInput.Target.Endpoint
	key, ok := compactBridgeCapabilityKey(provider, endpoint, compactBridgePlanModel(plan))
	if !ok {
		return
	}
	defaultCompactBridgeCapabilityCache.rememberLegacyMissing(key, time.Now())
}

type compactBridgeResponsePayload struct {
	ID        string            `json:"id"`
	Object    string            `json:"object"`
	Status    string            `json:"status"`
	Error     json.RawMessage   `json:"error"`
	Response  json.RawMessage   `json:"response"`
	Output    []json.RawMessage `json:"output"`
	Item      json.RawMessage   `json:"item"`
	CreatedAt json.RawMessage   `json:"created_at"`
	Usage     json.RawMessage   `json:"usage"`
}

type compactBridgeEnvelope struct {
	Type     string          `json:"type"`
	Item     json.RawMessage `json:"item"`
	Response json.RawMessage `json:"response"`
}

func compactBridgeErrorEmpty(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func compactBridgeCompleted(resp compactBridgeResponsePayload) bool {
	if !compactBridgeErrorEmpty(resp.Error) {
		return false
	}
	return resp.Status == "" || resp.Status == "completed"
}

func compactBridgeValidCompactionItem(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var item struct {
		Type             string `json:"type"`
		EncryptedContent string `json:"encrypted_content"`
	}
	if json.Unmarshal(trimmed, &item) != nil {
		return false
	}
	return item.Type == "compaction" && strings.TrimSpace(item.EncryptedContent) != ""
}

func compactBridgeCompactionItems(items []json.RawMessage) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		if !compactBridgeValidCompactionItem(item) {
			continue
		}
		var key struct {
			EncryptedContent string `json:"encrypted_content"`
		}
		if json.Unmarshal(item, &key) != nil || seen[key.EncryptedContent] {
			continue
		}
		seen[key.EncryptedContent] = true
		out = append(out, append(json.RawMessage(nil), bytes.TrimSpace(item)...))
	}
	return out
}

type compactBridgeSSECollector struct {
	parser        *gate.Parser
	terminal      bool
	terminalOK    bool
	failed        bool
	invalid       bool
	responseID    string
	createdAt     json.RawMessage
	usage         json.RawMessage
	doneItems     []json.RawMessage
	terminalItems []json.RawMessage
}

func newCompactBridgeSSECollector() *compactBridgeSSECollector {
	return &compactBridgeSSECollector{
		parser: gate.NewParser(gate.ParserOptions{MaxBufferedBytes: compactBridgeMaxFrameBytes}),
	}
}

func (c *compactBridgeSSECollector) visit(frame gate.Frame) bool {
	data := strings.TrimSpace(frame.Data)
	if data == "" || data == "[DONE]" {
		return true
	}
	var envelope compactBridgeEnvelope
	if json.Unmarshal([]byte(data), &envelope) != nil {
		c.invalid = true
		return true
	}
	event := strings.TrimSpace(frame.Event)
	if strings.TrimSpace(envelope.Type) != "" {
		event = strings.TrimSpace(envelope.Type)
	}
	switch event {
	case "response.output_item.done":
		if compactBridgeValidCompactionItem(envelope.Item) {
			c.doneItems = append(c.doneItems, append(json.RawMessage(nil), bytes.TrimSpace(envelope.Item)...))
		}
	case "response.completed", "response.done":
		if c.terminal || c.failed {
			return true
		}
		c.collectTerminal(envelope.Response, data)
	case "response.failed", "error", "response.incomplete":
		c.failed = true
	}
	return true
}

func (c *compactBridgeSSECollector) collectTerminal(raw json.RawMessage, data string) {
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = json.RawMessage(data)
	}
	var wrapper compactBridgeResponsePayload
	if json.Unmarshal(raw, &wrapper) != nil {
		c.terminal = true
		c.invalid = true
		return
	}
	if responseRaw := bytes.TrimSpace(wrapper.Response); len(responseRaw) > 0 && responseRaw[0] == '{' {
		raw = wrapper.Response
	}
	var resp compactBridgeResponsePayload
	if json.Unmarshal(raw, &resp) != nil {
		c.terminal = true
		c.invalid = true
		return
	}
	c.terminal = true
	if !compactBridgeCompleted(resp) {
		c.invalid = true
		return
	}
	c.terminalOK = true
	c.responseID = resp.ID
	c.createdAt = append(json.RawMessage(nil), bytes.TrimSpace(resp.CreatedAt)...)
	c.usage = append(json.RawMessage(nil), bytes.TrimSpace(resp.Usage)...)
	c.terminalItems = append(c.terminalItems, compactBridgeCompactionItems(resp.Output)...)
	if compactBridgeValidCompactionItem(resp.Item) {
		c.terminalItems = append(c.terminalItems, compactBridgeCompactionItems([]json.RawMessage{resp.Item})...)
	}
}

func (c *compactBridgeSSECollector) push(chunk []byte) error {
	if _, err := c.parser.Visit(chunk, c.visit); err != nil {
		return err
	}
	return nil
}

func (c *compactBridgeSSECollector) finish() error {
	if _, err := c.parser.FinishVisit(c.visit); err != nil {
		return err
	}
	return nil
}

func (c *compactBridgeSSECollector) reply(kept []json.RawMessage) ([]byte, string) {
	if c == nil || c.invalid {
		return nil, "invalid"
	}
	if c.failed {
		return nil, "failed"
	}
	if !c.terminal || !c.terminalOK {
		return nil, "incomplete"
	}
	items := c.terminalItems
	if len(items) == 0 {
		items = compactBridgeCompactionItems(c.doneItems)
	}
	if len(items) == 0 {
		return nil, "missing item"
	}
	body, err := marshalCompactBridgeReply(c.responseID, c.createdAt, c.usage, kept, items)
	if err != nil {
		return nil, "encode"
	}
	return body, ""
}

func compactBridgeFallbackID(items []json.RawMessage) string {
	digest := sha256.New()
	writeCompactBridgePart(digest, "compact-bridge-id:v1")
	for _, item := range items {
		writeCompactBridgePart(digest, string(bytes.TrimSpace(item)))
	}
	return "cmp_" + hex.EncodeToString(digest.Sum(nil)[:12])
}

func marshalCompactBridgeReply(
	id string,
	createdAt json.RawMessage,
	usage json.RawMessage,
	kept []json.RawMessage,
	items []json.RawMessage,
) ([]byte, error) {
	if strings.TrimSpace(id) == "" {
		id = compactBridgeFallbackID(items)
	}
	encodedID, err := json.Marshal(id)
	if err != nil {
		return nil, err
	}
	var buffer bytes.Buffer
	buffer.WriteString(`{"id":`)
	buffer.Write(encodedID)
	buffer.WriteString(`,"object":"response.compaction","created_at":`)
	created := bytes.TrimSpace(createdAt)
	if len(created) > 0 && !bytes.Equal(created, []byte("null")) {
		buffer.Write(created)
	} else {
		buffer.WriteString(strconv.FormatInt(time.Now().Unix(), 10))
	}
	buffer.WriteString(`,"output":[`)
	first := true
	for _, raw := range append(append([]json.RawMessage(nil), kept...), items...) {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			continue
		}
		if !first {
			buffer.WriteByte(',')
		}
		first = false
		buffer.Write(trimmed)
	}
	buffer.WriteByte(']')
	if value := bytes.TrimSpace(usage); len(value) > 0 && value[0] == '{' {
		buffer.WriteString(`,"usage":`)
		buffer.Write(value)
	}
	buffer.WriteByte('}')
	return buffer.Bytes(), nil
}

func parseCompactBridgeJSON(body []byte, kept []json.RawMessage) ([]byte, string) {
	var payload compactBridgeResponsePayload
	if json.Unmarshal(body, &payload) != nil {
		return nil, "invalid"
	}
	if payload.Object == "response.compaction" {
		if !compactBridgeErrorEmpty(payload.Error) {
			return nil, "failed"
		}
		if payload.Status != "" && payload.Status != "completed" {
			return nil, "incomplete"
		}
		items := compactBridgeCompactionItems(payload.Output)
		if len(items) == 0 {
			return nil, "missing item"
		}
		reply, err := marshalCompactBridgeReply(payload.ID, payload.CreatedAt, payload.Usage, kept, items)
		if err != nil {
			return nil, "encode"
		}
		return reply, ""
	}
	raw := body
	if nested := bytes.TrimSpace(payload.Response); len(nested) > 0 && nested[0] == '{' {
		raw = nested
	}
	var resp compactBridgeResponsePayload
	if json.Unmarshal(raw, &resp) != nil {
		return nil, "invalid"
	}
	if !compactBridgeCompleted(resp) {
		return nil, "incomplete"
	}
	items := compactBridgeCompactionItems(resp.Output)
	if len(items) == 0 && compactBridgeValidCompactionItem(resp.Item) {
		items = compactBridgeCompactionItems([]json.RawMessage{resp.Item})
	}
	if len(items) == 0 {
		return nil, "missing item"
	}
	reply, err := marshalCompactBridgeReply(resp.ID, resp.CreatedAt, resp.Usage, kept, items)
	if err != nil {
		return nil, "encode"
	}
	return reply, ""
}

func collectCompactBridgeSSE(
	ctx context.Context,
	reader io.Reader,
	maxBytes int64,
	kept []json.RawMessage,
) ([]byte, string, error) {
	collector := newCompactBridgeSSECollector()
	buffer := make([]byte, compactBridgeReadChunk)
	total := int64(0)
	for {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		count, readErr := reader.Read(buffer)
		if count > 0 {
			total += int64(count)
			if maxBytes > 0 && total > maxBytes {
				return nil, "too large", nil
			}
			if err := collector.push(buffer[:count]); err != nil {
				if _, ok := err.(*gate.BufferLimitError); ok {
					return nil, "too large", nil
				}
				return nil, "invalid", nil
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if err := collector.finish(); err != nil {
					if _, ok := err.(*gate.BufferLimitError); ok {
						return nil, "too large", nil
					}
					return nil, "invalid", nil
				}
				body, reason := collector.reply(kept)
				return body, reason, nil
			}
			return nil, "", readErr
		}
	}
}

func compactBridgeReasonMessage(reason string) string {
	switch reason {
	case "too large":
		return "compaction bridge: upstream response exceeded limit"
	case "failed":
		return "compaction bridge: upstream stream failed"
	case "incomplete":
		return "compaction bridge: upstream response ended before terminal state"
	case "missing item":
		return "compaction bridge: upstream returned no sealed compaction item"
	default:
		return "compaction bridge: invalid upstream response"
	}
}

func (d Deps) compactBridgeFailure(
	plan *Plan,
	outcome *AttemptOutcome,
	category Category,
	status int,
	message string,
) *Failure {
	providerID := int64(0)
	providerName := ""
	endpointID := int64(0)
	attempt := 0
	endpointURL := ""
	if plan != nil {
		endpointURL = plan.URL
	}
	if outcome != nil {
		providerID = outcome.ProviderID
		providerName = outcome.ProviderName
		endpointID = outcome.EndpointID
		attempt = outcome.Attempt
	}
	return &Failure{
		Category:     category,
		StatusCode:   status,
		Message:      message,
		ProviderID:   providerID,
		ProviderName: providerName,
		EndpointID:   endpointID,
		EndpointURL:  endpointURL,
		Attempt:      attempt,
		NoReplay:     true,
	}
}

func (d Deps) completeCompactBridgeResponse(
	ctx context.Context,
	response *dial.Response,
	plan *Plan,
	outcome *AttemptOutcome,
) (*attemptResponse, *Failure) {
	limits := d.Limits.withDefaults()
	kept := plan.compactKept
	contentType := strings.ToLower(response.Header.Get("Content-Type"))
	if strings.Contains(contentType, "text/event-stream") {
		body, reason, err := collectCompactBridgeSSE(ctx, response.Body, limits.MaxResponseBytes, kept)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, d.compactBridgeFailure(plan, outcome, CategoryClientAbort, 499, "compaction bridge canceled")
			}
			return nil, d.compactBridgeFailure(plan, outcome, CategoryProviderError, http.StatusBadGateway,
				"compaction bridge: upstream stream read failed")
		}
		if reason != "" {
			return nil, d.compactBridgeFailure(plan, outcome, CategoryProviderError, http.StatusBadGateway,
				compactBridgeReasonMessage(reason))
		}
		header := response.Header.Clone()
		if header == nil {
			header = http.Header{}
		}
		header.Set("Content-Type", "application/json")
		header.Del("Content-Length")
		header.Del("Content-Encoding")
		header.Del("Transfer-Encoding")
		return &attemptResponse{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     header,
			Body:       body,
			Plan:       plan,
		}, nil
	}
	body, oversized, readErr := readAllBounded(
		response.Body, limits.MaxResponseBytes, responseBodyHint(response.Header, limits.MaxResponseBytes),
	)
	if readErr != nil {
		if ctx.Err() != nil || errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
			return nil, d.compactBridgeFailure(plan, outcome, CategoryClientAbort, 499, "compaction bridge canceled")
		}
		return nil, d.compactBridgeFailure(plan, outcome, CategoryProviderError, http.StatusBadGateway,
			"compaction bridge: upstream response read failed")
	}
	if oversized {
		return nil, d.compactBridgeFailure(plan, outcome, CategoryProviderError, http.StatusBadGateway,
			compactBridgeReasonMessage("too large"))
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, d.compactBridgeFailure(plan, outcome, CategoryProviderError, http.StatusBadGateway,
			compactBridgeReasonMessage("missing item"))
	}
	var reply []byte
	var parseCode string
	if trimmed[0] == '{' {
		reply, parseCode = parseCompactBridgeJSON(trimmed, kept)
	} else {
		collector := newCompactBridgeSSECollector()
		if err := collector.push(trimmed); err != nil {
			parseCode = "invalid"
		} else if err := collector.finish(); err != nil {
			parseCode = "invalid"
		} else {
			reply, parseCode = collector.reply(kept)
		}
	}
	if parseCode != "" {
		return nil, d.compactBridgeFailure(plan, outcome, CategoryProviderError, http.StatusBadGateway,
			compactBridgeReasonMessage(parseCode))
	}
	header := response.Header.Clone()
	if header == nil {
		header = http.Header{}
	}
	header.Set("Content-Type", "application/json")
	header.Del("Content-Length")
	header.Del("Content-Encoding")
	header.Del("Transfer-Encoding")
	return &attemptResponse{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     header,
		Body:       reply,
		Plan:       plan,
	}, nil
}
