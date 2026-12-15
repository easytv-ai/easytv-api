package controller

import (
	"bufio"
	"encoding/json"
	"net"
	"testing"
	"time"

	"easytv-api/service"
)

// 客户端发往服务端的文本帧（带掩码，掩码全 0）。
func liveClientFrame(t *testing.T, v any) []byte {
	t.Helper()
	body, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if len(body) > 125 {
		t.Fatalf("frame too long: %d", len(body))
	}
	return append([]byte{0x81, 0x80 | byte(len(body)), 0, 0, 0, 0}, body...)
}

// 入站帧超速时丢弃，不转给房间里的人；被丢得太多就断开。
func TestReadLiveFramesRateLimit(t *testing.T) {
	old := liveStillAllowed
	liveStillAllowed = func(int, int) (bool, bool) { return true, true }
	t.Cleanup(func() { liveStillAllowed = old })

	hub := service.CanvasLive()
	const canvasId = 990001
	sender, _ := hub.Join(canvasId, service.CanvasLiveUser{Id: 1, Name: "A"}, true)
	watcher, _ := hub.Join(canvasId, service.CanvasLiveUser{Id: 2, Name: "B"}, true)
	if sender == nil || watcher == nil {
		t.Fatal("join")
	}
	t.Cleanup(func() { hub.Leave(canvasId, sender); hub.Leave(canvasId, watcher) })

	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		readLiveFrames(server, bufio.NewReader(server), canvasId, sender)
		close(done)
	}()
	frame := liveClientFrame(t, map[string]any{"op": "cursor", "x": 1, "y": 2})
	total := int(liveFrameBurst) + liveFrameDropMax + 50
	go func() {
		for i := 0; i < total; i++ {
			if _, err := client.Write(frame); err != nil {
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a flooding connection should be dropped")
	}
	_ = client.Close()
	_ = server.Close()
}
