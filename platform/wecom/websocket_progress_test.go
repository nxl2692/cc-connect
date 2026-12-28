package wecom

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestWSProgress_SeparateFinalKeepsOriginalCallback(t *testing.T) {
	f := newWSQuotaFixture(t, quotaOptions(30, 100))
	p := f.p
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rc := wsReplyContext{chatType: "group", chatID: "g", reqID: "request-a", state: &wsReplyState{}}
	if p.StartProgressReply(ctx, rc, time.Now(), core.LangChinese) != nil {
		t.Fatal("progress enabled by default")
	}
	p.liveProgress = true
	if p.StartProgressReply(ctx, rc, time.Now(), core.LangChinese).Finish("已完成", "fast") || f.count("aibot_respond_msg") != 0 {
		t.Fatal("fast task must use normal delivery")
	}
	start := func(id string, lifetime time.Duration) *wsProgressReply {
		rc.reqID = id
		rc.state = &wsReplyState{}
		r := &wsProgressReply{p: p, ctx: ctx, rc: rc, started: time.Now(), streamID: id + "-stream", tr: core.NewI18n(core.LangChinese),
			summary: "我在排查日志。", stop: make(chan struct{}), done: make(chan struct{})}
		go r.run(0, 10*time.Millisecond, time.Second, lifetime)
		return r
	}
	wait := func(count int) {
		t.Helper()
		for f.count("aibot_respond_msg") < count {
			select {
			case <-ctx.Done():
				t.Fatal("missing progress frame", count)
			case <-time.After(time.Millisecond):
			}
		}
	}
	a := start("a", time.Minute)
	wait(1)
	a.Update("已查询日志，正在查看代码。")
	wait(2)
	wait(3) // No new status. Refresh only the elapsed time in the same stream.
	if !a.Finish("已完成", "正式答案") {
		t.Fatal("final was not delivered")
	}
	if got := f.count("aibot_respond_msg"); got != 5 {
		t.Fatalf("want three updates, one completion and a separate answer, got %d frames", got)
	}
	b := start("b", 40*time.Millisecond)
	select {
	case <-b.done:
	case <-ctx.Done():
		t.Fatal("expired stream not closed")
	}
	if b.Finish("已完成", "late answer") {
		t.Fatal("late answer should use normal delivery")
	}
	c := start("c", time.Minute)
	wait(8)
	if c.Finish("已完成", strings.Repeat("长", 7000)) {
		t.Fatal("oversized answer should use chunked delivery")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.frames) != 9 {
		t.Fatalf("got %d frames", len(f.frames))
	}
	var previous string
	for i, expected := range []struct {
		id, content string
		finish      bool
	}{
		{"a", "排查日志", false}, {"a", "查看代码", false}, {"a", "查看代码", false}, {"a", "已完成", true}, {"a", "正式答案", true},
		{"b", "排查日志", false}, {"b", "单独发", true}, {"c", "排查日志", false}, {"c", "已完成", true},
	} {
		frame := f.frames[i]
		var body struct {
			MsgType string
			Stream  struct {
				ID, Content string
				Finish      bool
			}
		}
		if err := json.Unmarshal(frame.Body, &body); err != nil {
			t.Fatal(err)
		}
		sameStream := body.Stream.ID == expected.id+"-stream"
		isAnswer := i == 4
		if frame.Headers.ReqID != expected.id || frame.Cmd != "aibot_respond_msg" || body.MsgType != "stream" ||
			body.Stream.ID == "" || sameStream == isAnswer || body.Stream.Finish != expected.finish ||
			!strings.Contains(body.Stream.Content, expected.content) || (isAnswer && body.Stream.Content != expected.content) ||
			(!isAnswer && strings.Contains(body.Stream.Content, "正式答案")) {
			t.Fatalf("invalid stream frame %d: %s", i, frame.Body)
		}
		if i == 2 && body.Stream.Content == previous {
			t.Fatal("elapsed time did not advance")
		}
		previous = body.Stream.Content
	}
}

func TestWSGeneratedFile_DeduplicatesOnlyWithinCallback(t *testing.T) {
	f := newWSQuotaFixture(t, quotaOptions(10, 100))
	p := f.p
	if p.AutoSendFiles() {
		t.Fatal("must opt in")
	}
	p.autoSendFiles = true
	rc := wsReplyContext{chatID: "g", reqID: "a", state: &wsReplyState{}}
	file := core.FileAttachment{FileName: "周报.xlsx", Data: []byte("report")}
	if err := p.SendFile(t.Context(), rc, file); err != nil {
		t.Fatal(err)
	}
	if err := p.SendGeneratedFile(t.Context(), rc, file); err != nil {
		t.Fatal(err)
	}
	rc.reqID, rc.state = "b", &wsReplyState{}
	if err := p.SendGeneratedFile(t.Context(), rc, file); err != nil {
		t.Fatal(err)
	}
	if f.count("aibot_upload_media_init") != 2 || f.count("aibot_send_msg") != 2 {
		t.Fatal("lost or duplicated attachment")
	}
}
