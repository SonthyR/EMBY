package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// Pure-Go ISO/IEC 18004 QR Code encoder for Byte mode, Error Correction Level M,
// Versions 1 through 10 (up to 213 UTF-8 bytes — plenty for otpauth:// URIs).

type qrVersionSpec struct {
	version    int
	ecPerBlock int
	g1Blocks   int
	g1Data     int
	g2Blocks   int
	g2Data     int
	align      []int
	maxBytes   int
	remainder  int
}

var qrLevelMSpecs = []qrVersionSpec{
	{version: 1, ecPerBlock: 10, g1Blocks: 1, g1Data: 16, align: nil, maxBytes: 14, remainder: 0},
	{version: 2, ecPerBlock: 16, g1Blocks: 1, g1Data: 28, align: []int{6, 18}, maxBytes: 26, remainder: 7},
	{version: 3, ecPerBlock: 26, g1Blocks: 1, g1Data: 44, align: []int{6, 22}, maxBytes: 42, remainder: 7},
	{version: 4, ecPerBlock: 18, g1Blocks: 2, g1Data: 32, align: []int{6, 26}, maxBytes: 62, remainder: 7},
	{version: 5, ecPerBlock: 24, g1Blocks: 2, g1Data: 43, align: []int{6, 30}, maxBytes: 84, remainder: 7},
	{version: 6, ecPerBlock: 16, g1Blocks: 4, g1Data: 27, align: []int{6, 34}, maxBytes: 106, remainder: 7},
	{version: 7, ecPerBlock: 18, g1Blocks: 4, g1Data: 31, align: []int{6, 22, 38}, maxBytes: 122, remainder: 0},
	{version: 8, ecPerBlock: 22, g1Blocks: 2, g1Data: 38, g2Blocks: 2, g2Data: 39, align: []int{6, 24, 42}, maxBytes: 152, remainder: 0},
	{version: 9, ecPerBlock: 22, g1Blocks: 3, g1Data: 36, g2Blocks: 2, g2Data: 37, align: []int{6, 26, 46}, maxBytes: 180, remainder: 0},
	{version: 10, ecPerBlock: 26, g1Blocks: 4, g1Data: 43, g2Blocks: 1, g2Data: 44, align: []int{6, 28, 50}, maxBytes: 213, remainder: 0},
	{version: 11, ecPerBlock: 30, g1Blocks: 1, g1Data: 50, g2Blocks: 4, g2Data: 51, align: []int{6, 30, 54}, maxBytes: 251, remainder: 0},
	{version: 12, ecPerBlock: 22, g1Blocks: 6, g1Data: 36, g2Blocks: 2, g2Data: 37, align: []int{6, 32, 58}, maxBytes: 287, remainder: 0},
	{version: 13, ecPerBlock: 22, g1Blocks: 8, g1Data: 37, g2Blocks: 1, g2Data: 38, align: []int{6, 34, 62}, maxBytes: 331, remainder: 0},
	{version: 14, ecPerBlock: 24, g1Blocks: 4, g1Data: 40, g2Blocks: 5, g2Data: 41, align: []int{6, 26, 46, 66}, maxBytes: 361, remainder: 3},
}

// gf256Mul multiplies two elements in GF(2^8) with primitive polynomial 0x11D.
func gf256Mul(x, y byte) byte {
	var z byte
	for i := 7; i >= 0; i-- {
		z = (z << 1) ^ ((z >> 7) * 0x1D)
		z ^= ((y >> uint(i)) & 1) * x
	}
	return z
}

// qrRSGenerator returns the Reed-Solomon generator polynomial of degree n
// (excluding the leading monic 1 coefficient).
func qrRSGenerator(degree int) []byte {
	result := make([]byte, degree)
	result[degree-1] = 1
	root := byte(1)
	for i := 0; i < degree; i++ {
		for j := 0; j < degree; j++ {
			result[j] = gf256Mul(result[j], root)
			if j+1 < degree {
				result[j] ^= result[j+1]
			}
		}
		root = gf256Mul(root, 0x02)
	}
	return result
}

// qrRSRemainder computes the Reed-Solomon error correction codewords for data.
func qrRSRemainder(data []byte, gen []byte) []byte {
	rem := make([]byte, len(gen))
	for _, b := range data {
		factor := b ^ rem[0]
		copy(rem, rem[1:])
		rem[len(rem)-1] = 0
		for i, c := range gen {
			rem[i] ^= gf256Mul(c, factor)
		}
	}
	return rem
}

type qrBitBuf struct {
	bits []bool
}

func (b *qrBitBuf) appendBits(val uint32, length int) {
	for i := length - 1; i >= 0; i-- {
		b.bits = append(b.bits, ((val>>uint(i))&1) != 0)
	}
}

func (b *qrBitBuf) bytes() []byte {
	n := (len(b.bits) + 7) / 8
	out := make([]byte, n)
	for i, bit := range b.bits {
		if bit {
			out[i/8] |= 1 << uint(7-(i%8))
		}
	}
	return out
}

func pickQRSpec(payloadLen int) (qrVersionSpec, error) {
	for _, spec := range qrLevelMSpecs {
		if payloadLen <= spec.maxBytes {
			return spec, nil
		}
	}
	return qrVersionSpec{}, fmt.Errorf("QR payload too long: %d bytes (max %d)", payloadLen, qrLevelMSpecs[len(qrLevelMSpecs)-1].maxBytes)
}

func encodeQRDataCodewords(payload []byte, spec qrVersionSpec) []byte {
	totalData := spec.g1Blocks*spec.g1Data + spec.g2Blocks*spec.g2Data
	var bb qrBitBuf
	// Byte mode indicator: 0100
	bb.appendBits(0b0100, 4)
	charCountBits := 8
	if spec.version >= 10 {
		charCountBits = 16
	}
	bb.appendBits(uint32(len(payload)), charCountBits) // #nosec G115 -- payload length is bounded to [1..361] by pickQRSpec.
	for _, b := range payload {
		bb.appendBits(uint32(b), 8)
	}
	// Terminator (up to 4 zero bits)
	dataCapBits := totalData * 8
	termLen := 4
	if dataCapBits-len(bb.bits) < termLen {
		termLen = dataCapBits - len(bb.bits)
	}
	if termLen > 0 {
		bb.appendBits(0, termLen)
	}
	// Pad to byte boundary
	if padBits := (8 - len(bb.bits)%8) % 8; padBits > 0 {
		bb.appendBits(0, padBits)
	}
	// Pad codewords alternating 0xEC and 0x11
	pad := []byte{0xEC, 0x11}
	for idx := 0; len(bb.bits) < dataCapBits; idx++ {
		bb.appendBits(uint32(pad[idx%2]), 8)
	}
	return bb.bytes()
}

func interleaveQRCodewords(data []byte, spec qrVersionSpec) []byte {
	gen := qrRSGenerator(spec.ecPerBlock)
	numBlocks := spec.g1Blocks + spec.g2Blocks
	dataBlocks := make([][]byte, 0, numBlocks)
	ecBlocks := make([][]byte, 0, numBlocks)

	offset := 0
	for i := 0; i < spec.g1Blocks; i++ {
		blk := make([]byte, spec.g1Data)
		copy(blk, data[offset:offset+spec.g1Data])
		offset += spec.g1Data
		dataBlocks = append(dataBlocks, blk)
		ecBlocks = append(ecBlocks, qrRSRemainder(blk, gen))
	}
	for i := 0; i < spec.g2Blocks; i++ {
		blk := make([]byte, spec.g2Data)
		copy(blk, data[offset:offset+spec.g2Data])
		offset += spec.g2Data
		dataBlocks = append(dataBlocks, blk)
		ecBlocks = append(ecBlocks, qrRSRemainder(blk, gen))
	}

	maxDataLen := spec.g1Data
	if spec.g2Data > maxDataLen {
		maxDataLen = spec.g2Data
	}
	out := make([]byte, 0, len(data)+numBlocks*spec.ecPerBlock)
	for i := 0; i < maxDataLen; i++ {
		for _, blk := range dataBlocks {
			if i < len(blk) {
				out = append(out, blk[i])
			}
		}
	}
	for i := 0; i < spec.ecPerBlock; i++ {
		for _, blk := range ecBlocks {
			out = append(out, blk[i])
		}
	}
	return out
}

type qrMatrix struct {
	size   int
	module [][]bool
	isFunc [][]bool
}

func newQRMatrix(version int) *qrMatrix {
	size := version*4 + 17
	mod := make([][]bool, size)
	fnc := make([][]bool, size)
	for y := 0; y < size; y++ {
		mod[y] = make([]bool, size)
		fnc[y] = make([]bool, size)
	}
	return &qrMatrix{size: size, module: mod, isFunc: fnc}
}

func (m *qrMatrix) setFunc(x, y int, dark bool) {
	if x < 0 || y < 0 || x >= m.size || y >= m.size {
		return
	}
	m.module[y][x] = dark
	m.isFunc[y][x] = true
}

func (m *qrMatrix) drawFinderPattern(cx, cy int) {
	for dy := -4; dy <= 4; dy++ {
		for dx := -4; dx <= 4; dx++ {
			xx, yy := cx+dx, cy+dy
			if xx < 0 || yy < 0 || xx >= m.size || yy >= m.size {
				continue
			}
			dist := absInt(dx)
			if absInt(dy) > dist {
				dist = absInt(dy)
			}
			dark := dist != 2 && dist != 4
			m.setFunc(xx, yy, dark)
		}
	}
}

func (m *qrMatrix) drawAlignmentPattern(cx, cy int) {
	for dy := -2; dy <= 2; dy++ {
		for dx := -2; dx <= 2; dx++ {
			dist := absInt(dx)
			if absInt(dy) > dist {
				dist = absInt(dy)
			}
			m.setFunc(cx+dx, cy+dy, dist != 1)
		}
	}
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func (m *qrMatrix) drawFunctionPatterns(spec qrVersionSpec) {
	// Timing patterns
	for i := 0; i < m.size; i++ {
		m.setFunc(6, i, i%2 == 0)
		m.setFunc(i, 6, i%2 == 0)
	}
	// Finder patterns + separators
	m.drawFinderPattern(3, 3)
	m.drawFinderPattern(m.size-4, 3)
	m.drawFinderPattern(3, m.size-4)
	// Alignment patterns
	numAlign := len(spec.align)
	for i, ay := range spec.align {
		for j, ax := range spec.align {
			if (i == 0 && j == 0) || (i == 0 && j == numAlign-1) || (i == numAlign-1 && j == 0) {
				continue
			}
			m.drawAlignmentPattern(ax, ay)
		}
	}
	// Reserve format info bits (drawn later after mask selection)
	m.drawFormatBits(0)
	// Version info for v >= 7
	if spec.version >= 7 {
		m.drawVersionBits(spec.version)
	}
	// Dark module
	m.setFunc(8, m.size-8, true)
}

func qrFormatBitsForMask(mask int) uint32 {
	// Error correction level M = 00
	data := uint32((0b00 << 3) | (mask & 7)) // #nosec G115 -- masked to [0..7].
	rem := data
	for i := 0; i < 10; i++ {
		rem = (rem << 1) ^ (((rem >> 9) & 1) * 0x537)
	}
	return ((data << 10) | rem) ^ 0x5412
}

func (m *qrMatrix) drawFormatBits(mask int) {
	bits := qrFormatBitsForMask(mask)
	bitAt := func(i int) bool { return ((bits >> uint(i)) & 1) != 0 }

	// First copy: top-left around finder
	for i := 0; i <= 5; i++ {
		m.setFunc(8, i, bitAt(i))
	}
	m.setFunc(8, 7, bitAt(6))
	m.setFunc(8, 8, bitAt(7))
	m.setFunc(7, 8, bitAt(8))
	for i := 9; i < 15; i++ {
		m.setFunc(14-i, 8, bitAt(i))
	}
	// Second copy: top-right and bottom-left
	for i := 0; i < 8; i++ {
		m.setFunc(m.size-1-i, 8, bitAt(i))
	}
	for i := 8; i < 15; i++ {
		m.setFunc(8, m.size-15+i, bitAt(i))
	}
}

func (m *qrMatrix) drawVersionBits(version int) {
	v := uint32(version & 0x3f) // #nosec G115 -- QR version is bounded to [7..14].
	rem := v
	for i := 0; i < 12; i++ {
		rem = (rem << 1) ^ (((rem >> 11) & 1) * 0x1F25)
	}
	bits := (v << 12) | rem
	for i := 0; i < 18; i++ {
		dark := ((bits >> uint(i)) & 1) != 0
		a := m.size - 11 + i%3
		b := i / 3
		m.setFunc(a, b, dark)
		m.setFunc(b, a, dark)
	}
}

func (m *qrMatrix) placeCodewords(codewords []byte, remainderBits int) {
	totalBits := len(codewords)*8 + remainderBits
	bitIndex := 0
	for right := m.size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := 0; vert < m.size; vert++ {
			for j := 0; j < 2; j++ {
				x := right - j
				upward := ((right + 1) & 2) == 0
				y := vert
				if upward {
					y = m.size - 1 - vert
				}
				if !m.isFunc[y][x] && bitIndex < totalBits {
					dark := false
					if bitIndex < len(codewords)*8 {
						dark = ((codewords[bitIndex/8] >> uint(7-(bitIndex%8))) & 1) != 0
					}
					m.module[y][x] = dark
					bitIndex++
				}
			}
		}
	}
}

func qrMaskInvert(mask, x, y int) bool {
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
		return (x*y)%2+(x*y)%3 == 0
	case 6:
		return ((x*y)%2+(x*y)%3)%2 == 0
	case 7:
		return ((x+y)%2+(x*y)%3)%2 == 0
	default:
		return false
	}
}

func (m *qrMatrix) applyMask(mask int) {
	for y := 0; y < m.size; y++ {
		for x := 0; x < m.size; x++ {
			if !m.isFunc[y][x] && qrMaskInvert(mask, x, y) {
				m.module[y][x] = !m.module[y][x]
			}
		}
	}
}

func (m *qrMatrix) penaltyScore() int {
	penalty := 0
	n := m.size

	// Rule 1: adjacent modules in row/column in same color
	for y := 0; y < n; y++ {
		runColor := false
		runLen := 0
		for x := 0; x < n; x++ {
			if x == 0 || m.module[y][x] != runColor {
				if runLen >= 5 {
					penalty += 3 + (runLen - 5)
				}
				runColor = m.module[y][x]
				runLen = 1
			} else {
				runLen++
			}
		}
		if runLen >= 5 {
			penalty += 3 + (runLen - 5)
		}
	}
	for x := 0; x < n; x++ {
		runColor := false
		runLen := 0
		for y := 0; y < n; y++ {
			if y == 0 || m.module[y][x] != runColor {
				if runLen >= 5 {
					penalty += 3 + (runLen - 5)
				}
				runColor = m.module[y][x]
				runLen = 1
			} else {
				runLen++
			}
		}
		if runLen >= 5 {
			penalty += 3 + (runLen - 5)
		}
	}

	// Rule 2: 2x2 blocks of same color
	for y := 0; y < n-1; y++ {
		for x := 0; x < n-1; x++ {
			c := m.module[y][x]
			if c == m.module[y][x+1] && c == m.module[y+1][x] && c == m.module[y+1][x+1] {
				penalty += 3
			}
		}
	}

	// Rule 3: finder-like patterns in rows/columns
	matchFinder := func(line []bool) int {
		hits := 0
		for i := 0; i <= len(line)-11; i++ {
			if line[i] && !line[i+1] && line[i+2] && line[i+3] && line[i+4] && !line[i+5] && line[i+6] && !line[i+7] && !line[i+8] && !line[i+9] && !line[i+10] {
				hits++
			}
			if !line[i] && !line[i+1] && !line[i+2] && !line[i+3] && line[i+4] && !line[i+5] && line[i+6] && line[i+7] && line[i+8] && !line[i+9] && line[i+10] {
				hits++
			}
		}
		return hits
	}
	colBuf := make([]bool, n)
	for y := 0; y < n; y++ {
		penalty += 40 * matchFinder(m.module[y])
	}
	for x := 0; x < n; x++ {
		for y := 0; y < n; y++ {
			colBuf[y] = m.module[y][x]
		}
		penalty += 40 * matchFinder(colBuf)
	}

	// Rule 4: balance of dark and light modules
	dark := 0
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			if m.module[y][x] {
				dark++
			}
		}
	}
	total := n * n
	k := (absInt(dark*20-total*10) + total - 1) / total
	if k > 0 {
		penalty += (k - 1) * 10
	}
	return penalty
}

func encodeQRMatrix(content string) (*qrMatrix, qrVersionSpec, int, error) {
	if content == "" {
		return nil, qrVersionSpec{}, 0, errors.New("QR content is empty")
	}
	payload := []byte(content)
	spec, err := pickQRSpec(len(payload))
	if err != nil {
		return nil, qrVersionSpec{}, 0, err
	}
	dataCW := encodeQRDataCodewords(payload, spec)
	allCW := interleaveQRCodewords(dataCW, spec)

	m := newQRMatrix(spec.version)
	m.drawFunctionPatterns(spec)
	m.placeCodewords(allCW, spec.remainder)

	bestMask := 0
	bestPenalty := -1
	for mask := 0; mask < 8; mask++ {
		m.applyMask(mask)
		m.drawFormatBits(mask)
		p := m.penaltyScore()
		if bestPenalty < 0 || p < bestPenalty {
			bestPenalty = p
			bestMask = mask
		}
		m.applyMask(mask) // unapply
	}
	m.applyMask(bestMask)
	m.drawFormatBits(bestMask)
	return m, spec, bestMask, nil
}

func encodeQRSVG(content string) (string, error) {
	m, _, _, err := encodeQRMatrix(content)
	if err != nil {
		return "", err
	}
	const border = 4
	total := m.size + border*2
	var sb strings.Builder
	sb.Grow(m.size * m.size * 6)
	fmt.Fprintf(&sb, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" shape-rendering="crispEdges">`, total, total)
	fmt.Fprintf(&sb, `<rect width="%d" height="%d" fill="#ffffff"/>`, total, total)
	sb.WriteString(`<path d="`)
	for y := 0; y < m.size; y++ {
		x := 0
		for x < m.size {
			if !m.module[y][x] {
				x++
				continue
			}
			run := 1
			for x+run < m.size && m.module[y][x+run] {
				run++
			}
			fmt.Fprintf(&sb, "M%d %dh%dv1h-%dz", x+border, y+border, run, run)
			x += run
		}
	}
	sb.WriteString(`" fill="#111827"/></svg>`)
	return sb.String(), nil
}

func encodeQRSVGDataURI(content string) (string, error) {
	svg, err := encodeQRSVG(content)
	if err != nil {
		return "", err
	}
	return "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(svg)), nil
}
