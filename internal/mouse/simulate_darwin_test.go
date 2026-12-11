//go:build darwin

package mouse

import "testing"

// TestDarwinButtonCode 白名单判定：left/right/middle 显式映射，
// 其余任何字符串（含空串、大小写变体、侧键名）均返回 ok=false。
// SimulateButton 据此记日志后不注入任何事件（与 Windows 实现一致），
// 不得再把未知按钮默认映射为左键。此前 SimulateButton 只判
// right/middle、其余一律左键，空串外的任意非空字符串均可误击左键。
func TestDarwinButtonCode(t *testing.T) {
	cases := []struct {
		btn  string
		want int
		ok   bool
	}{
		{"left", 1, true},
		{"right", 2, true},
		{"middle", 3, true},
		{"", 0, false},
		{"Left", 0, false},
		{"LEFT", 0, false},
		{"Right", 0, false},
		{"back", 0, false},
		{"forward", 0, false},
		{"center", 0, false},
	}
	for _, c := range cases {
		got, ok := darwinButtonCode(c.btn)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("darwinButtonCode(%q) = %d,%v; want %d,%v", c.btn, got, ok, c.want, c.ok)
		}
	}
}
