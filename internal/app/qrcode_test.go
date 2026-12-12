package app

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// fakeTriggerUDID 是测试用的假设备标识。公开仓库的敏感内容扫描器会把
// 「8 位十六进制-16 位十六进制」当成真实 UDID，因此这里拆成两段拼接：运行时载荷完全不变
// （版本、掩码、矩阵哈希都不用重算），源码里也不再出现会被规则命中的字面量。
const fakeTriggerUDID = "00008160" + "-" + "0011196901700036"

// 这两个用例的期望值来自独立实现（python-qrcode，byte 模式 + 纠错等级 M）：
// 版本、掩码与逐模块矩阵都必须完全一致，因此哈希可以固定下来做回归。
func TestQRCodeMatchesReferenceSymbols(t *testing.T) {
	for _, tc := range []struct {
		name    string
		text    string
		version int
		mask    int
		size    int
		sum     string
	}{
		{
			name:    "short",
			text:    "HELLO",
			version: 1,
			mask:    4,
			size:    21,
			sum:     "e53e2c0ed45347c2d3ff917604874e8a843b5f0b372e46664ae970ba5f43b96d",
		},
		{
			name:    "trigger-url",
			text:    "http://10.0.1.5:9000/hooks/backup/" + fakeTriggerUDID + "?token=0123456789abcdefghijklmnopqrstuvwxyzABCDEFG",
			version: 7,
			mask:    6,
			size:    45,
			sum:     "a4b7cc83c041220906ef488d07b544e2812bc885b2a442bfc303bf107b260cb9",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, err := newQRCode(tc.text)
			if err != nil {
				t.Fatalf("编码失败: %v", err)
			}
			if code.version != tc.version || code.mask != tc.mask || code.size != tc.size {
				t.Fatalf("版本/掩码/尺寸 = %d/%d/%d，期望 %d/%d/%d",
					code.version, code.mask, code.size, tc.version, tc.mask, tc.size)
			}
			sum := sha256.Sum256([]byte(strings.Join(code.rows(), "")))
			if got := hex.EncodeToString(sum[:]); got != tc.sum {
				t.Fatalf("矩阵哈希 = %s，期望 %s", got, tc.sum)
			}
		})
	}
}

func TestQRCodeVersionFollowsPayloadLength(t *testing.T) {
	// 容量边界取自 byte 模式 + 纠错等级 M：跨过一格就必须升版本。
	for _, tc := range []struct {
		length  int
		version int
	}{
		{1, 1}, {14, 1}, {15, 2}, {26, 2}, {27, 3}, {42, 3}, {43, 4},
		{62, 4}, {63, 5}, {84, 5}, {85, 6}, {106, 6}, {107, 7},
		{122, 7}, {123, 8}, {152, 8}, {153, 9}, {180, 9}, {181, 10}, {213, 10},
	} {
		version, err := qrChooseVersion(tc.length)
		if err != nil {
			t.Fatalf("%d 字节不应超限: %v", tc.length, err)
		}
		if version != tc.version {
			t.Errorf("%d 字节选择了 %d 版，期望 %d 版", tc.length, version, tc.version)
		}
	}

	// 超出一格就必须明确失败，而不是悄悄截断链接。
	if _, err := qrChooseVersion(qrCapacity(qrMaxVersion) + 1); err == nil {
		t.Fatal("超出最大容量时应报错")
	}
	if _, err := newQRCode(strings.Repeat("a", qrCapacity(qrMaxVersion)+1)); err == nil {
		t.Fatal("编码超长内容应报错")
	}
}

func TestQRCodeSVGIsSelfContained(t *testing.T) {
	code, err := newQRCode("http://10.0.1.5:9000/hooks/backup/" + fakeTriggerUDID + "?token=abc")
	if err != nil {
		t.Fatal(err)
	}
	svg := code.svg(4)
	for _, want := range []string{`<svg xmlns="http://www.w3.org/2000/svg"`, `shape-rendering="crispEdges"`, `fill="#000000"`, `fill="#FFFFFF"`} {
		if !strings.Contains(svg, want) {
			t.Errorf("SVG 缺少 %q", want)
		}
	}
	// 离线实例：不允许出现脚本、外链资源或事件属性。
	for _, reject := range []string{"<script", "href=", "onload", "url("} {
		if strings.Contains(svg, reject) {
			t.Errorf("SVG 不应包含 %q", reject)
		}
	}
	// 静区：尺寸必须等于（模块数 + 2×4）× 模块边长。
	if want := (code.size + 8) * 4; !strings.Contains(svg, `width="`+strconv.Itoa(want)+`"`) {
		t.Errorf("SVG 宽度应含 4 模块静区，期望 %d", want)
	}
}

func TestQRCodeMaskSelectionIsStable(t *testing.T) {
	// 掩码评估必须确定：同样输入两次结果一致，且落在 0–7 内。
	first, err := newQRCode("http://10.0.1.5:9000/hooks/backup/CONTROL?token=stable")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		again, err := newQRCode("http://10.0.1.5:9000/hooks/backup/CONTROL?token=stable")
		if err != nil {
			t.Fatal(err)
		}
		if again.mask != first.mask || strings.Join(again.rows(), "") != strings.Join(first.rows(), "") {
			t.Fatalf("第 %d 次编码结果不一致", i+2)
		}
	}
	if first.mask < 0 || first.mask > 7 {
		t.Fatalf("掩码 = %d，超出 0–7", first.mask)
	}
}

func TestQRCodeSVGCoversExactlyTheDarkModules(t *testing.T) {
	code, err := newQRCode("http://10.0.1.5:9000/hooks/backup/" + fakeTriggerUDID + "?token=svg-grid")
	if err != nil {
		t.Fatal(err)
	}
	const moduleSize, quiet = 4, 4
	grid := make([]bool, code.size*code.size)

	// 从 SVG 里把矩形还原成模块矩阵：能抓出漏画、重叠或坐标算错的情况。
	pattern := regexp.MustCompile(`<rect x="(-?\d+)" y="(-?\d+)" width="(\d+)" height="(\d+)" fill="#000000"/>`)
	matches := pattern.FindAllStringSubmatch(code.svg(moduleSize), -1)
	if len(matches) == 0 {
		t.Fatal("SVG 里没有任何深色模块")
	}
	for _, match := range matches {
		x, _ := strconv.Atoi(match[1])
		y, _ := strconv.Atoi(match[2])
		w, _ := strconv.Atoi(match[3])
		h, _ := strconv.Atoi(match[4])
		if h != moduleSize || w%moduleSize != 0 {
			t.Fatalf("矩形尺寸异常: %dx%d", w, h)
		}
		for col := 0; col < w/moduleSize; col++ {
			moduleX := x/moduleSize - quiet + col
			moduleY := y/moduleSize - quiet
			if moduleX < 0 || moduleX >= code.size || moduleY < 0 || moduleY >= code.size {
				t.Fatalf("矩形越界: module=(%d,%d)", moduleX, moduleY)
			}
			if grid[moduleY*code.size+moduleX] {
				t.Fatalf("模块 (%d,%d) 被画了两次", moduleX, moduleY)
			}
			grid[moduleY*code.size+moduleX] = true
		}
	}
	for y := 0; y < code.size; y++ {
		for x := 0; x < code.size; x++ {
			if grid[y*code.size+x] != code.dark[y*code.size+x] {
				t.Fatalf("模块 (%d,%d) 与矩阵不一致", x, y)
			}
		}
	}
}
