package forward

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 重试上限的夹取边界，对齐 PROVIDER_LIMITS.MAX_RETRY_ATTEMPTS 与 clampRetryAttempts。
const (
	MinRetryAttempts = 1
	MaxRetryAttempts = 10
	// DefaultRetryAttempts 对齐 PROVIDER_DEFAULTS.MAX_RETRY_ATTEMPTS。
	DefaultRetryAttempts = 2
	// transientRetryOnlyMaxAttempts 是「签发方锁定续写」一次请求的发送总量硬上限：
	// 首发 + 一次原渠道补试。供应商配置可到 MaxRetryAttempts（10），不钳制就会把同一条
	// 续写最多发十次；配置为 1 时仍按 1 执行（不补试）。
	transientRetryOnlyMaxAttempts = 2
	// DefaultProviderSwitches 对齐 MAX_PROVIDER_SWITCHES：最多切换 20 次供应商。
	DefaultProviderSwitches = 20
	// DefaultRetryDelay 对齐 Node 内层重试前的固定等待。
	DefaultRetryDelay = 100 * time.Millisecond
	// DefaultMaxResponseBytes 是非流式正文的硬上限。
	//
	// Node 侧无上限（直接 response.text()），这是本包刻意的收紧：上游异常体积的正文
	// 属于内存风险，而 64 MiB 已远超任何合法非流式响应。
	DefaultMaxResponseBytes int64 = 64 * 1024 * 1024
	// DefaultMaxErrorBodyBytes 是错误正文进入 Failure 前的截断上限。
	DefaultMaxErrorBodyBytes int64 = 64 * 1024
)

// Limits 是转发路径的可配上限。
type Limits struct {
	// MaxProviderSwitches 是外层供应商切换上限；0 取 DefaultProviderSwitches。
	MaxProviderSwitches int
	// DefaultRetryAttempts 是供应商未配置重试上限时的默认值；0 取 DefaultRetryAttempts。
	DefaultRetryAttempts int
	// RetryDelay 是内层重试前的等待；0 取 DefaultRetryDelay。
	RetryDelay time.Duration
	// MaxResponseBytes 是成功响应正文上限；0 取 DefaultMaxResponseBytes。
	MaxResponseBytes int64
	// MaxErrorBodyBytes 是错误正文截断上限；0 取 DefaultMaxErrorBodyBytes。
	MaxErrorBodyBytes int64
}

// withDefaults 补齐零值。
func (l Limits) withDefaults() Limits {
	if l.MaxProviderSwitches <= 0 {
		l.MaxProviderSwitches = DefaultProviderSwitches
	}
	if l.DefaultRetryAttempts <= 0 {
		l.DefaultRetryAttempts = DefaultRetryAttempts
	}
	if l.RetryDelay <= 0 {
		l.RetryDelay = DefaultRetryDelay
	}
	if l.MaxResponseBytes <= 0 {
		l.MaxResponseBytes = DefaultMaxResponseBytes
	}
	if l.MaxErrorBodyBytes <= 0 {
		l.MaxErrorBodyBytes = DefaultMaxErrorBodyBytes
	}
	return l
}

// ResolveMaxAttempts 返回某个供应商的内层重试上限，对齐 resolveMaxAttemptsForProvider：
// 供应商未配置取默认值，配置值夹取到 [1,10]。
func ResolveMaxAttempts(provider Provider, limits Limits) int {
	if provider.MaxRetryAttempts == nil {
		return clampAttempts(limits.DefaultRetryAttempts)
	}
	return clampAttempts(*provider.MaxRetryAttempts)
}

func clampAttempts(value int) int {
	if value < MinRetryAttempts {
		return MinRetryAttempts
	}
	if value > MaxRetryAttempts {
		return MaxRetryAttempts
	}
	return value
}

// timeoutFailureBody 构造超时失败的上游正文，字段与 Node 的 buildResponseTimeoutError 一致。
func timeoutFailureBody(timeout time.Duration, streaming bool) string {
	timeoutType := "non_streaming_total"
	if streaming {
		timeoutType = "streaming_first_byte"
	}
	payload := map[string]any{
		"error": map[string]any{
			"type":         "timeout_error",
			"message":      fmt.Sprintf("Provider failed to respond within %dms", timeout.Milliseconds()),
			"timeout_type": timeoutType,
			"timeout_ms":   timeout.Milliseconds(),
		},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// timeoutFailureMessage 是超时失败的中文文案，对齐 Node 的「供应商响应超时」。
func timeoutFailureMessage(timeout time.Duration, streaming bool) string {
	if streaming {
		return fmt.Sprintf("供应商首字节响应超时: %dms 内未收到数据", timeout.Milliseconds())
	}
	return fmt.Sprintf("供应商响应超时: %dms 内未收到数据", timeout.Milliseconds())
}

// messageFromErrorBody 从上游错误正文里提取可读文案，对齐 ProxyError.extractErrorMessage 的常用形态。
func messageFromErrorBody(body string) string {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return ""
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return ""
	}
	if inner, ok := decoded["error"].(map[string]any); ok {
		if message, ok := inner["message"].(string); ok && message != "" {
			return message
		}
		if message, ok := inner["type"].(string); ok && message != "" {
			return message
		}
	}
	for _, key := range []string{"message", "detail", "msg"} {
		if message, ok := decoded[key].(string); ok && message != "" {
			return message
		}
	}
	return ""
}

// truncateBody 按上限截断正文，返回截断结果与是否发生截断。
//
// 失效方向是保守的：截断只影响归因文案与日志，绝不改变分类所依赖的状态码。
func truncateBody(body []byte, limit int64) (string, bool) {
	if limit <= 0 || int64(len(body)) <= limit {
		return string(body), false
	}
	return string(body[:limit]), true
}

// readAllBounded 读取至多 limit 字节；超限即停止读取并报告截断。
//
// hint 是上游声明的正文长度（见 responseBodyHint），用于一次分配读缓冲：io.ReadAll 的
// 倍增扩容会把同一份正文复制数遍（256 KiB 响应约 24 次分配、1 MiB 约 30 次）。hint 只是
// 容量提示，实际读取仍以 limit 与真实字节为准。
//
// 与 io.ReadAll 的差别在于：超限时不会把剩余内容继续读进内存，从而让上层能按分类决定
// 是否值得继续。
func readAllBounded(reader io.Reader, limit, hint int64) ([]byte, bool, error) {
	if limit <= 0 {
		data, err := readAllHinted(reader, hint)
		return data, false, err
	}
	limited := io.LimitReader(reader, limit+1)
	data, err := readAllHinted(limited, hint)
	if err != nil {
		return data, false, err
	}
	if int64(len(data)) > limit {
		return data[:limit], true, nil
	}
	return data, false, nil
}

// readAllHinted 按 hint 预分配读缓冲；hint <= 0 时退回 io.ReadAll。
func readAllHinted(reader io.Reader, hint int64) ([]byte, error) {
	if hint <= 0 {
		return io.ReadAll(reader)
	}
	// 多留一个 MinRead：ReadFrom 每轮要求至少 512 字节空闲，恰好等于正文长度的容量会在
	// 读到末尾后再翻倍一次。留出这 512 字节，读完即遇 EOF。
	capacity := hint
	if capacity <= math.MaxInt64-int64(bytes.MinRead) {
		capacity += bytes.MinRead
	}
	buffer := bytes.NewBuffer(make([]byte, 0, capacity))
	if _, err := buffer.ReadFrom(reader); err != nil {
		return buffer.Bytes(), err
	}
	return buffer.Bytes(), nil
}

// maxResponseBodyHint 是预分配读缓冲的提示上限：超过 1 MiB 的响应按增长读取。
//
// 上游的 content-length 不可信，而响应正文没有像入站正文那样的进程级准入预算；
// 虚报一个巨大长度不应让我们先占一大块内存。1 MiB 覆盖绝大多数非流式响应，
// 更大的响应多几次扩容仍远小于虚报长度的代价。
const maxResponseBodyHint = 1 << 20

// responseBodyHint 给出上游声明的正文长度，用于预分配读缓冲。
//
// 先夹到 limit+1（本函数会读到的最多字节），再夹到 maxResponseBodyHint；
// 非法或缺失时返回 0（不预分配）。
func responseBodyHint(header http.Header, limit int64) int64 {
	if header == nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(header.Get("Content-Length")), 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	if limit > 0 && n > limit+1 {
		n = limit + 1
	}
	if n > maxResponseBodyHint {
		n = maxResponseBodyHint
	}
	return n
}
