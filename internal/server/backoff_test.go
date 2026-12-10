package server

import (
	"testing"
	"time"
)

// TestResetBackoffAfterDisconnect 覆盖「断开后是否重置重连退避」的判据：
// 只有存活够久的连接才重置，握手成功即断的 flapping 对端必须沿用已翻倍的
// 退避，否则每轮都被拉回起点，形成约 1 次/秒的无限重拨。
func TestResetBackoffAfterDisconnect(t *testing.T) {
	pm := &PeerManager{reconnectStableAfter: 10 * time.Second}

	cases := []struct {
		name     string
		lifetime time.Duration
		want     bool
	}{
		{name: "握完就断", lifetime: 0, want: false},
		{name: "瞬间断开", lifetime: 50 * time.Millisecond, want: false},
		{name: "差一点", lifetime: 10*time.Second - time.Millisecond, want: false},
		{name: "刚好够久", lifetime: 10 * time.Second, want: true},
		{name: "长时间稳定", lifetime: 5 * time.Minute, want: true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := pm.resetBackoffAfterDisconnect(c.lifetime); got != c.want {
				t.Fatalf("存活 %v：got %v, want %v", c.lifetime, got, c.want)
			}
		})
	}
}
