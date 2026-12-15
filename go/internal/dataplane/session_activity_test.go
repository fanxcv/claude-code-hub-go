package dataplane

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/gate"
	"github.com/fanxcv/claude-code-hub-go/go/internal/guard"
	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/ratelimit"
	"github.com/fanxcv/claude-code-hub-go/go/internal/route"
	"github.com/fanxcv/claude-code-hub-go/go/internal/session"
	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

// 本文件用生产路径钉住活动轨迹：真实 Handler → 真实 sessionTelemetry → 真实 session.Binder
// → 进程内 RESP 应答器 → 真实读面 ObservedSessionActivities。上游、Redis 是进程内替身。

type activityStore struct {
	mu      sync.Mutex
	strings map[string]string
	hashes  map[string]map[string]string
	zsets   map[string]map[string]float64
	expires map[string]int64
}

func newActivityStore() *activityStore {
	return &activityStore{
		strings: map[string]string{},
		hashes:  map[string]map[string]string{},
		zsets:   map[string]map[string]float64{},
		expires: map[string]int64{},
	}
}

func (s *activityStore) existsLocked(key string) bool {
	if _, ok := s.strings[key]; ok {
		return true
	}
	if _, ok := s.hashes[key]; ok {
		return true
	}
	_, ok := s.zsets[key]
	return ok
}

func (s *activityStore) deleteLocked(key string) bool {
	if !s.existsLocked(key) {
		return false
	}
	delete(s.strings, key)
	delete(s.hashes, key)
	delete(s.zsets, key)
	delete(s.expires, key)
	return true
}

// allValues 返回存储里所有字符串值，用于断言原文没有落盘。
func (s *activityStore) allValues() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	values := make([]string, 0, len(s.strings)+len(s.hashes))
	for _, value := range s.strings {
		values = append(values, value)
	}
	for _, hash := range s.hashes {
		for field, value := range hash {
			values = append(values, field, value)
		}
	}
	return values
}

type activityRedisServer struct {
	listener net.Listener
	store    *activityStore
}

func newActivityRedisServer(t *testing.T) *activityRedisServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听本地端口失败: %v", err)
	}
	server := &activityRedisServer{listener: listener, store: newActivityStore()}
	t.Cleanup(func() { _ = listener.Close() })
	go server.accept()
	return server
}

func (s *activityRedisServer) options() *redis.Options {
	return &redis.Options{
		Addr: s.listener.Addr().String(), Protocol: 2, DisableIdentity: true,
		MaxRetries: 0, DialTimeout: 2 * time.Second, ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second,
	}
}

func (s *activityRedisServer) accept() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		go s.serve(conn)
	}
}

func (s *activityRedisServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	for {
		args, err := readActivityRESP(reader)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		reply := s.handle(args)
		if _, err := conn.Write([]byte(reply)); err != nil {
			return
		}
	}
}

func (s *activityRedisServer) handle(args []string) string {
	command := strings.ToUpper(args[0])
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	switch command {
	case "HELLO":
		return "-ERR unknown command 'hello'\r\n"
	case "CLIENT", "SELECT", "PERSIST":
		return "+OK\r\n"
	case "PING":
		return "+PONG\r\n"
	case "SET":
		if len(args) < 3 {
			return "-ERR wrong number of arguments\r\n"
		}
		key, value := args[1], args[2]
		s.store.strings[key] = value
		if len(args) >= 5 {
			if seconds, err := strconv.ParseInt(args[4], 10, 64); err == nil {
				s.store.expires[key] = seconds
			}
		}
		return "+OK\r\n"
	case "GET":
		if value, ok := s.store.strings[args[1]]; ok {
			return activityBulk(value)
		}
		return "$-1\r\n"
	case "MGET":
		var builder strings.Builder
		fmt.Fprintf(&builder, "*%d\r\n", len(args)-1)
		for _, key := range args[1:] {
			if value, ok := s.store.strings[key]; ok {
				builder.WriteString(activityBulk(value))
			} else {
				builder.WriteString("$-1\r\n")
			}
		}
		return builder.String()
	case "DEL":
		removed := 0
		for _, key := range args[1:] {
			if s.store.deleteLocked(key) {
				removed++
			}
		}
		return fmt.Sprintf(":%d\r\n", removed)
	case "EXISTS":
		count := 0
		for _, key := range args[1:] {
			if s.store.existsLocked(key) {
				count++
			}
		}
		return fmt.Sprintf(":%d\r\n", count)
	case "TYPE":
		switch {
		case s.store.strings[args[1]] != "":
			return "+string\r\n"
		case s.store.hashes[args[1]] != nil:
			return "+hash\r\n"
		case s.store.zsets[args[1]] != nil:
			return "+zset\r\n"
		default:
			return "+none\r\n"
		}
	case "EXPIRE":
		if seconds, err := strconv.ParseInt(args[2], 10, 64); err == nil {
			s.store.expires[args[1]] = seconds
		}
		if s.store.existsLocked(args[1]) {
			return ":1\r\n"
		}
		return ":0\r\n"
	case "INCR", "DECR":
		value, _ := strconv.ParseInt(s.store.strings[args[1]], 10, 64)
		if command == "INCR" {
			value++
		} else {
			value--
		}
		s.store.strings[args[1]] = strconv.FormatInt(value, 10)
		return fmt.Sprintf(":%d\r\n", value)
	case "HSET":
		if len(args) < 4 || len(args)%2 != 0 {
			return "-ERR wrong number of arguments\r\n"
		}
		hash := s.store.hashes[args[1]]
		if hash == nil {
			hash = map[string]string{}
			s.store.hashes[args[1]] = hash
		}
		added := 0
		for index := 2; index < len(args); index += 2 {
			if _, exists := hash[args[index]]; !exists {
				added++
			}
			hash[args[index]] = args[index+1]
		}
		return fmt.Sprintf(":%d\r\n", added)
	case "HGET":
		if hash := s.store.hashes[args[1]]; hash != nil {
			if value, ok := hash[args[2]]; ok {
				return activityBulk(value)
			}
		}
		return "$-1\r\n"
	case "ZADD":
		zset := s.store.zsets[args[1]]
		if zset == nil {
			zset = map[string]float64{}
			s.store.zsets[args[1]] = zset
		}
		added := 0
		for index := 2; index+1 < len(args); index += 2 {
			score, _ := strconv.ParseFloat(args[index], 64)
			member := args[index+1]
			if _, exists := zset[member]; !exists {
				added++
			}
			zset[member] = score
		}
		return fmt.Sprintf(":%d\r\n", added)
	case "ZREM":
		zset := s.store.zsets[args[1]]
		removed := 0
		for _, member := range args[2:] {
			if _, ok := zset[member]; ok {
				delete(zset, member)
				removed++
			}
		}
		return fmt.Sprintf(":%d\r\n", removed)
	case "ZREVRANGE":
		members, _ := s.zsetMembers(args, true)
		if _, err := strconv.Atoi(args[2]); err != nil {
			return "*0\r\n"
		}
		start, _ := strconv.Atoi(args[2])
		stop, _ := strconv.Atoi(args[3])
		window := activitySlice(members, start, stop)
		return activityArray(window)
	case "ZREMRANGEBYRANK":
		zset := s.store.zsets[args[1]]
		members, _ := s.zsetMembers(args, false)
		start, _ := strconv.Atoi(args[2])
		stop, _ := strconv.Atoi(args[3])
		remove := activitySlice(members, start, stop)
		for _, member := range remove {
			delete(zset, member)
		}
		return fmt.Sprintf(":%d\r\n", len(remove))
	case "ZSCORE":
		if zset := s.store.zsets[args[1]]; zset != nil {
			if score, ok := zset[args[2]]; ok {
				return activityBulk(strconv.FormatFloat(score, 'f', -1, 64))
			}
		}
		return "$-1\r\n"
	default:
		return "+OK\r\n"
	}
}

func (s *activityRedisServer) zsetMembers(args []string, reverse bool) ([]string, error) {
	zset := s.store.zsets[args[1]]
	members := make([]string, 0, len(zset))
	for member := range zset {
		members = append(members, member)
	}
	sort.Slice(members, func(i, j int) bool {
		left, right := zset[members[i]], zset[members[j]]
		if left != right {
			if reverse {
				return left > right
			}
			return left < right
		}
		if reverse {
			return members[i] > members[j]
		}
		return members[i] < members[j]
	})
	return members, nil
}

func activitySlice(items []string, start, stop int) []string {
	length := len(items)
	if start < 0 {
		start += length
	}
	if stop < 0 {
		stop += length
	}
	if start < 0 {
		start = 0
	}
	if stop >= length {
		stop = length - 1
	}
	if start > stop || start >= length || stop < 0 {
		return nil
	}
	out := make([]string, 0, stop-start+1)
	for index := start; index <= stop; index++ {
		out = append(out, items[index])
	}
	return out
}

func activityBulk(value string) string {
	return fmt.Sprintf("$%d\r\n%s\r\n", len(value), value)
}

func activityArray(values []string) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "*%d\r\n", len(values))
	for _, value := range values {
		builder.WriteString(activityBulk(value))
	}
	return builder.String()
}

func readActivityRESP(reader *bufio.Reader) ([]string, error) {
	header, err := reader.ReadString('\n')
	if err != nil {
		return nil, err
	}
	header = strings.TrimRight(header, "\r\n")
	if !strings.HasPrefix(header, "*") {
		return nil, fmt.Errorf("非数组命令: %q", header)
	}
	count, err := strconv.Atoi(header[1:])
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, count)
	for index := 0; index < count; index++ {
		lengthLine, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		lengthLine = strings.TrimRight(lengthLine, "\r\n")
		if !strings.HasPrefix(lengthLine, "$") {
			return nil, fmt.Errorf("非批量字符串: %q", lengthLine)
		}
		length, err := strconv.Atoi(lengthLine[1:])
		if err != nil {
			return nil, err
		}
		payload := make([]byte, length+2)
		if _, err := io.ReadFull(reader, payload); err != nil {
			return nil, err
		}
		args = append(args, string(payload[:length]))
	}
	return args, nil
}

type activityTestSettings struct{}

func (activityTestSettings) FindSystemSettings(context.Context) (*store.SystemSettings, error) {
	return &store.SystemSettings{EnableHighConcurrencyMode: true}, nil
}

func newActivityTestHandler(
	t *testing.T, upstreamURL string, telemetry SessionTelemetry, sessionID string, sequence int,
) *Handler {
	t.Helper()
	return newActivityTestHandlerWithCandidates(t, fakeCandidates{url: upstreamURL}, telemetry, sessionID, sequence)
}

func newActivityTestHandlerWithCandidates(
	t *testing.T, candidates CandidateSource, telemetry SessionTelemetry, sessionID string, sequence int,
) *Handler {
	t.Helper()
	dialClient, err := dial.New(dial.Options{})
	if err != nil {
		t.Fatalf("拨号器构造失败: %v", err)
	}
	auth := fakeAuth{
		user: guard.User{ID: 11, Name: "活动用户", IsEnabled: true},
		key:  guard.Key{ID: 22, Name: "活动密钥", UserID: 11},
	}
	handler, err := New(Options{
		Logger: logx.New(nil),
		Base: guard.Deps{
			Auth:           auth,
			Users:          auth,
			Settings:       activityTestSettings{},
			Sensitive:      fakeEmptySource{},
			Filters:        fakeEmptySource{},
			Provider:       fakeProvider{selection: pctx.ProviderSelection{ProviderID: 7, Name: "假供应商", Type: "claude"}},
			MessageContext: &fakeMessageWriter{},
			Sessions: &fakeBinder{result: guard.SessionResult{
				SessionID: sessionID, Sequence: sequence,
			}},
		},
		Candidates: candidates,
		Settlers: func(*RequestState) Settler {
			return &fakeSettler{}
		},
		Forward:   forward.Deps{Dial: dialClient},
		Stream:    forward.StreamOptions{Budget: gate.DefaultBudget()},
		Telemetry: telemetry,
	})
	if err != nil {
		t.Fatalf("数据面构造失败: %v", err)
	}
	return handler
}

func newActivityTelemetry(t *testing.T) (*session.Binder, *sessionTelemetry, *activityRedisServer) {
	t.Helper()
	server := newActivityRedisServer(t)
	rdb := redis.NewClient(server.options())
	t.Cleanup(func() { _ = rdb.Close() })
	registry, err := ratelimit.Embedded()
	if err != nil {
		t.Fatalf("装载脚本注册表失败: %v", err)
	}
	client, err := ratelimit.New(rdb, registry)
	if err != nil {
		t.Fatalf("组装脚本调用层失败: %v", err)
	}
	binder := session.NewBinder(client)
	return binder, newSessionTelemetry(binder, session.SessionArtifactOptions{}, logx.New(nil)), server
}

func waitForActivityStage(
	t *testing.T, binder *session.Binder, identity, stage string, timeout time.Duration,
) session.SessionActivity {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		activities, err := binder.ObservedSessionActivities(context.Background(), []string{identity})
		if err == nil {
			if activity, ok := activities[identity]; ok && activity.Stage == stage {
				return activity
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待活动阶段 %q 超时（最后错误 %v，最后活动 %+v）", stage, err, activities[identity])
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSessionActivityRouteToReadSide(t *testing.T) {
	const sessionID = "sess_activity_route"
	identity := session.PublicSessionIdentity(sessionID, 22)
	binder, telemetry, redisServer := newActivityTelemetry(t)

	upstreamEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	releaseTail := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(upstreamEntered)
		<-releaseFirst
		time.Sleep(10 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"claude-sonnet-4-5\",\"usage\":{\"input_tokens\":7,\"output_tokens\":1}}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"答\"}}\n\n")
		flusher.Flush()
		<-releaseTail
		time.Sleep(15 * time.Millisecond)
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	handler := newActivityTestHandler(t, upstream.URL, telemetry, sessionID, 2)
	server := httptest.NewServer(handler)
	defer server.Close()

	body := `{"model":"claude-sonnet-4-5","stream":true,` +
		`"client_metadata":{"thread_id":"thread-child-001","parent_thread_id":"thread-parent-001",` +
		`"forked_from_thread_id":"thread-fork-001","turn_id":"turn-001","private_note":"do-not-keep"},` +
		`"messages":[{"role":"user","content":"private prompt"}]}`
	request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("x-api-key", "fake-client-key")

	responseCh := make(chan error, 1)
	go func() {
		response, requestErr := server.Client().Do(request)
		if requestErr != nil {
			responseCh <- requestErr
			return
		}
		_, _ = io.ReadAll(response.Body)
		_ = response.Body.Close()
		responseCh <- nil
	}()

	select {
	case <-upstreamEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("请求未到达上游")
	}
	waiting := waitForActivityStage(t, binder, identity, session.SessionActivityStageWaitingUpstream, 3*time.Second)
	if waiting.ProviderID != 7 || waiting.ProviderName != "假供应商" {
		t.Fatalf("等待上游阶段应记录选中供应商，收到 %+v", waiting)
	}
	if waiting.RequestBytes != int64(len(body)) {
		t.Fatalf("等待上游阶段应记录入口请求正文字节数 %d，收到 %+v", len(body), waiting)
	}
	if waiting.CallKind != session.SessionActivityCallNormal || waiting.ClientTransport != "http" {
		t.Fatalf("活动应标明普通调用与 HTTP 传输，收到 %+v", waiting)
	}
	if waiting.ThreadID == "" || waiting.ParentThreadID == "" || waiting.ForkedFromThreadID == "" || waiting.TurnID == "" {
		t.Fatalf("带 client_metadata 的请求应得到安全摘要标识，收到 %+v", waiting)
	}
	for _, raw := range []string{"thread-child-001", "thread-parent-001", "thread-fork-001", "turn-001"} {
		if waiting.ThreadID == raw || waiting.ParentThreadID == raw || waiting.ForkedFromThreadID == raw || waiting.TurnID == raw {
			t.Fatalf("活动不得保留原始线程标识 %q: %+v", raw, waiting)
		}
	}
	if waiting.ThreadID == waiting.ParentThreadID || waiting.ParentThreadID == waiting.ForkedFromThreadID {
		t.Fatalf("不同线程标识必须得到不同摘要，收到 %+v", waiting)
	}
	encoded, err := json.Marshal(waiting)
	if err != nil {
		t.Fatalf("序列化活动失败: %v", err)
	}
	if strings.Contains(string(encoded), "do-not-keep") || strings.Contains(string(encoded), "private prompt") {
		t.Fatalf("活动不得含私有元数据或提示原文: %s", encoded)
	}

	close(releaseFirst)
	streaming := waitForActivityStage(t, binder, identity, session.SessionActivityStageStreaming, 3*time.Second)
	if streaming.ProviderID != 7 {
		t.Fatalf("出流阶段应保留实际供应商，收到 %+v", streaming)
	}
	if streaming.FirstByteMS <= 0 || streaming.TTFTMS <= 0 {
		t.Fatalf("出流阶段应已记录首字节/首内容延迟，收到 %+v", streaming)
	}

	close(releaseTail)
	if requestErr := <-responseCh; requestErr != nil {
		t.Fatalf("请求失败: %v", requestErr)
	}
	finished := waitForActivityStage(t, binder, identity, session.SessionActivityStageCompleted, 3*time.Second)
	if finished.ProviderID != 7 || finished.Attempts != 1 || finished.Retries != 0 {
		t.Fatalf("完成态应记录实际供应商与尝试次数，收到 %+v", finished)
	}
	if finished.DurationMS <= 0 || finished.FirstByteMS <= 0 || finished.TTFTMS <= 0 {
		t.Fatalf("完成态应记录实测耗时与首字节/首内容延迟，收到 %+v", finished)
	}
	if finished.OutputTokens <= 0 || finished.TokensPerSecond == nil || *finished.TokensPerSecond <= 0 {
		t.Fatalf("完成态应在可取用时记录输出 token 与速率，收到 %+v", finished)
	}
	if finished.ResponseBytes <= 0 {
		t.Fatalf("完成态应记录响应字节数，收到 %+v", finished)
	}
	if finished.RequestBytes != int64(len(body)) {
		t.Fatalf("完成态应记录入口请求正文字节数 %d，收到 %+v", len(body), finished)
	}
	if finished.ThreadID != waiting.ThreadID || finished.ParentThreadID != waiting.ParentThreadID ||
		finished.ForkedFromThreadID != waiting.ForkedFromThreadID || finished.TurnID != waiting.TurnID {
		t.Fatalf("完成态应保留同一请求的关联摘要: %+v", finished)
	}
	for _, value := range redisServer.store.allValues() {
		for _, raw := range []string{"thread-child-001", "thread-parent-001", "thread-fork-001", "turn-001", "do-not-keep", "private prompt"} {
			if strings.Contains(value, raw) {
				t.Fatalf("Redis 中不得出现原文 %q，收到 %q", raw, value)
			}
		}
	}
}

func TestSessionActivityWithoutMetadataStaysCompatible(t *testing.T) {
	const sessionID = "sess_activity_plain"
	identity := session.PublicSessionIdentity(sessionID, 22)
	binder, telemetry, _ := newActivityTelemetry(t)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(5 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"msg_2","type":"message","model":"claude-sonnet-4-5","content":[],"usage":{"input_tokens":3,"output_tokens":5}}`)
	}))
	defer upstream.Close()

	handler := newActivityTestHandler(t, upstream.URL, telemetry, sessionID, 1)
	recorder := httptest.NewRecorder()
	body := `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("x-api-key", "fake-client-key")
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("无 metadata 请求应为 200，收到 %d（%s）", recorder.Code, recorder.Body.String())
	}

	activity := waitForActivityStage(t, binder, identity, session.SessionActivityStageCompleted, time.Second)
	if activity.ThreadID != "" || activity.ParentThreadID != "" || activity.ForkedFromThreadID != "" || activity.TurnID != "" {
		t.Fatalf("没有 client_metadata 时不得猜测或生成关联标识: %+v", activity)
	}
	if activity.CallKind != session.SessionActivityCallNormal || activity.ProviderID != 7 {
		t.Fatalf("无 metadata 的普通调用仍应记录调用类别与实际供应商: %+v", activity)
	}
	if activity.DurationMS <= 0 || activity.ResponseBytes <= 0 {
		t.Fatalf("完成态应记录真实耗时与响应字节: %+v", activity)
	}
	if activity.RequestBytes != int64(len(body)) {
		t.Fatalf("完成态应记录入口请求正文字节数 %d，收到 %+v", len(body), activity)
	}
	encoded, err := json.Marshal(activity)
	if err != nil {
		t.Fatalf("序列化活动失败: %v", err)
	}
	for _, field := range []string{`"threadId"`, `"parentThreadId"`, `"forkedFromThreadId"`, `"turnId"`, `"firstByteMs"`, `"ttftMs"`, `"tokensPerSecond"`} {
		if strings.Contains(string(encoded), field) {
			t.Fatalf("无数据时不得写出假 0 或空关联字段 %s: %s", field, encoded)
		}
	}
}

func TestSessionActivityCompactionCallKind(t *testing.T) {
	if got := activityCallKind("/v1/responses/compact", nil); got != session.SessionActivityCallCompaction {
		t.Fatalf("compact 路径应为压缩调用，收到 %q", got)
	}
	body := map[string]any{"input": []any{
		map[string]any{"type": "message"},
		map[string]any{"type": "compaction_trigger"},
	}}
	if got := activityCallKind("/v1/responses", body); got != session.SessionActivityCallCompaction {
		t.Fatalf("带 compaction_trigger 的请求应为压缩调用，收到 %q", got)
	}
	if got := activityCallKind("/v1/responses", map[string]any{"input": []any{}}); got != session.SessionActivityCallNormal {
		t.Fatalf("普通请求应为 normal，收到 %q", got)
	}
}

// failoverActivityCandidates 首选失败渠道，故障切换后给备选渠道。
type failoverActivityCandidates struct {
	first  forward.Candidate
	second forward.Candidate
}

func (c failoverActivityCandidates) Candidate(
	context.Context, pctx.ProviderSelection, SelectionFacts,
) (*forward.Candidate, route.Result, error) {
	first := c.first
	return &first, route.Result{}, nil
}

func (c failoverActivityCandidates) Failover(
	context.Context, SelectionFacts,
) (*forward.Candidate, route.Result, error) {
	second := c.second
	return &second, route.Result{}, nil
}

func TestSessionActivityRecordsWinnerAndRetries(t *testing.T) {
	const sessionID = "sess_activity_retry"
	identity := session.PublicSessionIdentity(sessionID, 22)
	binder, telemetry, _ := newActivityTelemetry(t)

	failed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"type":"api_error","message":"upstream failed"}}`)
	}))
	defer failed.Close()
	succeeded := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"msg_3","type":"message","model":"claude-sonnet-4-5","content":[],"usage":{"input_tokens":3,"output_tokens":5}}`)
	}))
	defer succeeded.Close()

	candidates := failoverActivityCandidates{
		first: forward.Candidate{
			Provider: forward.Provider{ID: 7, Name: "首选供应商", Type: convert.ProviderClaude, URL: failed.URL, Key: "k"},
		},
		second: forward.Candidate{
			Provider: forward.Provider{ID: 8, Name: "备选供应商", Type: convert.ProviderClaude, URL: succeeded.URL, Key: "k"},
		},
	}
	handler := newActivityTestHandlerWithCandidates(t, candidates, telemetry, sessionID, 1)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
		`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("x-api-key", "fake-client-key")
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("故障切换后应返回 200，收到 %d（%s）", recorder.Code, recorder.Body.String())
	}
	activity := waitForActivityStage(t, binder, identity, session.SessionActivityStageCompleted, time.Second)
	if activity.ProviderID != 8 || activity.ProviderName != "备选供应商" {
		t.Fatalf("活动应记录实际作答的 winner provider，收到 %+v", activity)
	}
	if activity.Attempts < 2 || activity.Retries != activity.Attempts-1 {
		t.Fatalf("活动应记录重试/切换尝试次数，收到 %+v", activity)
	}
}

func TestSessionActivityIgnoresStaleOlderRequest(t *testing.T) {
	binder, _, _ := newActivityTelemetry(t)
	ctx := context.Background()
	identity := "sess_activity_concurrent"
	if err := binder.RecordSessionActivity(ctx, identity, 2, session.SessionActivity{
		Stage: session.SessionActivityStageStreaming, ProviderID: 8,
	}); err != nil {
		t.Fatalf("写新请求活动失败: %v", err)
	}
	if err := binder.RecordSessionActivity(ctx, identity, 1, session.SessionActivity{
		Stage: session.SessionActivityStageCompleted, ProviderID: 7,
	}); err != nil {
		t.Fatalf("写旧请求活动失败: %v", err)
	}
	activities, err := binder.ObservedSessionActivities(ctx, []string{identity})
	if err != nil {
		t.Fatalf("读活动失败: %v", err)
	}
	got := activities[identity]
	if got.Stage != session.SessionActivityStageStreaming || got.ProviderID != 8 {
		t.Fatalf("同会话并发/旧轮迟到写入不得覆盖新一轮活动，收到 %+v", got)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("序列化活动失败: %v", err)
	}
	if strings.Contains(string(encoded), `"requestBytes"`) {
		t.Fatalf("无请求字节数据时不得写出 requestBytes: %s", encoded)
	}
}
