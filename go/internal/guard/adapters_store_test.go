package guard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/cfgsync"
	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

// TestAuthStoreInvalidateClearsBothCaches 钉住失效广播一次清两份缓存，且清完之后的下一次解析
// 重新读行源（而不是回放进失效前的旧行）。
//
// 为什么用户缓存也要清：管理面没有用户域通道，用户被禁用/删除/改名单时唯一能到达这里的信号就是
// api_keys 广播（adminapi 的 InvalidateUserAuth）。用户行同时喂给鉴权判定（is_enabled）与身份判定
// （allowed/blocked clients 与 models），留在缓存里就是一个能在 TTL 内放行的旧事实。
func TestAuthStoreInvalidateClearsBothCaches(t *testing.T) {
	ctx := context.Background()
	loads := 0
	authStore := newAuthStore(authStoreOptions{
		keyTTL:  time.Minute,
		userTTL: time.Minute,
		logger:  defaultLogger,
		rows: func(context.Context, string) ([]string, error) {
			loads++
			return []string{`{"key_id":7,"key_name":"k","key_is_enabled":true,"user_id":9,` +
				`"user_name":"u","user_is_enabled":true}`}, nil
		},
	})

	if _, err := authStore.ResolveAPIKey(ctx, "sk-x"); err != nil {
		t.Fatalf("首次解析应命中注入的行源：%v", err)
	}
	if got := authStore.keys.Size(); got != 1 {
		t.Fatalf("首次解析后密钥缓存应 1 条，实际 %d", got)
	}
	if _, ok := authStore.users.Get(9); !ok {
		t.Fatal("密钥命中应顺带填用户缓存")
	}

	authStore.Invalidate()

	if got := authStore.keys.Size(); got != 0 {
		t.Fatalf("失效后密钥缓存应为空，实际 %d 条", got)
	}
	if _, ok := authStore.users.Get(9); ok {
		t.Fatal("失效后用户缓存不应再命中：用户禁用/改名只靠这一条广播到达")
	}

	if _, err := authStore.ResolveAPIKey(ctx, "sk-x"); err != nil {
		t.Fatalf("失效后重解析失败：%v", err)
	}
	if loads != 2 {
		t.Fatalf("失效后应重新装载行源，装载次数应为 2，实际 %d", loads)
	}
}

// TestSettingsStaleWarning 钉住「设置刷新失败但有旧值」的可见性：
// 旧值仍照常返回，装载发起者补一条限频告警，等待者不重复。
func TestSettingsStaleWarning(t *testing.T) {
	previousLevel := logx.CurrentLevel()
	if !logx.SetLevel(string(logx.LevelWarn)) {
		t.Fatalf("设置日志级别失败：%q", previousLevel)
	}
	t.Cleanup(func() { logx.SetLevel(previousLevel) })

	var output bytes.Buffer
	var fail atomic.Bool
	cache := &SettingsCache{
		cache:     cfgsync.NewValueCache[store.SystemSettings](time.Millisecond),
		logger:    logx.New(&output),
		staleWarn: logx.NewWarnLimiter(time.Minute),
		now:       time.Now,
		load: func(context.Context) (*store.SystemSettings, error) {
			if fail.Load() {
				return nil, errors.New("db down")
			}
			return &store.SystemSettings{BillingModelSource: "redirected"}, nil
		},
	}
	ctx := context.Background()

	first, err := cache.FindSystemSettings(ctx)
	if err != nil || first.BillingModelSource != "redirected" {
		t.Fatalf("首次装载应成功，收到 %+v/%v", first, err)
	}

	// TTL 过期后刷新失败：并发调用都拿旧值，只有装载发起者告警一条。
	time.Sleep(2 * time.Millisecond)
	fail.Store(true)
	var waitGroup sync.WaitGroup
	for index := 0; index < 8; index++ {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			settings, err := cache.FindSystemSettings(ctx)
			if err != nil || settings.BillingModelSource != "redirected" {
				t.Errorf("刷新失败时应返回旧值，收到 %+v/%v", settings, err)
			}
		}()
	}
	waitGroup.Wait()
	if got := warnEventCount(t, output.String(), "guard.system_settings_stale_served"); got != 1 {
		t.Fatalf("并发刷新失败应只告警 1 条，实际 %d 条", got)
	}

	// 同窗口再失败：限频压住。
	if _, err := cache.FindSystemSettings(ctx); err != nil {
		t.Fatalf("同窗口再失败仍应返回旧值：%v", err)
	}
	if got := warnEventCount(t, output.String(), "guard.system_settings_stale_served"); got != 1 {
		t.Fatalf("同窗口内不得重复告警，实际 %d 条", got)
	}

	// 跨窗口后恢复告警。
	cache.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if _, err := cache.FindSystemSettings(ctx); err != nil {
		t.Fatalf("跨窗口再失败仍应返回旧值：%v", err)
	}
	if got := warnEventCount(t, output.String(), "guard.system_settings_stale_served"); got != 2 {
		t.Fatalf("跨窗口后应恢复告警，实际 %d 条", got)
	}

	// 恢复正常：装载成功后不再新增告警。
	fail.Store(false)
	fresh, err := cache.FindSystemSettings(ctx)
	if err != nil || fresh.BillingModelSource != "redirected" {
		t.Fatalf("恢复后应装载成功，收到 %+v/%v", fresh, err)
	}
	if got := warnEventCount(t, output.String(), "guard.system_settings_stale_served"); got != 2 {
		t.Fatalf("恢复成功后不得新增告警，实际 %d 条", got)
	}
	if strings.Contains(output.String(), "db down") {
		t.Fatal("告警不得带原始错误")
	}
}

// warnEventCount 数出 JSON 日志里指定 warn 事件的行数。
func warnEventCount(t *testing.T, output, event string) int {
	t.Helper()
	count := 0
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if line == "" {
			continue
		}
		var record struct {
			Level string `json:"level"`
			Event string `json:"event"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("日志行不是合法 JSON: %v (%q)", err, line)
		}
		if record.Level == string(logx.LevelWarn) && record.Event == event {
			count++
		}
	}
	return count
}
