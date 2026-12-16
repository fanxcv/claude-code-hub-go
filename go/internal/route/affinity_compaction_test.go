package route

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
)

// 本文件钉住「远程压缩请求的亲和读侧」这一接缝：压缩由独立请求发出（末项 `compaction_trigger`
// 或 `/v1/responses/compact`），input 即本会话到此为止的完整历史。两条口径：
//
//  1. 末项控制项不得改变历史指纹，否则写回落到此后不会重现的合成边界上；
//  2. 上一轮的 tip 必须仍出现在压缩请求的「深 -> 浅」查找序列里（Lookup 与
//     applyConversationIdle 走的都是这条序列），否则压缩请求会把同一段上下文甩到另一家上游。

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

// TestCompactionTriggerIsNotAConversationMessage 主线：末项控制项不参与指纹，压缩请求与普通
// 请求共用同一个 tip（终态写回据此落到真实历史上）。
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

// TestCompactionTriggerDoesNotEvictWindowBoundaries 窗口边界：控制项若占一个槽位，
// 会把上一轮的 tip 挤出窗口，那条绑定就永远查不到了。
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

// TestCompactionRequestStillFindsPreviousTurnTip 读侧契约：去掉控制项后，上一轮的 tip 就是
// 压缩请求的次深边界。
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

// TestCompactionTriggerAloneCarriesNoHistory 兜底：只有控制项时查找序列为空，
// 不得凭空造出一个可命中的身份（Tip 退到不入查找序列的 F_sys）。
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

// TestCompactionRecognitionDoesNotDropRealItems 反向钉子：只跳末项控制项，任何真实条目都必须
// 入指纹——弱化哈希会让不同历史撞到同一个 tip。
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

// TestCompactionTriggerInMiddleIsRealHistory 反向对照：非末项的同名条目不是控制信号。
//
// 判据与 dataplane 的 hasCompactionTrigger 一致（只看末项）；把中间项一并跳过会改写普通请求的
// 指纹，历史里带过压缩标记的对话从此查不到自己的绑定。
func TestCompactionTriggerInMiddleIsRealHistory(t *testing.T) {
	last := `{"type":"message","role":"user","content":[{"type":"input_text","text":"第三条问题"}]}`
	plain := mustChain(t, responsesCompactionBody(t, last))
	withMiddle := mustChain(t, responsesCompactionBody(t, `{"type":"compaction_trigger"}`, last))

	if len(withMiddle.Tail) != len(plain.Tail)+1 {
		t.Fatalf("非末项控制项应占 1 个边界，实际 tail %d -> %d", len(plain.Tail), len(withMiddle.Tail))
	}
	if withMiddle.Tip().FP == plain.Tip().FP {
		t.Fatal("非末项控制项必须改变 tip 指纹（它不是控制项信号）")
	}
}
