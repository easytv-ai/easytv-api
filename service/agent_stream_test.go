package service

import (
	"strings"
	"testing"
	"time"
)

func TestAgentLiveSlowStorageDoesNotBlockStream(t *testing.T) {
	live := newAgentLive(42)
	started, release, done := make(chan struct{}, 2), make(chan struct{}), make(chan struct{})
	defer close(release)
	live.save = func(_ int, _ string) error {
		started <- struct{}{}
		<-release
		return nil
	}
	go func() {
		live.deltas("第一段", "")
		<-started
		live.deltas("第二段", "")
		live.endRound()
		live.stop()
		close(done)
	}()
	select {
	case <-done:
		if got := live.text(); got != "第一段第二段" || len(started) != 0 {
			t.Fatalf("进度写入阻塞或丢失了结果: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("写进度阻塞了模型输出")
	}
}

func TestPartialThoughtStreamsBeforeJSONCloses(t *testing.T) {
	if got := partialThought(""); got != "" {
		t.Fatalf("empty = %q", got)
	}
	if got := partialThought(`{"thought": "先看画布`); got != "先看画布" {
		t.Fatalf("open = %q", got)
	}
	got := partialThought(`{"thought":"先看画布","tool":"get_canvas"}`)
	if got != "先看画布" {
		t.Fatalf("closed = %q", got)
	}
	if got := partialThought("先看一下画布上有什么"); got != "先看一下画布上有什么" {
		t.Fatalf("plain = %q", got)
	}
	if got := partialThought(`{"reply":"好"}`); got != "" {
		t.Fatalf("no thought = %q", got)
	}
}

// 多轮：每轮的思考都要看得到，顺序是 第一轮 → 工具说明 → 第二轮，不是永远停在第一轮。
func TestAgentLiveKeepsEveryRound(t *testing.T) {
	live := newAgentLive(0)
	live.deltas("", `{"thought":"先看画布","tool":"get_canvas"}`)
	live.endRound()
	live.tool("画布上有 3 个节点")
	live.deltas("想一下", `{"thought":"再补一个镜头`)
	got := live.text()
	want := "先看画布\n\n画布上有 3 个节点\n\n想一下\n\n再补一个镜头"
	if got != want {
		t.Fatalf("text = %q, want %q", got, want)
	}
	live.endRound()
	live.endRound()
	if got := live.text(); got != want {
		t.Fatalf("after end = %q", got)
	}
}

func TestAgentLiveKeepsLatestWhenLong(t *testing.T) {
	live := newAgentLive(0)
	live.tool(strings.Repeat("旧", agentLiveTextMax))
	live.deltas("", "最新的一句")
	got := live.text()
	if !strings.HasSuffix(got, "最新的一句") || len([]rune(got)) != agentLiveTextMax {
		t.Fatalf("len = %d, tail = %q", len([]rune(got)), string([]rune(got)[len([]rune(got))-6:]))
	}
}
