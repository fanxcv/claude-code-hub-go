package dial

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// CodexTurnStateHeader 是 ChatGPT Codex 后端为同一轮工具调用分配的路由状态头。
// 只有真实上游响应里的值才可记录，客户端原始头不得跨账号透传。
const CodexTurnStateHeader = "x-codex-turn-state"

const (
	turnStateTTL           = 10 * time.Minute
	turnStateMaxEntries    = 2048
	maxCodexTurnStateBytes = 256
	maxTurnIdentifierBytes = 128
)

// TurnStateInput 是构造轮次状态隔离键所需的全部事实。
// Credential/AccountHeaders 只用于摘要，不保存原值。
type TurnStateInput struct {
	UserID         int64
	KeyID          int64
	ProviderID     int64
	Credential     string
	AccountHeaders map[string]string
	Target         string
	Thread         string
	Turn           string
}

// TurnStateBinding 是一个不透明隔离键：只含摘要，不含用户、Key、线程或轮次原文。
type TurnStateBinding struct {
	key string
}

// SameBinding 报告两个隔离键是否代表同一组隔离事实；nil 或空键不匹配任何键。
func (b *TurnStateBinding) SameBinding(other *TurnStateBinding) bool {
	if b == nil || other == nil || b.key == "" {
		return false
	}
	return b.key == other.key
}

// NewTurnStateBinding 构造轮次状态隔离键；任一隔离事实缺失或不合法时返回 nil（无操作）。
func NewTurnStateBinding(in TurnStateInput) *TurnStateBinding {
	if in.UserID <= 0 || in.KeyID <= 0 || in.ProviderID <= 0 {
		return nil
	}
	if !validTurnIdentifier(in.Thread) || !validTurnIdentifier(in.Turn) {
		return nil
	}
	if strings.TrimSpace(in.Target) == "" || (in.Credential == "" && len(in.AccountHeaders) == 0) {
		return nil
	}
	digest := sha256.New()
	writeTurnStateField(digest, "cch-codex-turn-state:v1")
	writeTurnStateField(digest, strconv.FormatInt(in.UserID, 10))
	writeTurnStateField(digest, strconv.FormatInt(in.KeyID, 10))
	writeTurnStateField(digest, strconv.FormatInt(in.ProviderID, 10))
	writeTurnStateField(digest, in.Credential)
	writeTurnStateField(digest, in.Target)

	byLower := make(map[string]string, len(in.AccountHeaders))
	for name, value := range in.AccountHeaders {
		byLower[strings.ToLower(strings.TrimSpace(name))] = value
	}
	names := make([]string, 0, len(byLower))
	for name := range byLower {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		writeTurnStateField(digest, name)
		writeTurnStateField(digest, byLower[name])
	}
	writeTurnStateField(digest, in.Thread)
	writeTurnStateField(digest, in.Turn)
	return &TurnStateBinding{key: hex.EncodeToString(digest.Sum(nil))}
}

func writeTurnStateField(digest hash.Hash, value string) {
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(value)))
	_, _ = digest.Write(length[:])
	_, _ = digest.Write([]byte(value))
}

func validTurnIdentifier(value string) bool {
	if value == "" || len(value) > maxTurnIdentifierBytes || !utf8.ValidString(value) {
		return false
	}
	if strings.TrimSpace(value) != value {
		return false
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func validTurnStateValue(value string) bool {
	if value == "" || len(value) > maxCodexTurnStateBytes || !utf8.ValidString(value) {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-', c == '_', c == '.', c == '~', c == '+', c == '/', c == '=', c == ':':
		default:
			return false
		}
	}
	return true
}

type turnStateEntry struct {
	state string
	at    time.Time
}

type turnStateStore struct {
	mu      sync.Mutex
	entries map[string]turnStateEntry
	now     func() time.Time
	stored  uint64
	used    uint64
	invalid uint64
}

var codexTurnStates = &turnStateStore{
	entries: make(map[string]turnStateEntry),
	now:     time.Now,
}

// TurnStateDiagnostics 是脱敏后的轮次状态诊断：只有有无与计数，不含任何标识、头或状态原值。
type TurnStateDiagnostics struct {
	Entries int
	Stored  uint64
	Used    uint64
	Invalid uint64
}

// TurnStateStats 返回当前轮次状态存储的脱敏诊断快照。
func TurnStateStats() TurnStateDiagnostics {
	store := codexTurnStates
	now := store.now()
	store.mu.Lock()
	defer store.mu.Unlock()
	entries := 0
	for _, entry := range store.entries {
		if now.Sub(entry.at) <= turnStateTTL {
			entries++
		}
	}
	return TurnStateDiagnostics{
		Entries: entries,
		Stored:  store.stored,
		Used:    store.used,
		Invalid: store.invalid,
	}
}

// LookupTurnState 返回该隔离键当前有效且可信的上游轮次状态。
func LookupTurnState(binding *TurnStateBinding) (string, bool) {
	if binding == nil || binding.key == "" {
		return "", false
	}
	store := codexTurnStates
	now := store.now()
	store.mu.Lock()
	defer store.mu.Unlock()
	entry, ok := store.entries[binding.key]
	if !ok {
		return "", false
	}
	if now.Sub(entry.at) > turnStateTTL {
		delete(store.entries, binding.key)
		return "", false
	}
	entry.at = now
	store.entries[binding.key] = entry
	store.used++
	return entry.state, true
}

// RecordTurnState 从真实 Codex 上游成功响应头记录该隔离键对应的轮次状态。
// 状态缺失、格式不合法、非成功响应或超长均无操作。
func RecordTurnState(binding *TurnStateBinding, response *http.Response) {
	if binding == nil || binding.key == "" || response == nil {
		return
	}
	if response.StatusCode != http.StatusSwitchingProtocols &&
		(response.StatusCode < 200 || response.StatusCode >= 300) {
		return
	}
	value, present, valid := turnStateFromHeader(response.Header)
	if !present {
		return
	}
	store := codexTurnStates
	if !valid {
		store.mu.Lock()
		store.invalid++
		store.mu.Unlock()
		return
	}
	now := store.now()
	store.mu.Lock()
	defer store.mu.Unlock()
	for key, entry := range store.entries {
		if now.Sub(entry.at) > turnStateTTL {
			delete(store.entries, key)
		}
	}
	if _, exists := store.entries[binding.key]; !exists && len(store.entries) >= turnStateMaxEntries {
		oldestKey := ""
		var oldest time.Time
		for key, entry := range store.entries {
			if oldestKey == "" || entry.at.Before(oldest) {
				oldestKey, oldest = key, entry.at
			}
		}
		if oldestKey != "" {
			delete(store.entries, oldestKey)
		}
	}
	store.entries[binding.key] = turnStateEntry{state: value, at: now}
	store.stored++
}

func turnStateFromHeader(header http.Header) (value string, present, valid bool) {
	values := make([]string, 0, 1)
	for name, entries := range header {
		if strings.EqualFold(name, CodexTurnStateHeader) {
			values = append(values, entries...)
		}
	}
	if len(values) == 0 {
		return "", false, false
	}
	if len(values) != 1 {
		return "", true, false
	}
	return values[0], true, validTurnStateValue(values[0])
}
