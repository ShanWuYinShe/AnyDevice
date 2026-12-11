//go:build darwin

package keyboard

import "testing"

// TestSimulateKeyUnknownIgnored 未知键名不得污染模拟状态：先校验后记账，
// 未知键按下/抬起均直接返回（不写 activeKeys、不动 activeFlags，
// 且不走任何 C 注入路径）。此前先记账后校验，未知键按下会残留在
// activeKeys 直到对端抬起或 ReleaseAll（与 Windows 实现不一致）。
// 本测试只调用未知键路径：该路径在注入前返回，不向本机合成任何键事件。
//
// 断言必须分两段、且第一段在「只 down、不 up」时立即执行：旧实现
// 先记账、抬起时 delete，若 down+up 都做完才断言，污染会被 up 抹掉
// 而产生假绿（已实测证伪）。
func TestSimulateKeyUnknownIgnored(t *testing.T) {
	unknownKey := "AnyDevice不存在的键名"

	simMu.Lock()
	clear(activeKeys)
	activeFlags = 0
	simMu.Unlock()

	// 只按下、暂不抬起，立刻断言：先记账后校验的旧实现此刻已把未知键
	// 写入 activeKeys，必须在此失败。
	SimulateKey(unknownKey, true)
	simMu.Lock()
	pollutedAfterDown := activeKeys[unknownKey]
	keysAfterDown := len(activeKeys)
	flagsAfterDown := activeFlags
	simMu.Unlock()
	if pollutedAfterDown || keysAfterDown != 0 {
		t.Fatalf("未知键按下后不得写入 activeKeys，实际含键=%v 总数=%d", pollutedAfterDown, keysAfterDown)
	}
	if flagsAfterDown != 0 {
		t.Fatalf("未知键按下不得改变 activeFlags，实际 %#x", flagsAfterDown)
	}

	// 抬起后状态同样应干净（未知键抬起不应产生任何记账副作用）。
	SimulateKey(unknownKey, false)
	simMu.Lock()
	defer simMu.Unlock()
	if activeKeys[unknownKey] || len(activeKeys) != 0 {
		t.Fatalf("未知键抬起后 activeKeys 应为空，实际 %v", activeKeys)
	}
	if activeFlags != 0 {
		t.Fatalf("未知键抬起不得改变 activeFlags，实际 %#x", activeFlags)
	}
}

// TestModifierKeysInDarwinKeyMap 守卫：modifierFlagByName 的全部键名必须
// 同时存在于 darwinKeyMap。SimulateKey 先校验后记账依赖此前提——
// 否则合法修饰键会被存在性校验提前返回、修饰位永不更新。
func TestModifierKeysInDarwinKeyMap(t *testing.T) {
	for name := range modifierFlagByName {
		if _, ok := darwinKeyMap[name]; !ok {
			t.Errorf("修饰键 %q 不在 darwinKeyMap 中，先校验后记账会漏更新其修饰位", name)
		}
	}
}
