package discovery

import (
	"reflect"
	"testing"
)

// TestPruneNodeIPsLocked 验证 nodeByIP 回收的保守判据：仅当 IP 与 nodeID
// 都不对应任何存活 peer 时才删；任一存活都保留。activeIPs/activeNodeIDs
// 由 pruneLoop 本拍删完 peers 后构建（存活 peer 的 IP / ID + peerIDByNodeID
// 中指向存活档案的 nodeID），本测试直接传入存活集合。调用方须持写锁，
// 这里单 goroutine 直调（与持锁调用等价）。
func TestPruneNodeIPsLocked(t *testing.T) {
	tests := []struct {
		name          string
		nodeByIP      map[string]string
		activeIPs     map[string]bool
		activeNodeIDs map[string]bool
		want          map[string]string
	}{
		{
			name: "失效条目被删",

			nodeByIP:      map[string]string{"192.0.2.1": "deadnode"},
			activeIPs:     map[string]bool{},
			activeNodeIDs: map[string]bool{},
			want:          map[string]string{},
		},
		{
			name: "IP 仍存活则保留",

			nodeByIP:      map[string]string{"192.0.2.1": "deadnode"},
			activeIPs:     map[string]bool{"192.0.2.1": true},
			activeNodeIDs: map[string]bool{},
			want:          map[string]string{"192.0.2.1": "deadnode"},
		},
		{
			name: "nodeID 仍存活则保留",

			nodeByIP:      map[string]string{"192.0.2.1": "livenode"},
			activeIPs:     map[string]bool{},
			activeNodeIDs: map[string]bool{"livenode": true},
			want:          map[string]string{"192.0.2.1": "livenode"},
		},
		{
			name: "空 map 无操作",

			nodeByIP:      map[string]string{},
			activeIPs:     map[string]bool{},
			activeNodeIDs: map[string]bool{},
			want:          map[string]string{},
		},
		{
			name: "nil map 不 panic",

			nodeByIP:      nil,
			activeIPs:     nil,
			activeNodeIDs: nil,
			want:          nil,
		},
		{
			name: "全失效",

			nodeByIP:      map[string]string{"192.0.2.1": "a", "192.0.2.2": "b"},
			activeIPs:     map[string]bool{},
			activeNodeIDs: map[string]bool{},
			want:          map[string]string{},
		},
		{
			name: "全有效",

			nodeByIP:      map[string]string{"192.0.2.1": "a", "192.0.2.2": "b"},
			activeIPs:     map[string]bool{"192.0.2.1": true, "192.0.2.2": true},
			activeNodeIDs: map[string]bool{"a": true, "b": true},
			want:          map[string]string{"192.0.2.1": "a", "192.0.2.2": "b"},
		},
		{
			name: "混合：只删 IP 与 nodeID 皆死的",

			nodeByIP:      map[string]string{"192.0.2.1": "dead", "192.0.2.2": "live", "192.0.2.3": "ghost"},
			activeIPs:     map[string]bool{"192.0.2.3": true},
			activeNodeIDs: map[string]bool{"live": true},
			want:          map[string]string{"192.0.2.2": "live", "192.0.2.3": "ghost"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Service{nodeByIP: tt.nodeByIP}
			s.pruneNodeIPsLocked(tt.activeIPs, tt.activeNodeIDs)
			if !reflect.DeepEqual(s.nodeByIP, tt.want) {
				t.Fatalf("nodeByIP = %v, want %v", s.nodeByIP, tt.want)
			}
		})
	}
}
