package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// TestPingRepliesPong 验证应用层心跳：客户端发 {"action":"ping"} 后，
// 服务端应回一条文本消息 {"type":"pong"}；无关的未知 action 不应触发任何下行消息。
// 浏览器不暴露 WS ping/pong 控制帧给 JS，应用层心跳用于感知服务端假死/半开连接。
func TestPingRepliesPong(t *testing.T) {
	hub := NewHub(func(a, b, m, k int) {})
	go hub.Run()
	s := NewServer(0, "127.0.0.1", hub, nil, nil, nil, nil)
	srv := httptest.NewServer(s.SetupRoutes())
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("连接 /ws 失败: %v", err)
	}
	defer conn.Close()

	// 发 ping，应在 2s 内收到文本 pong
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"action":"ping"}`)); err != nil {
		t.Fatalf("发送 ping 失败: %v", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("设置读超时失败: %v", err)
	}
	msgType, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("等待 pong 失败: %v", err)
	}
	if msgType != websocket.TextMessage {
		t.Fatalf("pong 应为文本消息，实际类型 %d", msgType)
	}
	var pong struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &pong); err != nil {
		t.Fatalf("pong 解析失败: %v（原始: %s）", err, data)
	}
	if pong.Type != "pong" {
		t.Fatalf("pong type 应为 \"pong\"，实际 %q（原始: %s）", pong.Type, data)
	}

	// 未知 action 保持现状：忽略、不产生任何下行消息
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"action":"no_such_thing"}`)); err != nil {
		t.Fatalf("发送未知 action 失败: %v", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(700 * time.Millisecond)); err != nil {
		t.Fatalf("设置读超时失败: %v", err)
	}
	msgType, data, err = conn.ReadMessage()
	if err == nil {
		t.Fatalf("未知 action 不应触发下行消息，实际收到类型 %d: %s", msgType, data)
	}
}
