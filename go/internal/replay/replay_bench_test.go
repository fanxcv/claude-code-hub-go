package replay

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
)

var benchSinkString string

// BenchmarkDeriveIdentity 度量第 6 项的身份热路径：JSON 再解析 + 递归稳定序列化哈希。
func BenchmarkDeriveIdentity(b *testing.B) {
	for _, tc := range []struct {
		name      string
		bodyBytes int
	}{
		{"small-1KiB", 1024},
		{"large-16KiB", 16 * 1024},
	} {
		b.Run(tc.name, func(b *testing.B) {
			req, err := pctx.New(pctx.Init{
				Method:  "POST",
				Path:    "/v1/messages",
				Headers: http.Header{"Idempotency-Key": []string{"bench-ik"}},
			})
			if err != nil {
				b.Fatalf("构造上下文失败: %v", err)
			}
			req.SetAuth(pctx.AuthState{KeyID: 7, UserID: 3, APIKey: "sk-bench"})
			body := mustJSON(map[string]any{
				"model":  "gpt-test",
				"stream": true,
				"messages": []any{
					map[string]any{"role": "user", "content": strings.Repeat("x", tc.bodyBytes)},
				},
			})
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				identity, deriveErr := DeriveIdentity(req, body, "anthropic")
				if deriveErr != nil || identity == nil {
					b.Fatalf("推导失败: %v", deriveErr)
				}
				benchSinkString = identity.ReplayID
			}
		})
	}
}

// BenchmarkSpoolReadAllOwned 度量第 6 项持久化的正文重建窄路径：分页读取 chunk 并拼接。
// 对照 64 KiB 大块与 4 KiB 细碎块，量化 chunk 数对收尾成本的影响。
func BenchmarkSpoolReadAllOwned(b *testing.B) {
	const totalBytes = 1024 * 1024
	for _, tc := range []struct {
		name      string
		chunkSize int
	}{
		{"chunk-64KiB", 64 * 1024},
		{"chunk-4KiB", 4 * 1024},
	} {
		b.Run(tc.name, func(b *testing.B) {
			client := newScriptTestRedis(false)
			storeInstance, err := NewStore(StoreOptions{Redis: client, TTL: time.Minute})
			if err != nil {
				b.Fatalf("构造存储失败: %v", err)
			}
			identity := fixtureIdentity()
			const token = "bench-token"
			ctx := context.Background()
			if !storeInstance.TryClaimOwner(ctx, identity.ReplayID, token) {
				b.Fatal("claim 失败")
			}
			chunkCount := totalBytes / tc.chunkSize
			chunks := make([]string, chunkCount)
			chunk := strings.Repeat("a", tc.chunkSize)
			for index := range chunks {
				chunks[index] = chunk
			}
			client.seedChunks(identity.ReplayID, chunks)
			spool := &Spool{
				store:      storeInstance,
				identity:   identity,
				ownerToken: token,
				chunkCount: int64(chunkCount),
				ctx:        ctx,
			}
			b.SetBytes(totalBytes)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				payload, readErr := spool.readAllOwned(ctx)
				if readErr != nil {
					b.Fatalf("重建正文失败: %v", readErr)
				}
				benchSinkString = payload
			}
		})
	}
}
