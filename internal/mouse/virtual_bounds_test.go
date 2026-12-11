package mouse

import (
	"encoding/json"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fptr(v float64) *float64 { return &v }

func approxEq(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("%s: got %v, want %v", name, got, want)
	}
}

// TestNormalizeToVirtual 表驱动：覆盖单屏、左右/上下副屏、混合 DPI、钳制与非法 bounds。
func TestNormalizeToVirtual(t *testing.T) {
	cases := []struct {
		name   string
		b      DisplayBounds
		rawX   float64
		rawY   float64
		wantNX float64
		wantNY float64
	}{
		{"单屏中心", DisplayBounds{0, 0, 1920, 1080}, 960, 540, 0.5, 0.5},
		{"单屏原点角", DisplayBounds{0, 0, 1920, 1080}, 0, 0, 0, 0},
		{"单屏远端角", DisplayBounds{0, 0, 1920, 1080}, 1920, 1080, 1, 1},
		{"左副屏负原点中心偏", DisplayBounds{-1920, 0, 3840, 1080}, -960, 540, 0.25, 0.5},
		{"左副屏最左", DisplayBounds{-1920, 0, 3840, 1080}, -1920, 0, 0, 0},
		{"左副屏并集右界", DisplayBounds{-1920, 0, 3840, 1080}, 1920, 540, 1, 0.5},
		{"右副屏", DisplayBounds{0, 0, 3840, 1080}, 2880, 540, 0.75, 0.5},
		{"上方副屏负Y", DisplayBounds{0, -1080, 1920, 2160}, 960, -540, 0.5, 0.25},
		{"下方副屏", DisplayBounds{0, 0, 1920, 2160}, 960, 1620, 0.5, 0.75},
		{"混合DPI右", DisplayBounds{0, 0, 4480, 1440}, 3200, 720, 3200.0 / 4480.0, 0.5},
		{"混合DPI左", DisplayBounds{-1920, 0, 4480, 1440}, -960, 900, 960.0 / 4480.0, 0.625},
		{"钳制左下越界", DisplayBounds{0, 0, 1920, 1080}, -5000, -100, 0, 0},
		{"钳制右上越界", DisplayBounds{0, 0, 1920, 1080}, 99999, 99999, 1, 1},
		{"负原点钳制到0", DisplayBounds{-1920, 0, 3840, 1080}, -5000, 540, 0, 0.5},
		{"非法W=0", DisplayBounds{0, 0, 0, 1080}, 100, 100, 0, 0},
		{"非法H=0", DisplayBounds{10, 20, 1920, 0}, 100, 100, 0, 0},
		{"非法负尺寸", DisplayBounds{0, 0, -5, -1}, 100, 100, 0, 0},
	}
	for _, c := range cases {
		nx, ny := normalizeToVirtual(c.rawX, c.rawY, c.b)
		approxEq(t, c.name+" nx", nx, c.wantNX)
		approxEq(t, c.name+" ny", ny, c.wantNY)
	}
}

// TestDenormalizeFromVirtual 表驱动：归一化坐标还原虚拟桌面物理坐标（含负原点与钳制）。
func TestDenormalizeFromVirtual(t *testing.T) {
	cases := []struct {
		name  string
		b     DisplayBounds
		nx    float64
		ny    float64
		wantX float64
		wantY float64
	}{
		{"单屏中心", DisplayBounds{0, 0, 1920, 1080}, 0.5, 0.5, 960, 540},
		{"左副屏负坐标", DisplayBounds{-1920, 0, 3840, 1080}, 0.25, 0.5, -960, 540},
		{"右副屏", DisplayBounds{0, 0, 3840, 1080}, 0.75, 0.5, 2880, 540},
		{"上方副屏负Y", DisplayBounds{0, -1080, 1920, 2160}, 0.5, 0.25, 960, -540},
		{"输入钳制", DisplayBounds{0, 0, 1920, 1080}, -0.5, 1.5, 0, 1080},
		{"负原点输入钳制", DisplayBounds{-1920, 0, 3840, 1080}, -1, 2, -1920, 1080},
		{"非法W=0返回原点", DisplayBounds{5, 7, 0, 1080}, 0.5, 0.5, 5, 7},
		{"非法H负返回原点", DisplayBounds{5, 7, 1920, -1}, 0.5, 0.5, 5, 7},
	}
	for _, c := range cases {
		rx, ry := denormalizeFromVirtual(c.nx, c.ny, c.b)
		approxEq(t, c.name+" rawX", rx, c.wantX)
		approxEq(t, c.name+" rawY", ry, c.wantY)
	}
}

// TestVirtualNormalizeRoundTrip 多屏 bounds 下 normalize→denormalize、denormalize→normalize 往返可逆。
func TestVirtualNormalizeRoundTrip(t *testing.T) {
	boundsList := []DisplayBounds{
		{0, 0, 1920, 1080},
		{-1920, 0, 3840, 1080},
		{0, 0, 3840, 1080},
		{0, -1080, 1920, 2160},
		{-1920, -1440, 4480, 2520},
	}
	for _, b := range boundsList {
		for _, frac := range [][2]float64{{0, 0}, {0.25, 0.5}, {0.5, 0.5}, {0.75, 1}, {1, 0.125}} {
			rx, ry := denormalizeFromVirtual(frac[0], frac[1], b)
			nx, ny := normalizeToVirtual(rx, ry, b)
			approxEq(t, "roundtrip nx", nx, frac[0])
			approxEq(t, "roundtrip ny", ny, frac[1])
			// 物理坐标方向往返：取内部点再还原
			px, py := b.X+b.W*0.3, b.Y+b.H*0.7
			mnx, mny := normalizeToVirtual(px, py, b)
			bx, by := denormalizeFromVirtual(mnx, mny, b)
			approxEq(t, "roundtrip rawX", bx, px)
			approxEq(t, "roundtrip rawY", by, py)
		}
	}
}

// TestNormalizeSingleScreenRegression 单屏回归：与旧公式 RawX/screenW 逐值一致（极小 epsilon）。
// 旧公式即改前 fillMouseEventGeometry 的 float64(RawX)/float64(screenW)、
// SimulateAbsolute 的 normX*W，两者互为逆运算，单屏 bounds (0,0,w,h) 必须等价。
func TestNormalizeSingleScreenRegression(t *testing.T) {
	b := DisplayBounds{0, 0, 1920, 1080}
	for _, p := range [][2]int{{0, 0}, {1, 1}, {960, 540}, {1234, 876}, {1919, 1079}, {1920, 1080}} {
		oldNX := float64(p[0]) / 1920
		oldNY := float64(p[1]) / 1080
		nx, ny := normalizeToVirtual(float64(p[0]), float64(p[1]), b)
		if math.Abs(nx-oldNX) > 1e-12 || math.Abs(ny-oldNY) > 1e-12 {
			t.Fatalf("单屏归一化偏离旧公式: pos=%v new=(%v,%v) old=(%v,%v)", p, nx, ny, oldNX, oldNY)
		}
		rx, ry := denormalizeFromVirtual(oldNX, oldNY, b)
		if math.Abs(rx-oldNX*1920) > 1e-9 || math.Abs(ry-oldNY*1080) > 1e-9 {
			t.Fatalf("单屏反归一化偏离旧公式 norm*W: pos=%v got=(%v,%v)", p, rx, ry)
		}
	}
}

// TestFillMouseEventGeometryVirtual 验证发送端按虚拟 bounds 补全字段：原点指针、
// 虚拟尺寸与归一化坐标；非法 bounds 保持零值（不除零、不伪造原点）。
func TestFillMouseEventGeometryVirtual(t *testing.T) {
	evt := MouseEvent{Action: "move", RawX: -960, RawY: 540}
	fillMouseEventGeometry(&evt, DisplayBounds{-1920, 0, 3840, 1080})
	if evt.X != 0.25 || evt.Y != 0.5 {
		t.Fatalf("虚拟归一化错误: X=%v Y=%v, want 0.25/0.5", evt.X, evt.Y)
	}
	if evt.ScreenWidth != 3840 || evt.ScreenHeight != 1080 {
		t.Fatalf("虚拟尺寸未补全: %d/%d", evt.ScreenWidth, evt.ScreenHeight)
	}
	if evt.ScreenX == nil || *evt.ScreenX != -1920 || evt.ScreenY == nil || *evt.ScreenY != 0 {
		t.Fatalf("虚拟原点未补全: %v/%v", evt.ScreenX, evt.ScreenY)
	}

	// 非法 bounds：几何字段保持零值，指针保持 nil（对端按旧版处理）
	evt2 := MouseEvent{Action: "up", RawX: 100, RawY: 100}
	fillMouseEventGeometry(&evt2, DisplayBounds{0, 0, 0, 0})
	if evt2.X != 0 || evt2.Y != 0 || evt2.ScreenWidth != 0 || evt2.ScreenX != nil || evt2.ScreenY != nil {
		t.Fatalf("非法 bounds 应保持零值: %+v", evt2)
	}
}

// TestVirtualOriginJSONCompat 协议兼容：指针字段保证「原点 0」与「旧版缺字段」可区分;
// 旧版 JSON（无 screen_x/screen_y）反序列化后 VirtualBounds() 必须报 ok=false。
func TestVirtualOriginJSONCompat(t *testing.T) {
	// 新版、原点为负：字段出现在 JSON 中
	ev := MouseEvent{Action: "move", X: 0.25, Y: 0.5, ScreenX: fptr(-1920), ScreenY: fptr(0), ScreenWidth: 3840, ScreenHeight: 1080}
	data, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"screen_x":-1920`) || !strings.Contains(string(data), `"screen_y":0`) {
		t.Fatalf("新版 JSON 缺虚拟原点字段: %s", data)
	}
	var parsed MouseEvent
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatal(err)
	}
	b, ok := parsed.VirtualBounds()
	if !ok || b.X != -1920 || b.Y != 0 || b.W != 3840 || b.H != 1080 {
		t.Fatalf("VirtualBounds 解析错误: %+v ok=%v", b, ok)
	}

	// 新版单屏：原点恰为 (0,0)。omitempty+float64 会吞掉 0 值与旧版无法区分，
	// 指针方案下非 nil 指针序列化为 0 且字段存在，必须能区分。
	ev0 := MouseEvent{Action: "move", X: 0.5, Y: 0.5, ScreenX: fptr(0), ScreenY: fptr(0), ScreenWidth: 1920, ScreenHeight: 1080}
	data0, _ := json.Marshal(ev0)
	if !strings.Contains(string(data0), `"screen_x":0`) {
		t.Fatalf("原点为 0 的新版 JSON 应保留 screen_x:0: %s", data0)
	}
	var parsed0 MouseEvent
	if err := json.Unmarshal(data0, &parsed0); err != nil {
		t.Fatal(err)
	}
	b0, ok0 := parsed0.VirtualBounds()
	if !ok0 || b0.X != 0 || b0.Y != 0 || b0.W != 1920 {
		t.Fatalf("原点为 0 应识别为新版虚拟桌面: %+v ok=%v", b0, ok0)
	}

	// 旧版对端：JSON 无 screen_x/screen_y，识别为旧版（接收端走主屏兼容路径）
	oldJSON := []byte(`{"type":"mouse","action":"move","x":0.5,"y":0.5,"raw_x":960,"raw_y":540,"screen_w":1920,"screen_h":1080}`)
	var oldEv MouseEvent
	if err := json.Unmarshal(oldJSON, &oldEv); err != nil {
		t.Fatal(err)
	}
	if _, ok := oldEv.VirtualBounds(); ok {
		t.Fatalf("旧版事件不应识别为虚拟桌面: screen_x=%v", oldEv.ScreenX)
	}

	// 畸形对端只发一半原点：同样不得识别为新版
	partial := []byte(`{"type":"mouse","action":"move","x":0.5,"screen_x":-1920,"screen_w":3840,"screen_h":1080}`)
	var partEv MouseEvent
	if err := json.Unmarshal(partial, &partEv); err != nil {
		t.Fatal(err)
	}
	if _, ok := partEv.VirtualBounds(); ok {
		t.Fatalf("只有 screen_x 的半截原点不应识别为新版")
	}
}

// BenchmarkGetVirtualBounds 量 getVirtualBounds 单次成本：改前每次走平台查询
// （macOS 约 31.7µs/op），加 TTL 缓存后命中读锁路径应降至纳秒级。
func BenchmarkGetVirtualBounds(b *testing.B) {
	_ = getVirtualBounds() // 预热（缓存实现下使计时段全走命中路径）
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = getVirtualBounds()
	}
}

func resetVirtualBoundsCacheForTest() {
	virtualBoundsMu.Lock()
	virtualBoundsCache = DisplayBounds{}
	virtualBoundsExpiry = time.Time{}
	virtualBoundsCached = false
	virtualBoundsMu.Unlock()
}

// TestVirtualBoundsCache 证明 TTL 缓存生效：TTL 内 N 次调用（31.7µs 的平台查询被
// 计数桩替换）只触发 1 次真查；过期后恰再查 1 次；TTL=0 时每次真查；
// 查询失败结果同样缓存一个 TTL（设计决策见 virtual_bounds.go 注释）。
func TestVirtualBoundsCache(t *testing.T) {
	oldTTL, oldFn := virtualBoundsTTL, queryVirtualBoundsFn
	defer func() {
		virtualBoundsTTL = oldTTL
		queryVirtualBoundsFn = oldFn
		resetVirtualBoundsCacheForTest()
	}()

	var queries atomic.Int32
	queryVirtualBoundsFn = func() DisplayBounds {
		queries.Add(1)
		return DisplayBounds{-1920, 0, 3840, 1080}
	}
	virtualBoundsTTL = time.Hour
	resetVirtualBoundsCacheForTest()

	// 首次调用必须真查一次，不返回零值占位
	b := getVirtualBounds()
	if b.X != -1920 || b.W != 3840 {
		t.Fatalf("首次调用应返回真查结果: %+v", b)
	}
	if got := queries.Load(); got != 1 {
		t.Fatalf("首次调用应真查 1 次, got %d", got)
	}

	// TTL 内多次调用只查 1 次
	for i := 0; i < 100; i++ {
		_ = getVirtualBounds()
	}
	if got := queries.Load(); got != 1 {
		t.Fatalf("TTL 内应只真查 1 次, got %d（缓存未生效）", got)
	}

	// 并发读路径同样只查 1 次（读写锁语义 + race 检测下验证）
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				_ = getVirtualBounds()
			}
		}()
	}
	wg.Wait()
	if got := queries.Load(); got != 1 {
		t.Fatalf("并发调用 TTL 内应只真查 1 次, got %d", got)
	}

	// 过期后恰再触发 1 次真查并刷新缓存
	virtualBoundsMu.Lock()
	virtualBoundsExpiry = time.Now().Add(-time.Second)
	virtualBoundsMu.Unlock()
	_ = getVirtualBounds()
	if got := queries.Load(); got != 2 {
		t.Fatalf("过期后应再真查 1 次（共 2 次）, got %d", got)
	}
	_ = getVirtualBounds()
	if got := queries.Load(); got != 2 {
		t.Fatalf("刷新后 TTL 内不应再真查, got %d", got)
	}

	// TTL=0 不缓存：每次调用都真查（证伪基准点）
	virtualBoundsTTL = 0
	resetVirtualBoundsCacheForTest()
	queries.Store(0)
	for i := 0; i < 5; i++ {
		_ = getVirtualBounds()
	}
	if got := queries.Load(); got != 5 {
		t.Fatalf("TTL=0 应每次真查（5 次）, got %d", got)
	}

	// 查询失败（非法 bounds）同样缓存一个 TTL，不按事件频率重试
	queryVirtualBoundsFn = func() DisplayBounds {
		queries.Add(1)
		return DisplayBounds{}
	}
	virtualBoundsTTL = time.Hour
	resetVirtualBoundsCacheForTest()
	queries.Store(0)
	for i := 0; i < 3; i++ {
		if got := getVirtualBounds(); got.valid() {
			t.Fatalf("失败结果应为非法 bounds: %+v", got)
		}
	}
	if got := queries.Load(); got != 1 {
		t.Fatalf("失败结果应在 TTL 内只真查 1 次, got %d", got)
	}
}
