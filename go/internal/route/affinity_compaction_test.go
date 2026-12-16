package route

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
)

// 本文件钉住「远程压缩请求的亲和读侧」这一接缝。
//
// 远程压缩不是普通一轮对话：它由独立 HTTP 请求发出（`/v1/responses` 的末项
// `compaction_trigger`，或 `/v1/responses/compact`），input 就是本会话到此为止的完整历史。
// 控制项本身不是对话消息，所以：
//
//  1. **不得改变历史指纹**：压缩请求的 tip 必须与「同样历史去掉控制项」逐字节相同。否则
//     终态写回把绑定写到一个此后不会重现的合成边界上，这段历史本身反而没有绑定，
//     下一次压缩（或重试）照样查不到。
//  2. **历史前缀必须仍可命中**：上一轮的 tip 仍要出现在压缩请求的「深 -> 浅」查找序列里
//     （applyConversationIdle 与 Lookup 走的都是这条序列），否则压缩请求只能重新加权随机，
//     把同一段上下文甩到另一家上游、缓存前缀全丢。
//
// 两条都属于「压缩识别」的读侧口径，不涉及写回路径本身，也不放宽任何哈希。

// responsesCompactionBody 用给定条目拼一条 Responses 正文；history 固定为三段（user/assistant/user），
// 调用方只需追加自己关心的尾部条目。
func responsesCompactionBody(t *testing.T, extra ...string) map[string]any {
	t.Helper()
	items := []string{
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"第一条问题"}]}`,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"第一条答复"}]}`,
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"第二条问题"}]}`,
	}
	items = append(items, extra...)
	raw := `{"model":"gpt-5-codex","instructions":"you are a coding agent","input":[` +
		strings.Join(items, ",") + `]}`
	var body map[string]any
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("构造 responses 压缩请求体失败: %v", err)
	}
	return body
}

func mustChain(t *testing.T, body map[string]any) *FingerprintChain {
	t.Helper()
	chain, ok := Fingerprint(body, convert.FormatResponse, 8)
	if !ok || chain == nil {
		t.Fatal("responses 正文应可指纹化")
	}
	return chain
}

// TestCompactionTriggerIsNotAConversationMessage 主线：控制项不参与历史指纹，也不改 tip。
//
// 断的是「同一段历史的压缩请求与普通请求共用一个 tip」——终态写回据此落到真实历史上。
func TestCompactionTriggerIsNotAConversationMessage(t *testing.T) {
	plain := mustChain(t, responsesCompactionBody(t))
	compacting := mustChain(t, responsesCompactionBody(t, `{"type":"compaction_trigger"}`))

	if len(plain.Tail) != 3 {
		t.Fatalf("三段历史应产生 3 个边界，实际 %d", len(plain.Tail))
	}
	if len(compacting.Tail) != len(plain.Tail) {
		t.Fatalf("控制项不应产生消息边界：tail 长度 %d -> %d", len(plain.Tail), len(compacting.Tail))
	}
	if compacting.Tip().FP != plain.Tip().FP {
		t.Fatalf("压缩控制项不得改变 tip 指纹：%s vs %s", plain.Tip().FP, compacting.Tip().FP)
	}
	if compacting.Tip().Depth != plain.Tip().Depth {
		t.Errorf("tip 深度被控制项推进：%d vs %d", compacting.Tip().Depth, plain.Tip().Depth)
	}
	if compacting.Tip().PrefixBytes != plain.Tip().PrefixBytes {
		t.Errorf("控制项不应计入前缀字节：%d vs %d", compacting.Tip().PrefixBytes, plain.Tip().PrefixBytes)
	}
	if compacting.Sys.FP != plain.Sys.FP {
		t.Errorf("控制项不得改动 F_sys：%s vs %s", compacting.Sys.FP, plain.Sys.FP)
	}
}

// TestCompactionTriggerDoesNotEvictWindowBoundaries 窗口边界：控制项不得挤掉真实历史边界。
//
// 窗口会从链头截断，只保留最深的若干条。若控制项占一个槽位，最深那条真实历史反而被挤出窗口，
// 上一轮写下的绑定就永远查不到了（上一轮的 tip 恰好是那一条）。
func TestCompactionTriggerDoesNotEvictWindowBoundaries(t *testing.T) {
	plain, ok := Fingerprint(responsesCompactionBody(t), convert.FormatResponse, 2)
	if !ok || plain == nil {
		t.Fatal("responses 正文应可指纹化")
	}
	compacting, ok := Fingerprint(responsesCompactionBody(t, `{"type":"compaction_trigger"}`), convert.FormatResponse, 2)
	if !ok || compacting == nil {
		t.Fatal("responses 正文应可指纹化")
	}
	if len(compacting.Tail) != len(plain.Tail) {
		t.Fatalf("tail 长度应一致（窗口 2），实际 %d vs %d", len(compacting.Tail), len(plain.Tail))
	}
	for index := range plain.Tail {
		if compacting.Tail[index].FP != plain.Tail[index].FP {
			t.Fatalf("窗口内第 %d 个边界被控制项替换：%s vs %s",
				index+1, plain.Tail[index].FP, compacting.Tail[index].FP)
		}
	}
}

// TestCompactionRequestStillFindsPreviousTurnTip 读侧契约：上一轮的 tip 仍在查找序列里。
//
// 压缩请求的历史 = 上一轮的历史 + 上一轮答复 + 控制项；去掉控制项之后，上一轮的 tip 就是
// 本链的次深边界，`DeepestFirst` 里按位置命中它即可（Lookup 由深向浅逐个试键）。
func TestCompactionRequestStillFindsPreviousTurnTip(t *testing.T) {
	previousTurn := mustChain(t, responsesCompactionBody(t))
	compacting := mustChain(t, responsesCompactionBody(t,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"第二条答复"}]}`,
		`{"type":"compaction_trigger"}`,
	))

	deepestFirst := compacting.DeepestFirst()
	if len(deepestFirst) != len(previousTurn.Tail)+1 {
		t.Fatalf("压缩请求的查找序列应为「历史 + 末轮答复」，实际 %d 项", len(deepestFirst))
	}
	if deepestFirst[1] != previousTurn.Tip().FP {
		t.Fatalf("上一轮 tip 应是压缩请求的次深边界：%s vs %s",
			previousTurn.Tip().FP, deepestFirst[1])
	}
	if boundary, ok := compacting.BoundaryOf(previousTurn.Tip().FP); !ok ||
		boundary.Depth != previousTurn.Tip().Depth {
		t.Errorf("命中边界应保留原深度：%+v (found=%v)", boundary, ok)
	}
}

// TestCompactionTriggerAloneCarriesNoHistory 兜底：只有控制项时没有任何历史可言。
//
// 这条防的是「把控制项换成别的处理方式」时凭空造出一个可命中的身份：此时查找序列必须为空，
// Lookup 因无键而 fail-open，写回也无从落键（Tip 退到 F_sys，而 F_sys 不入查找序列）。
func TestCompactionTriggerAloneCarriesNoHistory(t *testing.T) {
	raw := `{"model":"gpt-5-codex","input":[{"type":"compaction_trigger"}]}`
	var body map[string]any
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("构造正文失败: %v", err)
	}
	chain := mustChain(t, body)
	if len(chain.Tail) != 0 {
		t.Fatalf("控制项不应产生任何边界，实际 %d 项", len(chain.Tail))
	}
	if got := chain.DeepestFirst(); len(got) != 0 {
		t.Fatalf("查找序列应为空，实际 %v", got)
	}
	if chain.Tip().Depth != 0 {
		t.Errorf("tip 应退回 F_sys（depth=0），实际 depth=%d", chain.Tip().Depth)
	}
}

// TestCompactionRecognitionDoesNotDropRealItems 反向钉子：识别只针对控制项，不放过任何真实条目。
//
// 若「压缩识别」被写成「丢掉认不出的条目」，下面每一条都会静默不计入指纹——弱化哈希正是
// 绝不能出现的方向：不同历史会撞到同一个 tip，粘性把无关对话粘到同一家。
func TestCompactionRecognitionDoesNotDropRealItems(t *testing.T) {
	base := mustChain(t, responsesCompactionBody(t))
	cases := map[string]string{
		"追加一轮普通消息":      `{"type":"message","role":"user","content":[{"type":"input_text","text":"第三条问题"}]}`,
		"追加工具调用":        `{"type":"function_call","name":"shell","arguments":"{\"cmd\":\"ls\"}"}`,
		"追加工具输出":        `{"type":"function_call_output","output":"a.txt"}`,
		"追加 sealed 压缩态": `{"type":"compaction","encrypted_content":"sealed"}`,
		"未知条目类型":        `{"type":"custom_tool_call","name":"x"}`,
	}
	for name, item := range cases {
		chain := mustChain(t, responsesCompactionBody(t, item))
		if len(chain.Tail) != len(base.Tail)+1 {
			t.Fatalf("%s：真实条目应产生 1 个边界，实际 tail %d -> %d", name, len(base.Tail), len(chain.Tail))
		}
		if chain.Tip().FP == base.Tip().FP {
			t.Fatalf("%s：真实条目必须改变 tip 指纹（不得被压缩识别吞掉）", name)
		}
	}
}
