package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"
)

// 本文件是会话活动轨迹（进行中路由、阶段、耗时与客户端线程标识摘要）的写读面。
//
// 活动按「身份 + 请求序号」各占一个短 TTL 键，索引只保存最近若干个序号：同会话并发时
// 每个请求写自己的键，彼此不覆盖；读侧按序号取最新版本，旧轮迟到的写入不会盖住新一轮。
// 这里不保存客户端元数据原文，只保存同用户/Key 域内的不可逆摘要。

const (
	SessionActivityStageRouting         = "routing"
	SessionActivityStageWaitingUpstream = "waiting_upstream"
	SessionActivityStageStreaming       = "streaming"
	SessionActivityStageCompleted       = "completed"
	SessionActivityStageError           = "error"

	SessionActivityCallNormal     = "normal"
	SessionActivityCallCompaction = "compaction"

	// maxSessionActivityVersions 是读侧每个身份取回的最近版本数（索引保留同样数量）。
	maxSessionActivityVersions = 8
	maxClientMetadataIDBytes   = 128
)

// SessionActivity 是会话列表可选的 activity 对象（同时是落 Redis 的 DTO）。
type SessionActivity struct {
	Stage        string `json:"stage"`
	CallKind     string `json:"callKind,omitempty"`
	StartedAt    int64  `json:"startedAt,omitempty"`
	UpdatedAt    int64  `json:"updatedAt,omitempty"`
	ProviderID   int64  `json:"providerId,omitempty"`
	ProviderName string `json:"providerName,omitempty"`
	Model        string `json:"model,omitempty"`

	ClientTransport     string `json:"clientTransport,omitempty"`
	UpstreamWSAttempted *bool  `json:"upstreamWsAttempted,omitempty"`
	UpstreamWSConnected *bool  `json:"upstreamWsConnected,omitempty"`
	UpstreamWSReused    *bool  `json:"upstreamWsReused,omitempty"`
	UpstreamWSConnectMS *int   `json:"upstreamWsConnectMs,omitempty"`
	DowngradedToHTTP    *bool  `json:"downgradedToHttp,omitempty"`
	DowngradeReason     string `json:"downgradeReason,omitempty"`

	Attempts int `json:"attempts,omitempty"`
	Retries  int `json:"retries,omitempty"`

	TTFTMS          int64    `json:"ttftMs,omitempty"`
	FirstByteMS     int64    `json:"firstByteMs,omitempty"`
	DurationMS      int64    `json:"durationMs,omitempty"`
	OutputTokens    int64    `json:"outputTokens,omitempty"`
	TokensPerSecond *float64 `json:"tokensPerSecond,omitempty"`
	RequestBytes    int64    `json:"requestBytes,omitempty"`
	ResponseBytes   int64    `json:"responseBytes,omitempty"`

	ThreadID           string `json:"threadId,omitempty"`
	ParentThreadID     string `json:"parentThreadId,omitempty"`
	ForkedFromThreadID string `json:"forkedFromThreadId,omitempty"`
	TurnID             string `json:"turnId,omitempty"`
}

// ClientMetadataDigests 是客户端标准 client_metadata 里白名单标识的安全摘要。
type ClientMetadataDigests struct {
	ThreadID           string
	ParentThreadID     string
	ForkedFromThreadID string
	TurnID             string
}

// DigestClientMetadata 只读取 client_metadata 的四个标准标识并转成不可逆摘要。
//
// 输入必须是对象且字段必须是长度受限的字符串；缺失、类型不符、空串、超长或带控制字符一律
// 丢弃，不猜测、不保留整段 metadata 或原文。摘要绑定用户与 Key，避免跨租户关联。
func DigestClientMetadata(raw any, userID, keyID int64) ClientMetadataDigests {
	metadata, ok := raw.(map[string]any)
	if !ok || len(metadata) == 0 || (userID <= 0 && keyID <= 0) {
		return ClientMetadataDigests{}
	}
	thread := clientMetadataID(metadata, "thread_id")
	parent := clientMetadataID(metadata, "parent_thread_id")
	forked := clientMetadataID(metadata, "forked_from_thread_id")
	turn := clientMetadataID(metadata, "turn_id")

	out := ClientMetadataDigests{}
	if thread != "" {
		out.ThreadID = digestClientMetadataValue("thread", userID, keyID, thread)
	}
	if parent != "" && parent != thread {
		out.ParentThreadID = digestClientMetadataValue("thread", userID, keyID, parent)
	}
	if forked != "" && forked != thread {
		out.ForkedFromThreadID = digestClientMetadataValue("thread", userID, keyID, forked)
	}
	if turn != "" {
		out.TurnID = digestClientMetadataValue("turn", userID, keyID, turn)
	}
	return out
}

func clientMetadataID(metadata map[string]any, name string) string {
	value, ok := metadata[name].(string)
	if !ok || value == "" || len(value) > maxClientMetadataIDBytes || !utf8.ValidString(value) {
		return ""
	}
	if strings.TrimSpace(value) != value {
		return ""
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	return value
}

func digestClientMetadataValue(domain string, userID, keyID int64, value string) string {
	payload := "session-metadata:v1\x00" + domain + "\x00" +
		strconv.FormatInt(userID, 10) + "\x00" + strconv.FormatInt(keyID, 10) + "\x00" + value
	sum := sha256.Sum256([]byte(payload))
	prefix := "th1_"
	if domain == "turn" {
		prefix = "tn1_"
	}
	return prefix + hex.EncodeToString(sum[:16])
}

func sessionActivityIndexKey(identity string) string {
	return "session:" + identity + ":activity:index"
}

func sessionActivityKey(identity, version string) string {
	return "session:" + identity + ":activity:" + version
}

func normalizeActivitySequence(sequence int) int {
	if sequence <= 0 {
		return 1
	}
	return sequence
}

// queueSessionActivity 把一次活动快照追加进调用方已有的 pipeline（不增加往返）。
func queueSessionActivity(
	ctx context.Context, pipe redis.Pipeliner, identity string, sequence int,
	activity *SessionActivity, ttl time.Duration,
) error {
	if activity == nil || identity == "" {
		return nil
	}
	payload, err := json.Marshal(activity)
	if err != nil {
		return err
	}
	normalized := normalizeActivitySequence(sequence)
	version := strconv.Itoa(normalized)
	index := sessionActivityIndexKey(identity)
	pipe.Set(ctx, sessionActivityKey(identity, version), payload, ttl)
	pipe.ZAdd(ctx, index, redis.Z{Score: float64(normalized), Member: version})
	pipe.ZRemRangeByRank(ctx, index, 0, -int64(maxSessionActivityVersions+1))
	pipe.Expire(ctx, index, ttl)
	return nil
}

// RecordSessionActivity 写一次活动快照并刷新其 TTL。
func (b *Binder) RecordSessionActivity(
	ctx context.Context, identity string, sequence int, activity SessionActivity,
) error {
	if !b.Ready() || identity == "" {
		return nil
	}
	raw := b.client.rc.Raw()
	pipe := raw.Pipeline()
	if err := queueSessionActivity(ctx, pipe, identity, sequence, &activity, b.sessionTTL()); err != nil {
		return err
	}
	_, err := pipe.Exec(ctx)
	return err
}

// ObservedSessionActivities 批量读各身份的最新活动（每身份取序号最大的有效版本）。
func (b *Binder) ObservedSessionActivities(
	ctx context.Context, identities []string,
) (map[string]SessionActivity, error) {
	activities := make(map[string]SessionActivity, len(identities))
	if len(identities) == 0 {
		return activities, nil
	}
	if !b.Ready() {
		return nil, ErrNilClient
	}
	raw := b.client.rc.Raw()

	indexPipe := raw.Pipeline()
	indexCmds := make([]*redis.StringSliceCmd, len(identities))
	for index, identity := range identities {
		indexCmds[index] = indexPipe.ZRevRange(
			ctx, sessionActivityIndexKey(identity), 0, int64(maxSessionActivityVersions-1),
		)
	}
	if _, err := indexPipe.Exec(ctx); err != nil && err != redis.Nil {
		return nil, err
	}

	type lookup struct {
		identity string
		command  *redis.SliceCmd
	}
	lookups := make([]lookup, 0, len(identities))
	readPipe := raw.Pipeline()
	for index, identity := range identities {
		members, err := indexCmds[index].Result()
		if err != nil || len(members) == 0 {
			continue
		}
		keys := make([]string, 0, len(members))
		for _, member := range members {
			if member != "" {
				keys = append(keys, sessionActivityKey(identity, member))
			}
		}
		if len(keys) == 0 {
			continue
		}
		lookups = append(lookups, lookup{identity: identity, command: readPipe.MGet(ctx, keys...)})
	}
	if len(lookups) == 0 {
		return activities, nil
	}
	if _, err := readPipe.Exec(ctx); err != nil && err != redis.Nil {
		return nil, err
	}

	for _, item := range lookups {
		values, err := item.command.Result()
		if err != nil {
			continue
		}
		for _, value := range values {
			text, ok := value.(string)
			if !ok || text == "" {
				continue
			}
			var activity SessionActivity
			if json.Unmarshal([]byte(text), &activity) != nil || activity.Stage == "" {
				continue
			}
			activities[item.identity] = activity
			break
		}
	}
	return activities, nil
}
