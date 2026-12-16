package ws

import (
	"fmt"
	"net/http"
	"testing"
)

func TestEdgePreservesResponsesToolItemDoneBeforeCompleted(t *testing.T) {
	var frames []string
	for i := range 5 {
		for _, phase := range []string{"added", "done"} {
			frames = append(frames, fmt.Sprintf(`{"type":"response.output_item.%s","output_index":%d,"item":{"type":"function_call","id":"fc_%d","call_id":"call_%d"}}`, phase, i, i, i))
		}
	}
	frames = append(frames, `{"type":"response.completed","response":{"id":"resp_test","status":"completed","output":[]}}`)

	inner := &recordingInner{handler: func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// 每次写入一条完整事件和下一条的开头。搬移尾部不得覆盖本次待发送的事件。
		prefix := ""
		for i, frame := range frames {
			next := ""
			if i+1 < len(frames) {
				next = "data: " + frames[i+1][:32]
			}
			if _, err := fmt.Fprint(w, ("data: " + frame)[len(prefix):], "\n\n", next); err != nil {
				return
			}
			prefix = next
		}
	}}
	conn, ctx := dialEdge(t, startEdge(t, inner))
	sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"m"}`)
	for i, want := range frames {
		_, got, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("读取第 %d 帧：%v", i, err)
		}
		if string(got) != want {
			t.Fatalf("第 %d 帧被改写或错序：got %s, want %s", i, got, want)
		}
	}
}
