package mouse

import (
	"math"
	"sync"
	"time"
)

// DisplayBounds 是虚拟桌面（全部显示器并集）的包围盒，平台无关表示。
// X/Y 为虚拟桌面左上角在系统全局坐标中的位置：副屏在主屏左侧/上方时 X/Y
// 可为负（Windows SM_XVIRTUALSCREEN/SM_YVIRTUALSCREEN、macOS CGDisplayBounds
// 并集原点均为此语义）；W/H 为虚拟桌面总宽高。单屏时退化为 (0,0,主屏宽,主屏高)，
// 与改前主屏语义逐值一致。W 或 H <= 0 表示取数失败（非法 bounds），各函数据此走安全路径。
type DisplayBounds struct {
	X float64
	Y float64
	W float64
	H float64
}

// valid 报告 bounds 是否可用于归一化/反归一化（宽高均为正）。
func (b DisplayBounds) valid() bool {
	return b.W > 0 && b.H > 0
}

// clamp01 将归一化坐标钳制到 [0,1]：NaN、负数归 0，超过 1 归 1。
// 副屏物理坐标换算后落在虚拟桌面之外（竞态下超出边界）时不得产生 <0 或 >1 的归一化值。
func clamp01(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// normalizeToVirtual 把全局物理坐标归一化到虚拟桌面 [0,1] 区间。
// bounds 非法时返回 (0,0)（与改前「留零不除零」的保守行为一致）。
func normalizeToVirtual(rawX, rawY float64, b DisplayBounds) (float64, float64) {
	if !b.valid() {
		return 0, 0
	}
	return clamp01((rawX - b.X) / b.W), clamp01((rawY - b.Y) / b.H)
}

// —— 虚拟 bounds 短 TTL 缓存 ——
//
// 平台查询（macOS CGGetActiveDisplayList + N×CGDisplayBounds，实测约 32µs/次）
// 曾位于每条鼠标事件路径：采集侧 fillMouseEventGeometry 每事件一次、注入侧
// SimulateAbsolute 每事件一次。1000Hz 游戏鼠标下约 3% 单核常驻，与本项目
// 「空闲零空转、与游戏共存」约束冲突。故在平台无关层加一层缓存（见下）。
//
// TTL 500ms 的依据：显示器排列变化是用户级低频动作（插拔/改分辨率，秒级以上），
// 500ms 陈旧期内最坏表现是——中途改排列时，采集归一化与注入落点最多 500ms
// 仍按旧 bounds 换算（可能短暂钳制到边界/偏移），过期后自动纠正、无需订阅配置
// 变化事件（CGDisplayRegisterReconfigurationCallback 涉及回调线程与生命周期，
// 超出本次范围）。期间省去每事件约 32µs 的平台查询。
//
// 查询失败（非法 bounds）同样缓存一个 TTL：持续性失败下按事件频率重试纯烧 CPU，
// 瞬时失败最迟 500ms 后恢复；上层仍按非法 bounds 走保守路径，语义不变。
// TTL <=0 表示不缓存（每次真查），仅作测试证伪/兜底开关。

// virtualBoundsTTL 缓存存活时长（包级变量，测试可改写）。
var virtualBoundsTTL = 500 * time.Millisecond

var (
	virtualBoundsMu      sync.RWMutex         // 读路径只取 RLock：命中缓存无写锁争用，纳秒级
	virtualBoundsCache   DisplayBounds        // 上次查询结果（含非法值，见上失败缓存决策）
	virtualBoundsExpiry  time.Time            // time.Now() 到期时刻（含单调时钟读数）
	virtualBoundsCached  bool                 // 是否已有一次真查结果（区分「从未查询」与「缓存了零值」）
	queryVirtualBoundsFn = queryVirtualBounds // 平台真查入口；测试可替换为计数桩
)

// getVirtualBounds 返回虚拟桌面 bounds，优先命中短 TTL 缓存。
// 首次调用必真查一次（不返回零值占位）；并发下仅一 goroutine 真查，其余等锁后读缓存。
func getVirtualBounds() DisplayBounds {
	now := time.Now()
	virtualBoundsMu.RLock()
	if virtualBoundsCached && now.Before(virtualBoundsExpiry) {
		b := virtualBoundsCache
		virtualBoundsMu.RUnlock()
		return b
	}
	virtualBoundsMu.RUnlock()

	virtualBoundsMu.Lock()
	defer virtualBoundsMu.Unlock()
	// 双重检查：等锁期间可能已有别的 goroutine 刷新过缓存。
	now = time.Now()
	if virtualBoundsCached && now.Before(virtualBoundsExpiry) {
		return virtualBoundsCache
	}
	b := queryVirtualBoundsFn()
	virtualBoundsCache = b
	virtualBoundsCached = true
	virtualBoundsExpiry = now.Add(virtualBoundsTTL)
	return b
}

// denormalizeFromVirtual 把 [0,1] 归一化坐标还原为全局物理坐标，
// 输入先钳制到 [0,1]。bounds 非法时返回原点 (b.X, b.Y) 这一安全有限值。
func denormalizeFromVirtual(nx, ny float64, b DisplayBounds) (float64, float64) {
	if !b.valid() {
		return b.X, b.Y
	}
	return b.X + clamp01(nx)*b.W, b.Y + clamp01(ny)*b.H
}
