package session

import (
	"strings"
	"testing"
)

func TestSessionActivityDigestClientMetadata(t *testing.T) {
	raw := map[string]any{
		"thread_id":             "thread-child",
		"parent_thread_id":      "thread-parent",
		"forked_from_thread_id": "thread-forked",
		"turn_id":               "turn-1",
		"installation_id":       "do-not-leak",
		"private_note":          "secret",
	}
	digests := DigestClientMetadata(raw, 11, 22)
	if digests.ThreadID == "" || digests.ParentThreadID == "" || digests.ForkedFromThreadID == "" || digests.TurnID == "" {
		t.Fatalf("白名单标识应全部产出摘要: %+v", digests)
	}
	if !strings.HasPrefix(digests.ThreadID, "th1_") || !strings.HasPrefix(digests.TurnID, "tn1_") {
		t.Fatalf("摘要应带域前缀: %+v", digests)
	}
	if digests.ThreadID == "thread-child" || strings.Contains(digests.ThreadID, "thread-child") {
		t.Fatalf("摘要不得保留原文: %q", digests.ThreadID)
	}
	if digests.ThreadID == digests.ParentThreadID || digests.ParentThreadID == digests.ForkedFromThreadID {
		t.Fatalf("不同线程标识必须得到不同摘要: %+v", digests)
	}
	if !strings.Contains(strings.Join([]string{digests.ThreadID, digests.ParentThreadID, digests.ForkedFromThreadID, digests.TurnID}, " "), "th1_") {
		t.Fatalf("线程摘要应使用同一域以便父子关联: %+v", digests)
	}

	// 同用户/Key 下同一线程标识必须稳定；换 Key 或用户必须变化（跨租户不可关联）。
	same := DigestClientMetadata(map[string]any{"thread_id": "thread-child"}, 11, 22)
	if same.ThreadID != digests.ThreadID {
		t.Fatalf("同域摘要应稳定: %+v vs %+v", same, digests)
	}
	otherKey := DigestClientMetadata(map[string]any{"thread_id": "thread-child"}, 11, 23)
	otherUser := DigestClientMetadata(map[string]any{"thread_id": "thread-child"}, 12, 22)
	if otherKey.ThreadID == digests.ThreadID || otherUser.ThreadID == digests.ThreadID {
		t.Fatalf("换用户或 Key 后摘要必须变化: %+v / %+v", otherKey, otherUser)
	}

	// 子线程与父线程使用同一套摘要，前端可用 parentThreadId 找到同域父线程。
	parent := DigestClientMetadata(map[string]any{"thread_id": "thread-parent"}, 11, 22)
	if parent.ThreadID != digests.ParentThreadID {
		t.Fatalf("parentThreadId 应与父线程自己的 threadId 同摘要: %q vs %q", digests.ParentThreadID, parent.ThreadID)
	}
}

func TestSessionActivityDigestRejectsUnsafeMetadata(t *testing.T) {
	long := strings.Repeat("a", maxClientMetadataIDBytes+1)
	cases := []struct {
		name string
		raw  any
	}{
		{"非对象", "thread-child"},
		{"字段非字符串", map[string]any{"thread_id": 7}},
		{"空串", map[string]any{"thread_id": "  "}},
		{"带控制字符", map[string]any{"thread_id": "thread\nchild"}},
		{"超长", map[string]any{"thread_id": long}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			digests := DigestClientMetadata(testCase.raw, 11, 22)
			if digests.ThreadID != "" || digests.ParentThreadID != "" || digests.ForkedFromThreadID != "" || digests.TurnID != "" {
				t.Fatalf("不安全或缺失的 metadata 不应产出摘要: %+v", digests)
			}
		})
	}
	selfParent := DigestClientMetadata(map[string]any{"thread_id": "same", "parent_thread_id": "same"}, 11, 22)
	if selfParent.ThreadID == "" || selfParent.ParentThreadID != "" {
		t.Fatalf("自指父线程应保留自身摘要但省略父摘要: %+v", selfParent)
	}
	if got := DigestClientMetadata(map[string]any{"thread_id": "thread-child"}, 0, 0); got.ThreadID != "" {
		t.Fatalf("缺少用户/Key 域时不得产出可跨租户关联的摘要: %+v", got)
	}
}
