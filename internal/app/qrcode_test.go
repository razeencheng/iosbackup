package app

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// syntheticTriggerUDID 是明显虚构且不含真实 UDID 十六进制格式的测试标识。
const syntheticTriggerUDID = "EXAMPLE-PHONE-00000001"

// decodeQRCodeForTest 独立实现 ISO/IEC 18004（byte 模式 / EC-M / V1–V10）解码校验：
// 反向读取格式信息、版本信息（V7–V10）、去掩码、去交织、校验每个块的 RS 余数为 0，
// 最终解出原始字节序列，用于验证全版本边界与全部 8 种掩码的端到端正确性。
func decodeQRCodeForTest(t *testing.T, code *qrCode) string {
	t.Helper()
	size := code.size
	at := func(x, y int) bool { return code.dark[y*size+x] }

	// 1. 读取并校验两份 15 位格式信息（固定掩码 0x5412，BCH 生成多项式 0x537）。
	var fmt1, fmt2 int
	setBit := func(target *int, pos int, dark bool) {
		if dark {
			*target |= 1 << uint(pos)
		}
	}
	for i := 0; i <= 5; i++ {
		setBit(&fmt1, i, at(8, i))
	}
	setBit(&fmt1, 6, at(8, 7))
	setBit(&fmt1, 7, at(8, 8))
	setBit(&fmt1, 8, at(7, 8))
	for i := 9; i < 15; i++ {
		setBit(&fmt1, i, at(14-i, 8))
	}
	for i := 0; i < 8; i++ {
		setBit(&fmt2, i, at(size-1-i, 8))
	}
	for i := 8; i < 15; i++ {
		setBit(&fmt2, i, at(8, size-15+i))
	}
	if fmt1 != fmt2 {
		t.Fatalf("两份格式信息不一致: %#x vs %#x", fmt1, fmt2)
	}
	if !at(8, size-8) {
		t.Fatal("缺少固定深色模块 (8, size-8)")
	}
	rawFmt := fmt1 ^ 0x5412
	ecBits := (rawFmt >> 13) & 0x3
	mask := (rawFmt >> 10) & 0x7
	if ecBits != qrECLevelBitsM || mask != code.mask {
		t.Fatalf("格式信息解码异常: ec=%d mask=%d，期望 ec=%d mask=%d", ecBits, mask, qrECLevelBitsM, code.mask)
	}
	rem := (ecBits<<3 | mask)
	for i := 0; i < 10; i++ {
		rem = rem<<1 ^ (rem>>9)*0x537
	}
	if (rawFmt & 0x3FF) != rem {
		t.Fatalf("格式信息 BCH 校验失败: got=%#x want=%#x", rawFmt&0x3FF, rem)
	}

	// 2. 版本 7–10 校验两份 18 位版本信息。
	version := (size - 17) / 4
	if version != code.version {
		t.Fatalf("尺寸推导版本=%d，code.version=%d", version, code.version)
	}
	if version >= 7 {
		var ver1, ver2 int
		for i := 0; i < 18; i++ {
			a := size - 11 + i%3
			b := i / 3
			setBit(&ver1, i, at(a, b))
			setBit(&ver2, i, at(b, a))
		}
		if ver1 != ver2 {
			t.Fatalf("两份版本信息不一致: %#x vs %#x", ver1, ver2)
		}
		if (ver1 >> 12) != version {
			t.Fatalf("版本信息解码=%d，期望=%d", ver1>>12, version)
		}
	}

	// 3. 构造功能模块掩码图并按蛇形顺序读取全部码字（先去掩码）。
	fn := qrBaseMatrix(nil, version).fn
	totalBytes := qrTotalCodewords[version]
	codewords := make([]byte, totalBytes)
	bitIndex := 0
	for right := size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := 0; vert < size; vert++ {
			upward := (right+1)&2 == 0
			y := vert
			if upward {
				y = size - 1 - vert
			}
			for j := 0; j < 2; j++ {
				x := right - j
				if fn[y*size+x] || bitIndex >= totalBytes*8 {
					continue
				}
				dark := at(x, y)
				if qrMaskBit(mask, x, y) {
					dark = !dark
				}
				if dark {
					codewords[bitIndex>>3] |= 0x80 >> uint(bitIndex&7)
				}
				bitIndex++
			}
		}
	}
	if bitIndex != totalBytes*8 {
		t.Fatalf("读取位数=%d，期望=%d", bitIndex, totalBytes*8)
	}

	// 4. 按等级 M 去交织，并对每块验证 RS 校验余数全 0。
	block := qrECBlocksM[version]
	dataTotal := qrDataCodewords(version)
	shortBlocks := block.blocks - block.longBlocks
	shortLen := dataTotal / block.blocks
	blocks := make([][]byte, block.blocks)
	for i := 0; i < block.blocks; i++ {
		n := shortLen
		if i >= shortBlocks {
			n++
		}
		blocks[i] = make([]byte, n)
	}
	pos := 0
	for i := 0; i <= shortLen; i++ {
		for b := 0; b < block.blocks; b++ {
			if i < len(blocks[b]) {
				blocks[b][i] = codewords[pos]
				pos++
			}
		}
	}
	ecBlocks := make([][]byte, block.blocks)
	for b := 0; b < block.blocks; b++ {
		ecBlocks[b] = make([]byte, block.ecPerBlock)
	}
	for i := 0; i < block.ecPerBlock; i++ {
		for b := 0; b < block.blocks; b++ {
			ecBlocks[b][i] = codewords[pos]
			pos++
		}
	}
	divisor := qrRSDivisor(block.ecPerBlock)
	data := make([]byte, 0, dataTotal)
	for b := 0; b < block.blocks; b++ {
		full := append(append([]byte(nil), blocks[b]...), ecBlocks[b]...)
		syndrome := qrRSRemainder(full, divisor)
		for idx, v := range syndrome {
			if v != 0 {
				t.Fatalf("v%d 第 %d 块 RS 校验非零: index=%d val=%d", version, b, idx, v)
			}
		}
		data = append(data, blocks[b]...)
	}

	// 5. 解析 byte 模式载荷（4 位模式 + 8/16 位长度 + 原始字节）。
	bitPos := 0
	readBits := func(n int) int {
		v := 0
		for i := 0; i < n; i++ {
			b := (data[bitPos>>3] >> (7 - uint(bitPos&7))) & 1
			v = (v << 1) | int(b)
			bitPos++
		}
		return v
	}
	if mode := readBits(4); mode != 0b0100 {
		t.Fatalf("模式位 = %04b，期望 0100", mode)
	}
	countBits := 8
	if version >= 10 {
		countBits = 16
	}
	length := readBits(countBits)
	out := make([]byte, length)
	for i := 0; i < length; i++ {
		out[i] = byte(readBits(8))
	}
	return string(out)
}

// HELLO 的期望值来自独立实现（python-qrcode，byte 模式 + 纠错等级 M）。
func TestQRCodeMatchesReferenceSymbol(t *testing.T) {
	code, err := newQRCode("HELLO")
	if err != nil {
		t.Fatalf("编码失败: %v", err)
	}
	if code.version != 1 || code.mask != 4 || code.size != 21 {
		t.Fatalf("版本/掩码/尺寸 = %d/%d/%d，期望 1/4/21", code.version, code.mask, code.size)
	}
	sum := sha256.Sum256([]byte(strings.Join(code.rows(), "")))
	const wantSum = "e53e2c0ed45347c2d3ff917604874e8a843b5f0b372e46664ae970ba5f43b96d"
	if got := hex.EncodeToString(sum[:]); got != wantSum {
		t.Fatalf("矩阵哈希 = %s，期望 %s", got, wantSum)
	}
	if decoded := decodeQRCodeForTest(t, code); decoded != "HELLO" {
		t.Fatalf("解码结果 = %q", decoded)
	}
}

func TestQRCodeRoundTripAcrossAllVersionsAndMasks(t *testing.T) {
	// 覆盖 V1–V10 全部容量边界，尤其是 V8–V10 长短块交织与 V10 16 位字符计数。
	boundaries := []struct {
		length  int
		version int
	}{
		{1, 1}, {14, 1}, {15, 2}, {26, 2}, {27, 3}, {42, 3}, {43, 4},
		{62, 4}, {63, 5}, {84, 5}, {85, 6}, {106, 6}, {107, 7},
		{122, 7}, {123, 8}, {152, 8}, {153, 9}, {180, 9}, {181, 10}, {213, 10},
	}
	for _, tc := range boundaries {
		payload := make([]byte, tc.length)
		for i := range payload {
			payload[i] = byte('A' + (i*7+tc.version)%26)
		}
		text := string(payload)
		code, err := newQRCode(text)
		if err != nil {
			t.Fatalf("长度 %d 编码失败: %v", tc.length, err)
		}
		if code.version != tc.version {
			t.Fatalf("长度 %d 选择了 v%d，期望 v%d", tc.length, code.version, tc.version)
		}
		if got := decodeQRCodeForTest(t, code); got != text {
			t.Fatalf("v%d (%d 字节) 解码不匹配", tc.version, tc.length)
		}
	}

	// 针对含长短块交织的 V8、V9、V10 及典型 SHA-1 触发链接，验证全部 8 种强制掩码均可通过解码与 RS 校验。
	sampleURL := "http://10.0.1.5:9000/hooks/backup/" + hookDeviceID(syntheticTriggerUDID) + "?token=0123456789abcdefghijklmnopqrstuvwxyzABCDEFG"
	for _, text := range []string{
		"HELLO",
		sampleURL,
		strings.Repeat("v8-block-", 16), // 144 bytes -> V8 (longBlocks=2)
		strings.Repeat("v9-block-", 19), // 171 bytes -> V9 (longBlocks=2)
		strings.Repeat("v10-long-", 23), // 207 bytes -> V10 (longBlocks=1, 16-bit len)
	} {
		for mask := 0; mask < 8; mask++ {
			code, err := qrBuildCode(text, mask)
			if err != nil {
				t.Fatalf("len=%d mask=%d 编码失败: %v", len(text), mask, err)
			}
			if got := decodeQRCodeForTest(t, code); got != text {
				t.Fatalf("len=%d mask=%d 往返解码失败", len(text), mask)
			}
		}
	}

	// 超出一格必须明确失败，且错误信息必须为纯英文（满足运维日志契约）。
	_, err := newQRCode(strings.Repeat("a", qrCapacity(qrMaxVersion)+1))
	if err == nil {
		t.Fatal("编码超长内容应报错")
	}
	for _, r := range err.Error() {
		if unicode.Is(unicode.Han, r) {
			t.Fatalf("二维码容量错误不应包含中文: %q", err.Error())
		}
	}
}

func TestQRCodeSVGIsSelfContained(t *testing.T) {
	code, err := newQRCode("http://10.0.1.5:9000/hooks/backup/" + syntheticTriggerUDID + "?token=abc")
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
	for _, payload := range []string{
		"HELLO",
		"http://10.0.1.5:9000/hooks/backup/" + hookDeviceID(syntheticTriggerUDID) + "?token=svg-grid",
		strings.Repeat("x", 213),
	} {
		t.Run(fmt.Sprintf("len-%d", len(payload)), func(t *testing.T) {
			code, err := newQRCode(payload)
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
		})
	}
}
