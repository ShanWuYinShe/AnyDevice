//go:build windows

package audio

import (
	"encoding/binary"
	"testing"
	"unsafe"
)

// buildWaveFormatExtensible 按 Win32 的**字节布局**构造一段 WAVEFORMATEXTENSIBLE，
// 而不是先填 Go 结构体再取地址。
//
// 这正是回归点：waveFormatEx 结构体逻辑长度 18 字节，但 Go 会按 uint32 对齐补到 20，
// 只要用 unsafe.Sizeof 推算扩展区偏移就会偏 2 字节，SubFormat GUID 读错，
// float 设备被判成 int32（现象是采集到垃圾样点/近乎无声）。
func buildWaveFormatExtensible(subFormatData1 uint32, cbSize uint16) []byte {
	buf := make([]byte, 18+22)
	binary.LittleEndian.PutUint16(buf[0:], waveFormatExtensible) // FormatTag
	binary.LittleEndian.PutUint16(buf[2:], 2)                    // Channels
	binary.LittleEndian.PutUint32(buf[4:], 48000)                // SamplesPerSec
	binary.LittleEndian.PutUint32(buf[8:], 48000*2*4)            // AvgBytesPerSec
	binary.LittleEndian.PutUint16(buf[12:], 8)                   // BlockAlign
	binary.LittleEndian.PutUint16(buf[14:], 32)                  // BitsPerSample
	binary.LittleEndian.PutUint16(buf[16:], cbSize)              // CbSize
	// 扩展区（紧接 18 字节之后）
	binary.LittleEndian.PutUint16(buf[18:], 32)                            // wValidBitsPerSample
	binary.LittleEndian.PutUint32(buf[20:], 3)                             // dwChannelMask（FL|FR）
	binary.LittleEndian.PutUint32(buf[24:], subFormatData1)                // SubFormat.Data1
	binary.LittleEndian.PutUint16(buf[28:], 0x0000)                        // SubFormat.Data2
	binary.LittleEndian.PutUint16(buf[30:], 0x0010)                        // SubFormat.Data3
	copy(buf[32:], []byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}) // Data4
	return buf
}

func parseFormatFromBytes(t *testing.T, raw []byte) (*wasapiCapture, error) {
	t.Helper()
	w := &wasapiCapture{}
	return w, w.parseFormat((*waveFormatEx)(unsafe.Pointer(&raw[0])))
}

// TestParseFormatExtensibleFloat 是 SubFormat 偏移计算的回归测试：
// IEEE_FLOAT 的 Data1 = 3，必须被识别成 float，否则按 int32 解释 float32 位模式。
func TestParseFormatExtensibleFloat(t *testing.T) {
	raw := buildWaveFormatExtensible(3, 22) // KSDATAFORMAT_SUBTYPE_IEEE_FLOAT
	w, err := parseFormatFromBytes(t, raw)
	if err != nil {
		t.Fatalf("parseFormat 报错: %v", err)
	}
	if !w.srcIsFloat {
		t.Fatal("extensible IEEE_FLOAT 未被识别为 float：SubFormat GUID 偏移错误，" +
			"采到的 float32 会按 int32 解释成垃圾样点")
	}
	if w.srcChannels != 2 || w.srcRate != 48000 || w.srcBits != 32 {
		t.Fatalf("基础字段解析错误: channels=%d rate=%d bits=%d", w.srcChannels, w.srcRate, w.srcBits)
	}
}

// TestParseFormatExtensiblePCM 覆盖另一侧：PCM 的 Data1 = 1，不能被误判成 float。
func TestParseFormatExtensiblePCM(t *testing.T) {
	raw := buildWaveFormatExtensible(1, 22) // KSDATAFORMAT_SUBTYPE_PCM
	w, err := parseFormatFromBytes(t, raw)
	if err != nil {
		t.Fatalf("parseFormat 报错: %v", err)
	}
	if w.srcIsFloat {
		t.Fatal("extensible PCM 被误判为 float")
	}
}

// TestParseFormatExtensibleBadCbSize 校验扩展长度下限：cbSize<22 说明不是合法
// 的 WAVEFORMATEXTENSIBLE，必须报错回退，而不是读越界内存。
func TestParseFormatExtensibleBadCbSize(t *testing.T) {
	raw := buildWaveFormatExtensible(3, 21)
	if _, err := parseFormatFromBytes(t, raw); err == nil {
		t.Fatal("cbSize=21 应被拒绝")
	}
}
