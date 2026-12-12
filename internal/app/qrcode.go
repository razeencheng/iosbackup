package app

// 二维码编码器，只为「把触发链接贴到手机上」服务。
//
// 范围刻意收得很窄：
//   - 只用 byte 模式。触发链接是纯 ASCII，没必要为数字/字母数字做分段优化。
//   - 纠错等级固定 M（约 15% 容错），手机扫屏足够，尺寸也不至于太大。
//   - 版本 1–10（最多 213 字节）。链接长度约 120 字节，10 版已经留了三倍余量。
//   - 输出内联 SVG（横向合并同色模块），不引第三方库、不请求任何外部图片服务，
//     因此离线实例也能正常显示。
//
// 结构与 ISO/IEC 18004 一致：数据分段 → RS 纠错 → 交织 → 功能图案 → 掩码评估。

import (
	"fmt"
	"strings"
)

const (
	// qrECLevelBitsM 是格式信息里的纠错等级位：L=01、M=00、Q=11、H=10。
	qrECLevelBitsM = 0
	qrMinVersion   = 1
	qrMaxVersion   = 10
)

// qrECBlockM 是等级 M 下某版本的分块参数。
// longBlocks 表示「数据码字比短块多 1 字节」的块数（规范里的第二组）。
type qrECBlockM struct {
	ecPerBlock int
	blocks     int
	longBlocks int
}

var qrTotalCodewords = [qrMaxVersion + 1]int{
	0, 26, 44, 70, 100, 134, 172, 196, 242, 292, 346,
}

var qrECBlocksM = [qrMaxVersion + 1]qrECBlockM{
	{},
	{ecPerBlock: 10, blocks: 1},
	{ecPerBlock: 16, blocks: 1},
	{ecPerBlock: 26, blocks: 1},
	{ecPerBlock: 18, blocks: 2},
	{ecPerBlock: 24, blocks: 2},
	{ecPerBlock: 16, blocks: 4},
	{ecPerBlock: 18, blocks: 4},
	{ecPerBlock: 22, blocks: 4, longBlocks: 2},
	{ecPerBlock: 22, blocks: 5, longBlocks: 2},
	{ecPerBlock: 26, blocks: 5, longBlocks: 1},
}

// qrAlignmentCenters 按版本给出对齐图案的中心坐标（版本 1 没有对齐图案）。
var qrAlignmentCenters = [qrMaxVersion + 1][]int{
	nil, nil,
	{6, 18}, {6, 22}, {6, 26}, {6, 30}, {6, 34},
	{6, 22, 38}, {6, 24, 42}, {6, 26, 46}, {6, 28, 50},
}

// qrCode 是编码完成的符号：size×size 的模块矩阵，true 表示深色。
type qrCode struct {
	version int
	ecLevel int
	mask    int
	size    int
	dark    []bool
}

func qrDataCodewords(version int) int {
	block := qrECBlocksM[version]
	return qrTotalCodewords[version] - block.ecPerBlock*block.blocks
}

// qrCapacity 返回该版本在 byte 模式下可容纳的字节数。
func qrCapacity(version int) int {
	countBits := 8
	if version >= 10 {
		countBits = 16 // 版本 10 起字符计数字段扩到 16 位
	}
	return (qrDataCodewords(version)*8 - 4 - countBits) / 8
}

func qrChooseVersion(length int) (int, error) {
	for version := qrMinVersion; version <= qrMaxVersion; version++ {
		if length <= qrCapacity(version) {
			return version, nil
		}
	}
	return 0, fmt.Errorf("二维码内容 %d 字节，超出 %d 版容量 %d 字节", length, qrMaxVersion, qrCapacity(qrMaxVersion))
}

// qrBitBuffer 按位写入，最后补齐到整字节。
type qrBitBuffer struct {
	bytes []byte
	bits  int
}

func (b *qrBitBuffer) write(value uint32, count int) {
	for i := count - 1; i >= 0; i-- {
		if b.bits%8 == 0 {
			b.bytes = append(b.bytes, 0)
		}
		if value>>uint(i)&1 == 1 {
			b.bytes[len(b.bytes)-1] |= 0x80 >> uint(b.bits%8)
		}
		b.bits++
	}
}

// qrEncodePayload 生成数据码字：模式指示符 + 字符计数 + 字节 + 终止符 + 填充。
func qrEncodePayload(text []byte, version int) []byte {
	capacity := qrDataCodewords(version)
	buf := &qrBitBuffer{}
	buf.write(0b0100, 4) // byte 模式
	if version >= 10 {
		buf.write(uint32(len(text)), 16)
	} else {
		buf.write(uint32(len(text)), 8)
	}
	for _, b := range text {
		buf.write(uint32(b), 8)
	}
	// 终止符最多 4 位；已经填满时省略。
	if remaining := capacity*8 - buf.bits; remaining > 0 {
		if remaining > 4 {
			remaining = 4
		}
		buf.write(0, remaining)
	}
	if remainder := buf.bits % 8; remainder != 0 {
		buf.write(0, 8-remainder)
	}
	for pad := 0; len(buf.bytes) < capacity; pad++ {
		if pad%2 == 0 {
			buf.write(0xEC, 8)
		} else {
			buf.write(0x11, 8)
		}
	}
	return buf.bytes[:capacity]
}

// qrGFMul 在 GF(256) 上相乘，本原多项式 x^8+x^4+x^3+x^2+1（0x11D）。
func qrGFMul(x, y byte) byte {
	var z byte
	for i := 7; i >= 0; i-- {
		z = z<<1 ^ (z>>7)*0x1D
		z ^= (y >> uint(i) & 1) * x
	}
	return z
}

// qrRSDivisor 生成 degree 次 Reed-Solomon 生成多项式的系数（不含首项）。
func qrRSDivisor(degree int) []byte {
	result := make([]byte, degree)
	result[degree-1] = 1
	root := byte(1)
	for i := 0; i < degree; i++ {
		for j := 0; j < len(result); j++ {
			result[j] = qrGFMul(result[j], root)
			if j+1 < len(result) {
				result[j] ^= result[j+1]
			}
		}
		root = qrGFMul(root, 0x02)
	}
	return result
}

func qrRSRemainder(data, divisor []byte) []byte {
	result := make([]byte, len(divisor))
	for _, b := range data {
		factor := b ^ result[0]
		copy(result, result[1:])
		result[len(result)-1] = 0
		for i, d := range divisor {
			result[i] ^= qrGFMul(d, factor)
		}
	}
	return result
}

// qrAddECC 按规范分块、算纠错码字再交织，得到最终码字序列。
func qrAddECC(data []byte, version int) []byte {
	block := qrECBlocksM[version]
	dataTotal := qrDataCodewords(version)
	shortBlocks := block.blocks - block.longBlocks
	shortLen := dataTotal / block.blocks
	divisor := qrRSDivisor(block.ecPerBlock)

	blocks := make([][]byte, block.blocks)
	ecBlocks := make([][]byte, block.blocks)
	offset := 0
	for i := 0; i < block.blocks; i++ {
		size := shortLen
		if i >= shortBlocks {
			size = shortLen + 1
		}
		chunk := data[offset : offset+size]
		offset += size
		blocks[i] = chunk
		ecBlocks[i] = qrRSRemainder(chunk, divisor)
	}

	result := make([]byte, 0, qrTotalCodewords[version])
	for i := 0; i <= shortLen; i++ {
		for _, chunk := range blocks {
			if i < len(chunk) {
				result = append(result, chunk[i])
			}
		}
	}
	for i := 0; i < block.ecPerBlock; i++ {
		for _, chunk := range ecBlocks {
			result = append(result, chunk[i])
		}
	}
	return result
}

// qrMatrix 在绘制过程中同时记录「功能模块」位置，掩码阶段要跳过它们。
type qrMatrix struct {
	size int
	dark []bool
	fn   []bool
}

func qrNewMatrix(version int) *qrMatrix {
	size := version*4 + 17
	return &qrMatrix{size: size, dark: make([]bool, size*size), fn: make([]bool, size*size)}
}

func (m *qrMatrix) at(x, y int) bool { return m.dark[y*m.size+x] }

func (m *qrMatrix) set(x, y int, dark bool) { m.dark[y*m.size+x] = dark }

func (m *qrMatrix) setFunction(x, y int, dark bool) {
	m.dark[y*m.size+x] = dark
	m.fn[y*m.size+x] = true
}

func (m *qrMatrix) clone() *qrMatrix {
	dup := &qrMatrix{size: m.size, dark: make([]bool, len(m.dark)), fn: make([]bool, len(m.fn))}
	copy(dup.dark, m.dark)
	copy(dup.fn, m.fn)
	return dup
}

func qrAbs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func qrMax(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (m *qrMatrix) drawFinder(cx, cy int) {
	for dy := -4; dy <= 4; dy++ {
		for dx := -4; dx <= 4; dx++ {
			x, y := cx+dx, cy+dy
			if x < 0 || x >= m.size || y < 0 || y >= m.size {
				continue
			}
			dist := qrMax(qrAbs(dx), qrAbs(dy))
			// dist==2 是白色内环，dist==4 是分隔符，其余为深色。
			m.setFunction(x, y, dist != 2 && dist != 4)
		}
	}
}

func (m *qrMatrix) drawAlignment(cx, cy int) {
	for dy := -2; dy <= 2; dy++ {
		for dx := -2; dx <= 2; dx++ {
			// 中心 3×3 深色，外圈 5×5 中只留深色边框。
			m.setFunction(cx+dx, cy+dy, qrMax(qrAbs(dx), qrAbs(dy)) != 1)
		}
	}
}

func (m *qrMatrix) drawTiming() {
	for i := 0; i < m.size; i++ {
		dark := i%2 == 0
		m.setFunction(6, i, dark)
		m.setFunction(i, 6, dark)
	}
}

// drawFormat 写入 15 位格式信息（含 BCH 校验与固定掩码 0x5412）的两份副本。
func (m *qrMatrix) drawFormat(mask int) {
	data := qrECLevelBitsM<<3 | mask
	rem := data
	for i := 0; i < 10; i++ {
		rem = rem<<1 ^ (rem>>9)*0x537
	}
	bits := (data<<10 | rem) ^ 0x5412
	bit := func(i int) bool { return (bits>>uint(i))&1 == 1 }

	for i := 0; i <= 5; i++ {
		m.setFunction(8, i, bit(i))
	}
	m.setFunction(8, 7, bit(6))
	m.setFunction(8, 8, bit(7))
	m.setFunction(7, 8, bit(8))
	for i := 9; i < 15; i++ {
		m.setFunction(14-i, 8, bit(i))
	}
	for i := 0; i < 8; i++ {
		m.setFunction(m.size-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		m.setFunction(8, m.size-15+i, bit(i))
	}
	m.setFunction(8, m.size-8, true) // 固定深色模块
}

// drawVersion 写入 18 位版本信息（版本 7 起才有）。
func (m *qrMatrix) drawVersion(version int) {
	if version < 7 {
		return
	}
	rem := version
	for i := 0; i < 12; i++ {
		rem = rem<<1 ^ (rem>>11)*0x1F25
	}
	bits := version<<12 | rem
	for i := 0; i < 18; i++ {
		dark := (bits>>uint(i))&1 == 1
		a := m.size - 11 + i%3
		b := i / 3
		m.setFunction(a, b, dark)
		m.setFunction(b, a, dark)
	}
}

// drawCodewords 按「两列一组、蛇形上下」的固定顺序填入数据位。
func (m *qrMatrix) drawCodewords(data []byte) {
	bitIndex := 0
	total := len(data) * 8
	for right := m.size - 1; right >= 1; right -= 2 {
		if right == 6 { // 跳过竖向定时图案所在列
			right = 5
		}
		for vert := 0; vert < m.size; vert++ {
			upward := (right+1)&2 == 0
			y := vert
			if upward {
				y = m.size - 1 - vert
			}
			for j := 0; j < 2; j++ {
				x := right - j
				if m.fn[y*m.size+x] || bitIndex >= total {
					continue
				}
				m.dark[y*m.size+x] = (data[bitIndex>>3]>>(7-uint(bitIndex&7)))&1 == 1
				bitIndex++
			}
		}
	}
}

func qrMaskBit(mask, x, y int) bool {
	switch mask {
	case 0:
		return (x+y)%2 == 0
	case 1:
		return y%2 == 0
	case 2:
		return x%3 == 0
	case 3:
		return (x+y)%3 == 0
	case 4:
		return (x/3+y/2)%2 == 0
	case 5:
		return x*y%2+x*y%3 == 0
	case 6:
		return (x*y%2+x*y%3)%2 == 0
	case 7:
		return ((x+y)%2+x*y%3)%2 == 0
	}
	return false
}

func (m *qrMatrix) applyMask(mask int) {
	for y := 0; y < m.size; y++ {
		for x := 0; x < m.size; x++ {
			if m.fn[y*m.size+x] {
				continue
			}
			if qrMaskBit(mask, x, y) {
				m.dark[y*m.size+x] = !m.dark[y*m.size+x]
			}
		}
	}
}

// penalty 按规范四条规则打分，分数越低越容易被扫码器识别。
func (m *qrMatrix) penalty() int {
	score := 0

	// 规则 1：行/列上连续 5 个及以上同色模块。
	for y := 0; y < m.size; y++ {
		run := 1
		for x := 1; x <= m.size; x++ {
			if x < m.size && m.at(x, y) == m.at(x-1, y) {
				run++
				continue
			}
			if run >= 5 {
				score += 3 + run - 5
			}
			run = 1
		}
	}
	for x := 0; x < m.size; x++ {
		run := 1
		for y := 1; y <= m.size; y++ {
			if y < m.size && m.at(x, y) == m.at(x, y-1) {
				run++
				continue
			}
			if run >= 5 {
				score += 3 + run - 5
			}
			run = 1
		}
	}

	// 规则 2：2×2 同色块。
	for y := 0; y < m.size-1; y++ {
		for x := 0; x < m.size-1; x++ {
			c := m.at(x, y)
			if c == m.at(x+1, y) && c == m.at(x, y+1) && c == m.at(x+1, y+1) {
				score += 3
			}
		}
	}

	// 规则 3：形似定位图案的 1:1:3:1:1 序列（两侧各留 4 个浅色模块）。
	pattern := []bool{true, false, true, true, true, false, true, false, false, false, false}
	reverse := []bool{false, false, false, false, true, false, true, true, true, false, true}
	match := func(get func(int) bool, start int, want []bool) bool {
		for i, wantDark := range want {
			if get(start+i) != wantDark {
				return false
			}
		}
		return true
	}
	for y := 0; y < m.size; y++ {
		row := func(x int) bool { return m.at(x, y) }
		for x := 0; x+len(pattern) <= m.size; x++ {
			if match(row, x, pattern) || match(row, x, reverse) {
				score += 40
			}
		}
	}
	for x := 0; x < m.size; x++ {
		col := func(y int) bool { return m.at(x, y) }
		for y := 0; y+len(pattern) <= m.size; y++ {
			if match(col, y, pattern) || match(col, y, reverse) {
				score += 40
			}
		}
	}

	// 规则 4：深色占比偏离 50% 的程度，每 5% 计 10 分。
	darkCount := 0
	for _, dark := range m.dark {
		if dark {
			darkCount++
		}
	}
	total := m.size * m.size
	k := (qrAbs(darkCount*20-total*10)+total-1)/total - 1
	if k < 0 {
		k = 0
	}
	score += k * 10

	return score
}

// qrBaseMatrix 画出全部功能图案并填好数据位（格式信息先用掩码 0 占位）。
func qrBaseMatrix(payload []byte, version int) *qrMatrix {
	matrix := qrNewMatrix(version)
	matrix.drawTiming()
	matrix.drawFinder(3, 3)
	matrix.drawFinder(matrix.size-4, 3)
	matrix.drawFinder(3, matrix.size-4)
	centers := qrAlignmentCenters[version]
	for i, cy := range centers {
		for j, cx := range centers {
			// 只跳过三个定位图案所在的角；其余组合都要画（含与定时图案同列/同行的那些）。
			if (i == 0 && j == 0) || (i == 0 && j == len(centers)-1) || (i == len(centers)-1 && j == 0) {
				continue
			}
			matrix.drawAlignment(cx, cy)
		}
	}
	matrix.drawVersion(version)
	matrix.drawFormat(0) // 先占位，选定掩码后重写
	matrix.drawCodewords(qrAddECC(qrEncodePayload(payload, version), version))
	return matrix
}

// newQRCode 编码文本并挑选罚分最低的掩码，返回最终符号。
func newQRCode(text string) (*qrCode, error) {
	return qrBuildCode(text, -1)
}

// qrBuildCode 是实际实现；forcedMask 取 0–7 时跳过掩码评估（测试用来逐个比对掩码）。
func qrBuildCode(text string, forcedMask int) (*qrCode, error) {
	payload := []byte(text)
	version, err := qrChooseVersion(len(payload))
	if err != nil {
		return nil, err
	}

	matrix := qrBaseMatrix(payload, version)

	maskFrom, maskTo := 0, 8
	if forcedMask >= 0 && forcedMask < 8 {
		maskFrom, maskTo = forcedMask, forcedMask+1
	}

	best := matrix
	bestMask := 0
	bestScore := -1
	for mask := maskFrom; mask < maskTo; mask++ {
		candidate := matrix.clone()
		candidate.applyMask(mask)
		candidate.drawFormat(mask)
		score := candidate.penalty()
		if bestScore < 0 || score < bestScore {
			best, bestMask, bestScore = candidate, mask, score
		}
	}

	return &qrCode{version: version, ecLevel: qrECLevelBitsM, mask: bestMask, size: best.size, dark: best.dark}, nil
}

// svg 把模块矩阵渲染成内联 SVG；同色的横向连续模块合并成一个矩形，体积更小。
func (q *qrCode) svg(moduleSize int) string {
	if moduleSize < 1 {
		moduleSize = 4
	}
	const quiet = 4 // 规范要求的静区宽度（模块数）
	dimension := (q.size + quiet*2) * moduleSize

	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d" shape-rendering="crispEdges">`,
		dimension, dimension, dimension, dimension)
	fmt.Fprintf(&b, `<rect width="%d" height="%d" fill="#FFFFFF"/>`, dimension, dimension)
	for y := 0; y < q.size; y++ {
		runStart := -1
		for x := 0; x <= q.size; x++ {
			dark := x < q.size && q.dark[y*q.size+x]
			if dark && runStart < 0 {
				runStart = x
			}
			if !dark && runStart >= 0 {
				fmt.Fprintf(&b, `<rect x="%d" y="%d" width="%d" height="%d" fill="#000000"/>`,
					(runStart+quiet)*moduleSize, (y+quiet)*moduleSize, (x-runStart)*moduleSize, moduleSize)
				runStart = -1
			}
		}
	}
	b.WriteString(`</svg>`)
	return b.String()
}

// qrMatrixRows 输出便于比对的文本形式：深色为 #，浅色为空格。
func (q *qrCode) rows() []string {
	rows := make([]string, 0, q.size)
	for y := 0; y < q.size; y++ {
		var b strings.Builder
		for x := 0; x < q.size; x++ {
			if q.dark[y*q.size+x] {
				b.WriteByte('#')
			} else {
				b.WriteByte('.')
			}
		}
		rows = append(rows, b.String())
	}
	return rows
}
