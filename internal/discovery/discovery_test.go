package discovery

import (
	"testing"
	"time"
)

func TestDiscoveryService(t *testing.T) {
	s1 := NewService(8080, "192.168.1.100", DeviceCapabilities{
		Audio: true,
		Mouse: true,
	})
	s1.SetName("Test-Host-1")

	if s1.ID() == "" {
		t.Fatal("expected non-empty node ID")
	}
	if s1.Name() != "Test-Host-1" {
		t.Fatalf("expected name Test-Host-1, got %s", s1.Name())
	}

	// Test Manual Peer addition
	p := s1.AddManualPeer("192.168.1.105:8080", "Office-PC")
	if p.Target != "192.168.1.105:8080" {
		t.Fatalf("expected target 192.168.1.105:8080, got %s", p.Target)
	}
	if p.Source != SourceManual {
		t.Fatalf("expected manual peer source, got %s", p.Source)
	}

	peers := s1.GetPeers()
	if len(peers) != 1 {
		t.Fatalf("expected 1 peer, got %d", len(peers))
	}

	// Test Inbound registration of local loopback (must be ignored!)
	localClient := s1.RegisterInboundClient("client-local", "127.0.0.1:54322", "Mozilla/5.0")
	if localClient != nil {
		t.Fatalf("expected local loopback client to NOT be registered, got %+v", localClient)
	}

	// Test Inbound registration of IPv6 localhost [::1] (must be ignored!)
	ipv6Client := s1.RegisterInboundClient("client-ipv6", "[::1]:54322", "Mozilla/5.0")
	if ipv6Client != nil {
		t.Fatalf("expected [::1] client to NOT be registered, got %+v", ipv6Client)
	}

	// Test Inbound registration of self IP (must be ignored!)
	selfIPClient := s1.RegisterInboundClient("client-self", s1.GetCurrentIP()+":54322", "Mozilla/5.0")
	if selfIPClient != nil {
		t.Fatalf("expected self IP client to NOT be registered, got %+v", selfIPClient)
	}

	// Test Manual addition of self IP / localhost (must return nil!)
	selfManual := s1.AddManualPeer("127.0.0.1:8080", "Self")
	if selfManual != nil {
		t.Fatalf("expected AddManualPeer for self 127.0.0.1 to return nil, got %+v", selfManual)
	}
	selfManual2 := s1.AddManualPeer(s1.GetCurrentIP()+":8080", "Self")
	if selfManual2 != nil {
		t.Fatalf("expected AddManualPeer for self IP to return nil, got %+v", selfManual2)
	}

	// Test Inbound registration of external device
	c := s1.RegisterInboundClient("client-99", "192.168.1.200:54321", "Mozilla/5.0 (iPhone; CPU iPhone OS 16_0 like Mac OS X)")
	if c == nil || c.OS != "iOS" {
		t.Fatalf("expected external client registered with OS iOS, got %+v", c)
	}

	// Test RenamePeer（使用返回的稳定 ID）
	ok := s1.RenamePeer(c.ID, "我的备用苹果手机")
	if !ok {
		t.Fatal("expected RenamePeer to return true")
	}

	peers = s1.GetPeers()
	if len(peers) != 2 {
		t.Fatalf("expected 2 peers, got %d", len(peers))
	}
	foundRenamed := false
	for _, p := range peers {
		if p.ID == c.ID && p.Name == "我的备用苹果手机" {
			foundRenamed = true
		}
	}
	if !foundRenamed {
		t.Fatal("expected peer to display renamed alias 我的备用苹果手机")
	}

	// Test UpdateProvides
	// 回归：协议标识必须由调用方传入并原样广播，不得在这里被硬编码覆盖
	// （曾硬编码为 f32le，导致广播与真实 Opus 链路不一致）
	s1.UpdateProvides(false, true, true, true, "扬声器", "USB 麦克风", "opus-48000-stereo")
	caps := s1.GetProvides()
	if caps.SystemAudio || !caps.MicAudio || !caps.Mouse || !caps.Keyboard {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
	if caps.MicDevice != "USB 麦克风" {
		t.Fatalf("expected mic device 'USB 麦克风', got %s", caps.MicDevice)
	}
	if caps.AudioFormat != "opus-48000-stereo" {
		t.Fatalf("expected audio format 'opus-48000-stereo', got %q", caps.AudioFormat)
	}
}

// TestAliasSurvivesBeacon 回归测试：设备备注绝不能被对端广播名覆盖
// （旧实现 listenLoop 每 2 秒用 beacon 刷新 Name，用户改名立刻被打回原样）。
func TestAliasSurvivesBeacon(t *testing.T) {
	s := NewService(8080, "192.168.1.100", DeviceCapabilities{})

	c := s.RegisterInboundClient("client-1", "192.168.1.200:5000", "Mozilla/5.0 (iPhone; CPU iPhone OS 16_0 like Mac OS X)")
	if c == nil {
		t.Fatal("expected inbound client to be registered")
	}

	// 未设置备注：显示对端广播名
	s.upsertBeacon(Beacon{ID: c.ID, Name: "出厂名", OS: "ios", IP: "192.168.1.200", Port: 8080}, "192.168.1.200")
	for _, p := range s.GetPeers() {
		if p.ID == c.ID && p.Name != "出厂名" {
			t.Fatalf("expected announced name 出厂名, got %s", p.Name)
		}
	}

	// 设置备注后再收到 beacon：备注必须保留
	if !s.RenamePeer(c.ID, "客厅手机") {
		t.Fatal("expected RenamePeer to succeed")
	}
	s.upsertBeacon(Beacon{ID: c.ID, Name: "出厂名", OS: "ios", IP: "192.168.1.200", Port: 8080}, "192.168.1.200")
	found := false
	for _, p := range s.GetPeers() {
		if p.ID == c.ID {
			found = true
			if p.Name != "客厅手机" || p.Alias != "客厅手机" {
				t.Fatalf("alias overwritten by beacon: name=%s alias=%s", p.Name, p.Alias)
			}
		}
	}
	if !found {
		t.Fatal("expected peer to remain listed")
	}

	// 重启恢复场景：SetAliases 应能应用到已存在条目
	s2 := NewService(8080, "192.168.1.100", DeviceCapabilities{})
	s2.SetAliases(map[string]string{c.ID: "客厅手机"}, nil)
	s2.upsertBeacon(Beacon{ID: c.ID, Name: "出厂名", OS: "ios", IP: "192.168.1.200", Port: 8080}, "192.168.1.200")
	for _, p := range s2.GetPeers() {
		if p.ID == c.ID && p.Name != "客厅手机" {
			t.Fatalf("expected restored alias as display name, got %s", p.Name)
		}
	}
}

// TestInboundStableID 回归测试：同一设备刷新页面/重连后不得产生重复条目。
func TestInboundStableID(t *testing.T) {
	s := NewService(8080, "192.168.1.100", DeviceCapabilities{})

	c1 := s.RegisterInboundClient("client-a", "203.0.113.5:1111", "Mozilla/5.0 (iPhone; CPU iPhone OS 16_0 like Mac OS X)")
	c2 := s.RegisterInboundClient("client-b", "203.0.113.5:2222", "Mozilla/5.0 (iPhone; CPU iPhone OS 16_0 like Mac OS X)")
	if c1 == nil || c2 == nil {
		t.Fatal("expected both registrations to succeed")
	}
	if c1.ID != c2.ID {
		t.Fatalf("expected stable inbound ID across reconnects, got %s vs %s", c1.ID, c2.ID)
	}
	if len(s.GetPeers()) != 1 {
		t.Fatalf("expected 1 peer for same device, got %d", len(s.GetPeers()))
	}

	// 断开校准：连接集合为空时该设备必须立即离线
	s.ReconcileInbound(map[string]bool{})
	for _, p := range s.peersList() {
		if p.ID == c1.ID && p.Online {
			t.Fatal("expected peer offline after reconcile with empty live set")
		}
	}
	// 重新上线
	s.ReconcileInbound(map[string]bool{"203.0.113.5": true})
	for _, p := range s.peersList() {
		if p.ID == c1.ID && !p.Online {
			t.Fatal("expected peer online after reconcile with live IP")
		}
	}
}

// peersList 直接读取内部条目（含被过滤项），仅测试用。
func (s *Service) peersList() []*DiscoveredPeer {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*DiscoveredPeer, 0, len(s.peers))
	for _, p := range s.peers {
		out = append(out, p)
	}
	return out
}

func TestDefaultNodeName(t *testing.T) {
	name := DefaultNodeName()
	if name == "" {
		t.Fatal("expected non-empty default node name")
	}
}

// —— IP 归并去重回归测试：同一台设备只允许一个条目 ——

// beacon 到达时，同 IP 的入站条目必须被归并升级，而不是新增一条
func TestDedupeBeaconMergesInbound(t *testing.T) {
	s := NewService(8080, "192.168.1.100", DeviceCapabilities{})

	reg := s.RegisterInboundClient("client-1", "192.168.1.200:5000", "Mozilla/5.0 (iPhone; CPU iPhone OS 16_0 like Mac OS X)")
	if reg == nil {
		t.Fatal("expected inbound registration")
	}
	s.upsertBeacon(Beacon{
		ID: "nodeA", Name: "客厅 Mac mini", OS: "darwin", IP: "192.168.1.200", Port: 8080,
		Provides: DeviceCapabilities{SystemAudio: true, Mouse: true, Audio: true},
	}, "192.168.1.200")

	peers := s.GetPeers()
	if len(peers) != 1 {
		t.Fatalf("expected 1 deduped peer, got %d: %+v", len(peers), peers)
	}
	p := peers[0]
	if p.ID != reg.ID {
		t.Fatalf("expected stable ID %s, got %s", reg.ID, p.ID)
	}
	if p.Source != SourceBeacon {
		t.Fatalf("expected upgraded source beacon, got %s", p.Source)
	}
	if !p.Provides.SystemAudio {
		t.Fatal("expected provides upgraded from beacon")
	}
}

// 手动添加的对端被 beacon 发现后合并为一条，且用户别名保留
func TestDedupeManualMergeKeepsAlias(t *testing.T) {
	s := NewService(8080, "192.168.1.100", DeviceCapabilities{})

	manual := s.AddManualPeer("192.168.1.200:8080", "书房台式机")
	if manual == nil {
		t.Fatal("expected manual peer")
	}
	s.upsertBeacon(Beacon{
		ID: "nodeB", Name: "出厂主机名", OS: "windows", IP: "192.168.1.200", Port: 8080,
		Provides: DeviceCapabilities{SystemAudio: true},
	}, "192.168.1.200")

	peers := s.GetPeers()
	if len(peers) != 1 {
		t.Fatalf("expected 1 deduped peer, got %d", len(peers))
	}
	p := peers[0]
	if p.Name != "书房台式机" || p.Alias != "书房台式机" {
		t.Fatalf("expected manual alias kept, got name=%s alias=%s", p.Name, p.Alias)
	}
	if !p.IsManual {
		t.Fatal("manual peer must not lose manual semantics")
	}
	if !p.Provides.SystemAudio {
		t.Fatal("expected provides upgraded from beacon")
	}
}

// 对端重启后节点 ID 变化：同 IP 仍归并为一条，条目 ID 保持既有值
func TestDedupeSameIPNewNodeID(t *testing.T) {
	s := NewService(8080, "192.168.1.100", DeviceCapabilities{})

	s.upsertBeacon(Beacon{ID: "nodeA", Name: "旧名", OS: "darwin", IP: "192.168.1.200", Port: 8080}, "192.168.1.200")
	s.upsertBeacon(Beacon{ID: "nodeB", Name: "新名", OS: "darwin", IP: "192.168.1.200", Port: 8080}, "192.168.1.200")

	peers := s.GetPeers()
	if len(peers) != 1 {
		t.Fatalf("expected 1 peer after node restart, got %d", len(peers))
	}
	if peers[0].ID != "nodeA" {
		t.Fatalf("expected existing entry ID kept, got %s", peers[0].ID)
	}
	if peers[0].Name != "新名" {
		t.Fatalf("expected beacon data refreshed, got %s", peers[0].Name)
	}
}

// beacon 之后同 IP 的入站连接不再新建条目，只刷新在线状态
func TestDedupeInboundAfterBeacon(t *testing.T) {
	s := NewService(8080, "192.168.1.100", DeviceCapabilities{})

	s.upsertBeacon(Beacon{ID: "nodeA", Name: "Mac", OS: "darwin", IP: "192.168.1.200", Port: 8080}, "192.168.1.200")
	reg := s.RegisterInboundClient("client-9", "192.168.1.200:6000", "Mozilla/5.0 (Macintosh)")
	if reg == nil {
		t.Fatal("expected registration reuse")
	}
	if reg.ID != "nodeA" {
		t.Fatalf("expected merged into beacon entry, got %s", reg.ID)
	}
	if len(s.GetPeers()) != 1 {
		t.Fatalf("expected 1 peer, got %d", len(s.GetPeers()))
	}
}

// 别名按 IP 恢复：设备重启换 ID 后，备注仍按 IP 生效
func TestAliasRestoredByIP(t *testing.T) {
	s := NewService(8080, "192.168.1.100", DeviceCapabilities{})
	s.SetAliases(map[string]string{}, map[string]string{"192.168.1.200": "书房台式机"})

	s.upsertBeacon(Beacon{ID: "brandNewID", Name: "出厂名", OS: "windows", IP: "192.168.1.200", Port: 8080}, "192.168.1.200")

	peers := s.GetPeers()
	if len(peers) != 1 || peers[0].Name != "书房台式机" {
		t.Fatalf("expected alias restored by IP, got %+v", peers)
	}
}

// 连接集合按 IP 保活：合并后的条目有存活连接时不被心跳超时误删语义影响
func TestReconcileByIP(t *testing.T) {
	s := NewService(8080, "192.168.1.100", DeviceCapabilities{})

	s.upsertBeacon(Beacon{ID: "nodeA", Name: "Mac", OS: "darwin", IP: "192.168.1.200", Port: 8080}, "192.168.1.200")

	// 连接存活：保活刷新
	s.ReconcileInbound(map[string]bool{"192.168.1.200": true})
	if p := s.peers["nodeA"]; !p.Online {
		t.Fatal("expected live connection to keep peer online")
	}

	// 连接断开：beacon 条目离线交给广播心跳管理，不在此置离线
	s.ReconcileInbound(map[string]bool{})
	if p := s.peers["nodeA"]; !p.Online {
		t.Fatal("beacon entry offline must be managed by beacon heartbeat, not reconcile")
	}

	// 纯入站条目：连接断开立即离线
	s.RegisterInboundClient("c", "203.0.113.9:7000", "Mozilla/5.0 (iPhone)")
	s.ReconcileInbound(map[string]bool{})
	if p := s.peers["inbound-203.0.113.9"]; p.Online {
		t.Fatal("expected inbound entry offline when connection set empty")
	}
}

// TestDedupeBeaconRemovesStaleInbound 回归：beacon 更新同 IP 设备时，
// 必须清除被吸收的入站残留档案（外部终端 52749 之类的来源）。
func TestDedupeBeaconRemovesStaleInbound(t *testing.T) {
	s := NewService(8080, "192.168.1.100", DeviceCapabilities{})

	// 构造历史脏数据：beacon 档案 + 同 IP 的入站残留档案并存
	s.upsertBeacon(Beacon{ID: "nodeA", Name: "Mac", OS: "darwin", IP: "192.168.1.200", Port: 8080}, "192.168.1.200")
	s.peers["inbound-192.168.1.200"] = &DiscoveredPeer{
		ID: "inbound-192.168.1.200", Name: "外部终端 [192.168.1.200:52749]",
		OS: "web", IP: "192.168.1.200", Port: 8080,
		Target: "192.168.1.200:52749", LastSeen: time.Now(), Online: true, Source: SourceInbound,
	}

	s.upsertBeacon(Beacon{ID: "nodeA", Name: "Mac", OS: "darwin", IP: "192.168.1.200", Port: 8080}, "192.168.1.200")

	if len(s.peersList()) != 1 {
		t.Fatalf("expected stale inbound entry removed, entries: %+v", s.peersList())
	}
	if _, ok := s.peers["inbound-192.168.1.200"]; ok {
		t.Fatal("stale inbound entry still present")
	}
}

// TestClaimNodeIdentity 校验节点身份认领：入站档案与 beacon 档案并存时
// 以节点 ID 为权威身份归并为一条。
func TestClaimNodeIdentity(t *testing.T) {
	s := NewService(8080, "192.168.1.100", DeviceCapabilities{})

	// 入站档案先建（连接先于 beacon 到达）
	s.RegisterInboundClient("client-1", "192.168.1.200:5000", "Mozilla/5.0")
	// 同 IP 的 beacon（不同节点 ID——多网卡场景 beacon IP 与连接源 IP 一致时按 IP 归并，
	// 这里直接构造并存验证身份归并）
	s.upsertBeacon(Beacon{ID: "nodeA", Name: "出厂名", OS: "darwin", IP: "192.168.1.200", Port: 8080}, "192.168.1.200")

	// 连接方通过握手认领身份
	s.ClaimNodeIdentity("192.168.1.200", "nodeA", "客厅 Mac mini")

	if len(s.peersList()) != 1 {
		t.Fatalf("expected 1 entry after identity claim, got %+v", s.peersList())
	}
	// ID 归并策略保持既有条目 ID（映射/备注绑定不破坏），
	// 身份认领仅更新显示名并保活，等 beacon 到达后按 IP 自然归并
	if p := s.peers["inbound-192.168.1.200"]; p == nil || !p.Online || p.Name != "客厅 Mac mini" {
		t.Fatalf("expected inbound entry renamed and kept online, got %+v", p)
	}
}

// TestClaimNodeIdentityBeforeBeaconMultiNIC 跨网卡场景：入站先建且上报身份，后续 beacon 从另一网卡 IP 到达，必须去重
func TestClaimNodeIdentityBeforeBeaconMultiNIC(t *testing.T) {
	s := NewService(8080, "192.168.1.100", DeviceCapabilities{})

	// 1. 对端从网卡2 (10.0.0.50) 建立入站连接
	s.RegisterInboundClient("client-1", "10.0.0.50:5000", "Mozilla/5.0")
	// 2. 对端立即上报其 nodeID "nodeA"
	s.ClaimNodeIdentity("10.0.0.50", "nodeA", "客厅 Mac mini")

	// 3. 稍后，对端从网卡1 (192.168.1.50) 广播的 beacon 到达
	s.upsertBeacon(Beacon{ID: "nodeA", Name: "客厅 Mac mini", OS: "darwin", IP: "192.168.1.50", Port: 8080}, "192.168.1.50")

	// 必须去重为 1 个设备！
	peers := s.GetPeers()
	if len(peers) != 1 {
		t.Fatalf("expected 1 deduped peer, got %d: %+v", len(peers), peers)
	}
	if peers[0].Name != "客厅 Mac mini" {
		t.Fatalf("expected display name preserved, got %s", peers[0].Name)
	}
}

// TestClaimNodeIdentityAfterBeaconMultiNIC 跨网卡场景：beacon 先到达，后续入站从另一网卡 IP 建立并上报身份
func TestClaimNodeIdentityAfterBeaconMultiNIC(t *testing.T) {
	s := NewService(8080, "192.168.1.100", DeviceCapabilities{})

	// 1. 对端从网卡1 (192.168.1.50) 广播 beacon
	s.upsertBeacon(Beacon{ID: "nodeA", Name: "出厂名", OS: "darwin", IP: "192.168.1.50", Port: 8080}, "192.168.1.50")
	// 2. 对端从网卡2 (10.0.0.50) 建立入站连接
	s.RegisterInboundClient("client-1", "10.0.0.50:5000", "Mozilla/5.0")
	// 3. 对端握手上报其 nodeID "nodeA"
	s.ClaimNodeIdentity("10.0.0.50", "nodeA", "客厅 Mac mini")

	// 必须去重为 1 个设备！
	peers := s.GetPeers()
	if len(peers) != 1 {
		t.Fatalf("expected 1 deduped peer, got %d: %+v", len(peers), peers)
	}
	if peers[0].ID != "nodeA" {
		t.Fatalf("expected canonical nodeA peer, got %+v", peers[0])
	}
	if peers[0].Name != "客厅 Mac mini" {
		t.Fatalf("expected display name updated to claimed name, got %s", peers[0].Name)
	}
}

// TestManualPeerAbsorbedByClaimNodeIdentity 手动添加后，对端入站握手上报 nodeID 归并
func TestManualPeerAbsorbedByClaimNodeIdentity(t *testing.T) {
	s := NewService(8080, "192.168.1.100", DeviceCapabilities{})

	// 1. 手动添加对端
	m := s.AddManualPeer("192.168.1.50:8080", "我指定的电脑")
	if m == nil {
		t.Fatal("expected manual peer created")
	}

	// 2. 对端建立入站连接并上报身份
	s.RegisterInboundClient("client-1", "192.168.1.50:5000", "Mozilla/5.0")
	s.ClaimNodeIdentity("192.168.1.50", "nodeA", "对端自报的主机名")

	// 必须去重为 1 个设备，且保留手动属性与别名
	peers := s.GetPeers()
	if len(peers) != 1 {
		t.Fatalf("expected 1 deduped peer, got %d: %+v", len(peers), peers)
	}
	if !peers[0].IsManual {
		t.Fatal("expected manual flag preserved")
	}
	if peers[0].Alias != "我指定的电脑" {
		t.Fatalf("expected manual alias preserved, got %s", peers[0].Alias)
	}
}

// TestMultiNICReconcileKeepsOnline 跨网卡活跃连接应保持条目在线
func TestMultiNICReconcileKeepsOnline(t *testing.T) {
	s := NewService(8080, "192.168.1.100", DeviceCapabilities{})

	// 1. 网卡1 广播 beacon 形成权威条目
	s.upsertBeacon(Beacon{ID: "nodeA", Name: "Mac", OS: "darwin", IP: "192.168.1.50", Port: 8080}, "192.168.1.50")
	// 2. 网卡2 (10.0.0.50) 建立入站连接并认领身份
	s.RegisterInboundClient("client-1", "10.0.0.50:5000", "Mozilla/5.0")
	s.ClaimNodeIdentity("10.0.0.50", "nodeA", "Mac")

	// 3. 校准在线状态：当前仅 10.0.0.50 上有活跃连接
	s.ReconcileInbound(map[string]bool{"10.0.0.50": true})

	peers := s.GetPeers()
	if len(peers) != 1 {
		t.Fatalf("expected 1 peer, got %d: %+v", len(peers), peers)
	}
	if !peers[0].Online {
		t.Fatal("expected peer kept online by active connection on secondary NIC")
	}
}

// TestAddManualPeerBareIP 回归手动添加裸 IP：此前实现以是否含冒号判断
// 是否已带端口，裸 IPv6 一律走 SplitHostPort 而必然失败，与裸 IPv4
// 自动补默认端口的行为不一致。
func TestAddManualPeerBareIP(t *testing.T) {
	s := NewService(8080, "192.168.1.100", DeviceCapabilities{})

	// 裸回环 IPv6（含带括号形式）：必须被拒，且应是走到「拒绝本机地址」
	// 而非解析失败——下面的公网裸 IPv6 能成功入库，证明纯 IP 已解析并
	// 通过端口/IP 校验到达本机校验；两者均返回 nil 且不入表。
	if p := s.AddManualPeer("::1", "Self"); p != nil {
		t.Fatalf("expected bare ::1 rejected as local, got %+v", p)
	}
	if p := s.AddManualPeer("[::1]", "Self"); p != nil {
		t.Fatalf("expected bracketed bare [::1] rejected as local, got %+v", p)
	}
	if peers := s.GetPeers(); len(peers) != 0 {
		t.Fatalf("expected no peer after rejecting loopback, got %+v", peers)
	}

	// 公网裸 IPv6：按协议族补默认端口并加方括号后入库。
	p := s.AddManualPeer("2001:db8::1", "外部 IPv6")
	if p == nil {
		t.Fatal("expected bare public IPv6 manual peer")
	}
	if p.Target != "[2001:db8::1]:8080" {
		t.Fatalf("expected target [2001:db8::1]:8080, got %s", p.Target)
	}
	if p.IP != "2001:db8::1" || p.Port != 8080 {
		t.Fatalf("expected ip/port 2001:db8::1/8080, got %s/%d", p.IP, p.Port)
	}

	// 裸 IPv4 既有路径不回归：自动补默认端口。
	p4 := s.AddManualPeer("192.168.1.105", "裸 IPv4")
	if p4 == nil || p4.Target != "192.168.1.105:8080" {
		t.Fatalf("expected bare IPv4 target 192.168.1.105:8080, got %+v", p4)
	}

	// host:port 既有路径不回归（IPv4 与带方括号 IPv6 各一，端口原样保留）。
	p4p := s.AddManualPeer("192.168.1.106:9999", "IPv4 带端口")
	if p4p == nil || p4p.Target != "192.168.1.106:9999" || p4p.Port != 9999 {
		t.Fatalf("expected IPv4 host:port preserved, got %+v", p4p)
	}
	p6p := s.AddManualPeer("[2001:db8::2]:9999", "IPv6 带端口")
	if p6p == nil || p6p.Target != "[2001:db8::2]:9999" || p6p.IP != "2001:db8::2" || p6p.Port != 9999 {
		t.Fatalf("expected bracketed IPv6 host:port preserved, got %+v", p6p)
	}

	// 端口范围校验沿用既有语义，不因裸 IP 修复而放宽。
	if p := s.AddManualPeer("[2001:db8::3]:0", "Bad"); p != nil {
		t.Fatalf("expected port 0 rejected, got %+v", p)
	}
	if p := s.AddManualPeer("[2001:db8::3]:70000", "Bad"); p != nil {
		t.Fatalf("expected port 70000 rejected, got %+v", p)
	}
}
