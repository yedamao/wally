package builtin

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/dslipak/pdf"
)

const (
	maxDocumentFileBytes = 50 << 20 // 50 MiB cap on PDF/DOCX input files
	maxDocXMLBytes       = 20 << 20 // 20 MiB cap per decompressed DOCX XML member
	maxExtractedChars    = 2 << 20  // 2 MiB cap on extracted text output
	maxPDFPages          = 500
)

type docKind int

const (
	docNone docKind = iota
	docPDF
	docDOCX
)

var (
	pdfMagic = []byte("%PDF-")
	zipMagic = []byte{'P', 'K', 0x03, 0x04}
)

// detectDocument classifies a file as PDF or DOCX using its extension and
// leading magic bytes so plain text files are untouched and misnamed binaries
// are not parsed as documents.
func detectDocument(displayPath string, head []byte) docKind {
	ext := strings.ToLower(filepath.Ext(displayPath))
	switch {
	case ext == ".pdf" || bytes.HasPrefix(head, pdfMagic):
		if bytes.HasPrefix(head, pdfMagic) {
			return docPDF
		}
	case ext == ".docx":
		if bytes.HasPrefix(head, zipMagic) {
			return docDOCX
		}
	}
	return docNone
}

// extractDocument extracts UTF-8 plain text from an already-opened regular PDF
// or DOCX file (which was opened through os.Root for symlink confinement).
func extractDocument(ctx context.Context, kind docKind, f *os.File, size int64) (string, error) {
	if size <= 0 {
		return "", nil
	}
	if size > maxDocumentFileBytes {
		return "", fmt.Errorf("document exceeds maximum size of %d MiB", maxDocumentFileBytes>>20)
	}
	switch kind {
	case docPDF:
		return extractPDF(ctx, f, size)
	case docDOCX:
		return extractDOCX(ctx, f, size)
	default:
		return "", errors.New("unsupported document format")
	}
}

func extractPDF(ctx context.Context, f *os.File, size int64) (text string, err error) {
	defer func() {
		if r := recover(); r != nil {
			text = ""
			err = fmt.Errorf("cannot parse PDF: %v", r)
		}
	}()

	r, err := pdf.NewReader(f, size)
	if err != nil {
		return "", fmt.Errorf("cannot parse PDF: %w", err)
	}
	totalPages := r.NumPage()
	if totalPages <= 0 {
		return "(PDF has 0 pages)", nil
	}

	limitPages := totalPages
	truncatedPages := false
	if limitPages > maxPDFPages {
		limitPages = maxPDFPages
		truncatedPages = true
	}

	var (
		out         strings.Builder
		anyText     bool
		truncatedSz bool
	)

	for pageNum := 1; pageNum <= limitPages; pageNum++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		page := r.Page(pageNum)
		if page.V.IsNull() {
			continue
		}
		pageText := extractPDFPageText(page)
		if pageText == "" {
			continue
		}
		anyText = true
		if out.Len() > 0 {
			out.WriteString("\n\n")
		}
		if totalPages > 1 {
			fmt.Fprintf(&out, "--- Page %d / %d ---\n", pageNum, totalPages)
		}
		out.WriteString(pageText)
		if out.Len() >= maxExtractedChars {
			truncatedSz = true
			break
		}
	}

	if !anyText {
		return fmt.Sprintf("(PDF has %d page(s) with no extractable text — it may be a scanned image)", totalPages), nil
	}
	if truncatedPages {
		fmt.Fprintf(&out, "\n\n(truncated at %d of %d pages)", limitPages, totalPages)
	} else if truncatedSz {
		out.WriteString("\n\n(extracted text truncated at size limit)")
	}
	return out.String(), nil
}

func extractPDFPageText(page pdf.Page) (res string) {
	defer func() {
		if recover() != nil {
			res = ""
		}
	}()

	glyphs := extractPDFPageGlyphs(page)
	if len(glyphs) > 0 {
		if s := assemblePDFGlyphs(glyphs); s != "" {
			return s
		}
	}

	// Fallback to dslipak/pdf's own Content() if custom interpretation produced nothing.
	content := page.Content()
	if len(content.Text) > 0 {
		if s := assemblePDFGlyphs(content.Text); s != "" {
			return s
		}
	}
	return ""
}

// pdfMatrix is a 3x3 affine transform matrix (same row-vector convention as PDF).
type pdfMatrix [3][3]float64

var pdfIdentity = pdfMatrix{{1, 0, 0}, {0, 1, 0}, {0, 0, 1}}

func (x pdfMatrix) mul(y pdfMatrix) pdfMatrix {
	var z pdfMatrix
	for i := range 3 {
		for j := range 3 {
			for k := range 3 {
				z[i][j] += x[i][k] * y[k][j]
			}
		}
	}
	return z
}

type pdfGState struct {
	Tc    float64
	Tw    float64
	Th    float64
	Tl    float64
	Tf    pdf.Font
	Tfs   float64
	Trise float64
	Tm    pdfMatrix
	Tlm   pdfMatrix
	CTM   pdfMatrix
}

type pdfFontInfo struct {
	font       pdf.Font
	enc        pdf.TextEncoding
	isMultiByt bool
}

// extractPDFPageGlyphs interprets page content streams (including multi-stream
// /Contents arrays and nested Form XObjects) with proper handling of /ToUnicode
// CMaps and predefined Adobe UTF-16BE/UCS-2 CJK encodings such as
// UniGB-UTF16-H, UniCNS-UTF16-H, UniJIS-UTF16-H, and UniKS-UTF16-H.
func extractPDFPageGlyphs(page pdf.Page) []pdf.Text {
	resources := page.Resources()
	contents := page.V.Key("Contents")
	if contents.IsNull() {
		return nil
	}
	var out []pdf.Text
	g := pdfGState{Th: 1, Tm: pdfIdentity, Tlm: pdfIdentity, CTM: pdfIdentity}
	if contents.Kind() == pdf.Array {
		for i := range contents.Len() {
			interpretPDFStream(contents.Index(i), resources, &g, &out, 0)
		}
	} else {
		interpretPDFStream(contents, resources, &g, &out, 0)
	}
	return out
}

const maxPDFXObjectDepth = 8

func interpretPDFStream(strm, resources pdf.Value, g *pdfGState, out *[]pdf.Text, depth int) {
	if strm.IsNull() || depth > maxPDFXObjectDepth {
		return
	}
	fontCache := map[string]pdfFontInfo{}
	var curFont pdfFontInfo
	var gstack []pdfGState

	lookupFont := func(name string) pdfFontInfo {
		if fi, ok := fontCache[name]; ok {
			return fi
		}
		fv := resources.Key("Font").Key(name)
		f := pdf.Font{V: fv}
		enc, multi := resolvePDFFontEncoding(f)
		fi := pdfFontInfo{font: f, enc: enc, isMultiByt: multi}
		fontCache[name] = fi
		return fi
	}

	showText := func(raw string) {
		if raw == "" {
			return
		}
		var decoded string
		if curFont.enc != nil {
			decoded = curFont.enc.Decode(raw)
		} else {
			decoded = raw
		}
		decoded = strings.ReplaceAll(decoded, "\x00", "")
		if decoded == "" {
			return
		}

		trm := pdfMatrix{{g.Tfs * g.Th, 0, 0}, {0, g.Tfs, 0}, {0, g.Trise, 1}}.mul(g.Tm).mul(g.CTM)
		fontSize := math.Hypot(trm[0][0], trm[0][1])
		if fontSize == 0 {
			fontSize = math.Abs(g.Tfs)
		}
		if fontSize == 0 {
			fontSize = 10
		}

		startX, startY := trm[2][0], trm[2][1]
		var totalAdvance float64
		if curFont.isMultiByt {
			for _, r := range decoded {
				w0 := 1000.0
				if !isCJKRune(r) && r < 0x2000 {
					w0 = 520.0
				}
				tx := (w0/1000*g.Tfs + g.Tc) * g.Th
				if r == ' ' {
					tx += g.Tw * g.Th
				}
				totalAdvance += tx
			}
		} else {
			rawBytes := []byte(raw)
			runes := []rune(decoded)
			for idx, r := range runes {
				var w0 float64
				if idx < len(rawBytes) {
					w0 = curFont.font.Width(int(rawBytes[idx]))
				}
				if w0 == 0 {
					if isCJKRune(r) {
						w0 = 1000
					} else {
						w0 = 520
					}
				}
				tx := (w0/1000*g.Tfs + g.Tc) * g.Th
				if r == ' ' {
					tx += g.Tw * g.Th
				}
				totalAdvance += tx
			}
		}

		widthPts := math.Abs(totalAdvance * g.CTM[0][0])
		if widthPts == 0 && totalAdvance != 0 {
			widthPts = math.Abs(totalAdvance)
		}

		*out = append(*out, pdf.Text{
			Font:     curFont.font.BaseFont(),
			FontSize: fontSize,
			X:        startX,
			Y:        startY,
			W:        widthPts,
			S:        decoded,
		})
		g.Tm = pdfMatrix{{1, 0, 0}, {0, 1, 0}, {totalAdvance, 0, 1}}.mul(g.Tm)
	}

	pdf.Interpret(strm, func(stk *pdf.Stack, op string) {
		n := stk.Len()
		args := make([]pdf.Value, n)
		for i := n - 1; i >= 0; i-- {
			args[i] = stk.Pop()
		}
		switch op {
		case "q":
			gstack = append(gstack, *g)
		case "Q":
			if l := len(gstack) - 1; l >= 0 {
				*g = gstack[l]
				gstack = gstack[:l]
			}
		case "cm":
			if len(args) != 6 {
				return
			}
			var m pdfMatrix
			for i := range 6 {
				m[i/2][i%2] = args[i].Float64()
			}
			m[2][2] = 1
			g.CTM = m.mul(g.CTM)
		case "BT":
			g.Tm = pdfIdentity
			g.Tlm = pdfIdentity
		case "T*":
			g.Tlm = pdfMatrix{{1, 0, 0}, {0, 1, 0}, {0, -g.Tl, 1}}.mul(g.Tlm)
			g.Tm = g.Tlm
		case "Tc":
			if len(args) == 1 {
				g.Tc = args[0].Float64()
			}
		case "Tw":
			if len(args) == 1 {
				g.Tw = args[0].Float64()
			}
		case "Tz":
			if len(args) == 1 {
				g.Th = args[0].Float64() / 100
			}
		case "TL":
			if len(args) == 1 {
				g.Tl = args[0].Float64()
			}
		case "Ts":
			if len(args) == 1 {
				g.Trise = args[0].Float64()
			}
		case "TD":
			if len(args) != 2 {
				return
			}
			g.Tl = -args[1].Float64()
			fallthrough
		case "Td":
			if len(args) != 2 {
				return
			}
			g.Tlm = pdfMatrix{{1, 0, 0}, {0, 1, 0}, {args[0].Float64(), args[1].Float64(), 1}}.mul(g.Tlm)
			g.Tm = g.Tlm
		case "Tm":
			if len(args) != 6 {
				return
			}
			var m pdfMatrix
			for i := range 6 {
				m[i/2][i%2] = args[i].Float64()
			}
			m[2][2] = 1
			g.Tm = m
			g.Tlm = m
		case "Tf":
			if len(args) != 2 {
				return
			}
			curFont = lookupFont(args[0].Name())
			g.Tf = curFont.font
			g.Tfs = args[1].Float64()
		case `"`:
			if len(args) != 3 {
				return
			}
			g.Tw = args[0].Float64()
			g.Tc = args[1].Float64()
			args = args[2:]
			fallthrough
		case `'`:
			if len(args) != 1 {
				return
			}
			g.Tlm = pdfMatrix{{1, 0, 0}, {0, 1, 0}, {0, -g.Tl, 1}}.mul(g.Tlm)
			g.Tm = g.Tlm
			fallthrough
		case "Tj":
			if len(args) == 1 {
				showText(args[0].RawString())
			}
		case "TJ":
			if len(args) == 0 {
				return
			}
			v := args[0]
			for i := range v.Len() {
				x := v.Index(i)
				if x.Kind() == pdf.String {
					showText(x.RawString())
				} else {
					tx := -x.Float64() / 1000 * g.Tfs * g.Th
					g.Tm = pdfMatrix{{1, 0, 0}, {0, 1, 0}, {tx, 0, 1}}.mul(g.Tm)
				}
			}
		case "Do":
			if len(args) != 1 || depth >= maxPDFXObjectDepth {
				return
			}
			xobj := resources.Key("XObject").Key(args[0].Name())
			if xobj.Kind() != pdf.Stream || xobj.Key("Subtype").Name() != "Form" {
				return
			}
			saved := *g
			if mat := xobj.Key("Matrix"); mat.Kind() == pdf.Array && mat.Len() == 6 {
				var m pdfMatrix
				for i := range 6 {
					m[i/2][i%2] = mat.Index(i).Float64()
				}
				m[2][2] = 1
				g.CTM = m.mul(g.CTM)
			}
			subRes := xobj.Key("Resources")
			if subRes.IsNull() {
				subRes = resources
			}
			interpretPDFStream(xobj, subRes, g, out, depth+1)
			*g = saved
		}
	})
}

// resolvePDFFontEncoding selects the right decoder for font:
//  1. Embedded /ToUnicode CMap (always takes precedence per ISO 32000-1 §9.10.2).
//  2. Adobe predefined UTF-16BE / UCS-2 CJK CMaps (UniGB-UTF16-H, UniCNS-*,
//     UniJIS-*, UniKS-*, etc.) decoded directly as UTF-16BE.
//  3. Standard dslipak/pdf font encoder (WinAnsi, MacRoman, Differences, etc.).
func resolvePDFFontEncoding(f pdf.Font) (pdf.TextEncoding, bool) {
	if f.V.IsNull() {
		return nil, false
	}
	enc := f.V.Key("Encoding")
	encName := ""
	if enc.Kind() == pdf.Name {
		encName = enc.Name()
	}
	multiByte := f.V.Key("Subtype").Name() == "Type0" ||
		isUTF16CMapName(encName) ||
		encName == "Identity-H" || encName == "Identity-V"

	if toUnicode := f.V.Key("ToUnicode"); toUnicode.Kind() == pdf.Stream {
		// dslipak/pdf's Font.Encoder() uses ToUnicode when Encoding is Identity-H
		// or Null; for other encodings (e.g. Identity-V or WinAnsi with ToUnicode)
		// parse the CMap stream directly.
		if encName == "Identity-H" || enc.Kind() == pdf.Null {
			return f.Encoder(), multiByte
		}
		if cm := parseToUnicodeCMap(toUnicode); cm != nil {
			return cm, multiByte
		}
	}

	if isUTF16CMapName(encName) {
		return utf16BEEncoder{}, true
	}

	return f.Encoder(), multiByte
}

// isUTF16CMapName reports whether name is an Adobe predefined UTF-16BE or UCS-2
// CJK CMap (e.g. UniGB-UTF16-H, UniGB-UCS2-H, UniCNS-UTF16-H, UniJIS-UTF16-H,
// UniKS-UTF16-H and their vertical -V variants).
func isUTF16CMapName(name string) bool {
	u := strings.ToUpper(name)
	return strings.HasPrefix(u, "UNI") && (strings.Contains(u, "-UTF16-") || strings.Contains(u, "-UCS2-"))
}

type utf16BEEncoder struct{}

func (utf16BEEncoder) Decode(raw string) string {
	return decodeUTF16BE(raw)
}

func decodeUTF16BE(raw string) string {
	b := []byte(raw)
	if len(b) >= 2 && b[0] == 0xFE && b[1] == 0xFF {
		b = b[2:]
	}
	if len(b) < 2 {
		return raw
	}
	n := len(b) / 2
	u16 := make([]uint16, n)
	for i := range n {
		u16[i] = uint16(b[2*i])<<8 | uint16(b[2*i+1])
	}
	return string(utf16.Decode(u16))
}

type cmapRange struct {
	lo, hi string
	dst    pdf.Value
}

type customCMap struct {
	spaces [4][][2]string
	chars  map[string]string
	ranges []cmapRange
}

func (m *customCMap) Decode(raw string) string {
	var b strings.Builder
	for len(raw) > 0 {
		matched := false
		for n := 1; n <= 4 && n <= len(raw); n++ {
			seg := raw[:n]
			inSpace := len(m.spaces[n-1]) == 0
			for _, sp := range m.spaces[n-1] {
				if sp[0] <= seg && seg <= sp[1] {
					inSpace = true
					break
				}
			}
			if !inSpace {
				continue
			}
			if repl, ok := m.chars[seg]; ok {
				b.WriteString(repl)
				raw = raw[n:]
				matched = true
				break
			}
			for _, rg := range m.ranges {
				if len(rg.lo) != n || seg < rg.lo || seg > rg.hi {
					continue
				}
				if rg.dst.Kind() == pdf.String {
					s := []byte(rg.dst.RawString())
					if len(s) > 0 && seg != rg.lo {
						delta := int(seg[len(seg)-1]) - int(rg.lo[len(rg.lo)-1])
						s[len(s)-1] = byte(int(s[len(s)-1]) + delta)
					}
					b.WriteString(decodeUTF16BE(string(s)))
				} else if rg.dst.Kind() == pdf.Array {
					idx := int(seg[len(seg)-1]) - int(rg.lo[len(rg.lo)-1])
					if idx >= 0 && idx < rg.dst.Len() && rg.dst.Index(idx).Kind() == pdf.String {
						b.WriteString(decodeUTF16BE(rg.dst.Index(idx).RawString()))
					}
				}
				raw = raw[n:]
				matched = true
				break
			}
			if matched {
				break
			}
		}
		if !matched {
			raw = raw[1:]
		}
	}
	return b.String()
}

func parseToUnicodeCMap(strm pdf.Value) pdf.TextEncoding {
	m := &customCMap{chars: map[string]string{}}
	var section int
	pdf.Interpret(strm, func(stk *pdf.Stack, op string) {
		switch op {
		case "begincodespacerange", "beginbfchar", "beginbfrange":
			section = int(stk.Pop().Int64())
		case "endcodespacerange":
			if section <= 0 || stk.Len() < section*2 {
				return
			}
			items := make([]pdf.Value, section*2)
			for i := len(items) - 1; i >= 0; i-- {
				items[i] = stk.Pop()
			}
			for i := 0; i+1 < len(items); i += 2 {
				lo, hi := items[i].RawString(), items[i+1].RawString()
				if len(lo) >= 1 && len(lo) <= 4 && len(lo) == len(hi) {
					m.spaces[len(lo)-1] = append(m.spaces[len(lo)-1], [2]string{lo, hi})
				}
			}
		case "endbfchar":
			if section <= 0 || stk.Len() < section*2 {
				return
			}
			items := make([]pdf.Value, section*2)
			for i := len(items) - 1; i >= 0; i-- {
				items[i] = stk.Pop()
			}
			for i := 0; i+1 < len(items); i += 2 {
				m.chars[items[i].RawString()] = decodeUTF16BE(items[i+1].RawString())
			}
		case "endbfrange":
			if section <= 0 || stk.Len() < section*3 {
				return
			}
			items := make([]pdf.Value, section*3)
			for i := len(items) - 1; i >= 0; i-- {
				items[i] = stk.Pop()
			}
			for i := 0; i+2 < len(items); i += 3 {
				m.ranges = append(m.ranges, cmapRange{
					lo:  items[i].RawString(),
					hi:  items[i+1].RawString(),
					dst: items[i+2],
				})
			}
		}
	})
	if len(m.chars) == 0 && len(m.ranges) == 0 {
		return nil
	}
	return m
}

type pdfLine struct {
	y        float64
	fontSize float64
	glyphs   []pdf.Text
}

// assemblePDFGlyphs groups positioned PDF glyphs into top-to-bottom lines and
// inserts spaces at horizontal word gaps without splitting CJK or kerning runs.
func assemblePDFGlyphs(glyphs []pdf.Text) string {
	filtered := make([]pdf.Text, 0, len(glyphs))
	for _, g := range glyphs {
		if g.S == "" {
			continue
		}
		filtered = append(filtered, g)
	}
	if len(filtered) == 0 {
		return ""
	}

	// Sort roughly top-to-bottom (higher Y first in PDF coordinates).
	slices.SortStableFunc(filtered, func(a, b pdf.Text) int {
		if a.Y > b.Y {
			return -1
		}
		if a.Y < b.Y {
			return 1
		}
		return 0
	})

	var lines []pdfLine
	for _, g := range filtered {
		fs := math.Abs(g.FontSize)
		if fs == 0 {
			fs = 10
		}
		tol := math.Max(1.5, fs*0.35)
		placed := false
		for i := len(lines) - 1; i >= 0; i-- {
			if math.Abs(lines[i].y-g.Y) <= tol {
				lines[i].glyphs = append(lines[i].glyphs, g)
				placed = true
				break
			}
			if lines[i].y-g.Y > tol*2 {
				break
			}
		}
		if !placed {
			lines = append(lines, pdfLine{y: g.Y, fontSize: fs, glyphs: []pdf.Text{g}})
		}
	}

	var out []string
	for _, ln := range lines {
		slices.SortStableFunc(ln.glyphs, func(a, b pdf.Text) int {
			if a.X < b.X {
				return -1
			}
			if a.X > b.X {
				return 1
			}
			return 0
		})
		var b strings.Builder
		var prev pdf.Text
		hasPrev := false
		for _, g := range ln.glyphs {
			if hasPrev && needsPDFSpace(prev, g, ln.fontSize) {
				b.WriteByte(' ')
			}
			b.WriteString(g.S)
			prev = g
			hasPrev = true
		}
		if s := strings.TrimSpace(b.String()); s != "" {
			out = append(out, s)
		}
	}
	return strings.Join(out, "\n")
}

func needsPDFSpace(prev, cur pdf.Text, lineFontSize float64) bool {
	if prev.S == "" || cur.S == "" {
		return false
	}
	lastPrev := lastRune(prev.S)
	firstCur := firstRune(cur.S)
	if unicode.IsSpace(lastPrev) || unicode.IsSpace(firstCur) {
		return false
	}
	fs := math.Abs(prev.FontSize)
	if fs == 0 {
		fs = lineFontSize
	}
	if fs == 0 {
		fs = 10
	}
	if prev.W > 0 {
		gap := cur.X - (prev.X + prev.W)
		return gap > math.Max(1.2, fs*0.22)
	}
	// When glyph width is unavailable (common for some Type0/CID fonts), only
	// insert a space for a clearly larger jump than a single character advance.
	gap := cur.X - prev.X
	if isCJKRune(lastPrev) && isCJKRune(firstCur) {
		return gap > fs*1.6
	}
	return gap > fs*1.35
}

func firstRune(s string) rune {
	for _, r := range s {
		return r
	}
	return 0
}

func lastRune(s string) rune {
	var last rune
	for _, r := range s {
		last = r
	}
	return last
}

func isCJKRune(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

func extractDOCX(ctx context.Context, f *os.File, size int64) (string, error) {
	zr, err := zip.NewReader(f, size)
	if err != nil {
		return "", fmt.Errorf("cannot open DOCX archive: %w", err)
	}

	var docFile, footnotesFile *zip.File
	for _, zf := range zr.File {
		switch zf.Name {
		case "word/document.xml":
			docFile = zf
		case "word/footnotes.xml":
			footnotesFile = zf
		}
	}
	if docFile == nil {
		return "", errors.New("invalid DOCX: missing word/document.xml")
	}

	bodyText, err := parseDOCXMember(ctx, docFile, false)
	if err != nil {
		return "", fmt.Errorf("parse word/document.xml: %w", err)
	}

	var out strings.Builder
	out.WriteString(bodyText)

	if footnotesFile != nil && out.Len() < maxExtractedChars {
		if fnText, err := parseDOCXMember(ctx, footnotesFile, true); err == nil && fnText != "" {
			if out.Len() > 0 {
				out.WriteString("\n\n--- Footnotes ---\n")
			}
			out.WriteString(fnText)
		}
	}

	res := strings.TrimSpace(out.String())
	if res == "" {
		return "(DOCX document contains no extractable text)", nil
	}
	if len(res) > maxExtractedChars {
		res = res[:maxExtractedChars] + "\n\n(extracted text truncated at size limit)"
	}
	return res, nil
}

func parseDOCXMember(ctx context.Context, zf *zip.File, footnotes bool) (string, error) {
	rc, err := zf.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()

	dec := xml.NewDecoder(io.LimitReader(rc, maxDocXMLBytes))

	var (
		blocks     []string
		skipDepth  int
		inPara     bool
		inText     bool
		paraStyle  string
		paraBuf    strings.Builder
		tableDepth int
		inRow      bool
		inCell     bool
		cellParas  []string
		rowCells   []string
		totalBytes int
		tokenCount int
	)

	flushPara := func() {
		text := strings.TrimSpace(paraBuf.String())
		paraBuf.Reset()
		if text == "" {
			paraStyle = ""
			return
		}
		if prefix := docxHeadingPrefix(paraStyle); prefix != "" && tableDepth == 0 {
			text = prefix + text
		}
		paraStyle = ""
		if inCell {
			cellParas = append(cellParas, strings.ReplaceAll(text, "\n", " "))
		} else {
			blocks = append(blocks, text)
			totalBytes += len(text) + 1
		}
	}

	for {
		tokenCount++
		if tokenCount%2048 == 0 && ctx.Err() != nil {
			return "", ctx.Err()
		}
		if totalBytes >= maxExtractedChars {
			break
		}
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}

		switch el := tok.(type) {
		case xml.StartElement:
			name := el.Name.Local
			if skipDepth > 0 {
				skipDepth++
				continue
			}
			switch name {
			case "del", "delText", "instrText", "moveFrom":
				skipDepth = 1
				continue
			case "footnote":
				if footnotes {
					for _, a := range el.Attr {
						if a.Name.Local == "type" && (a.Value == "separator" || a.Value == "continuationSeparator") {
							skipDepth = 1
							break
						}
					}
					if skipDepth > 0 {
						continue
					}
				}
			case "tbl":
				tableDepth++
			case "tr":
				if tableDepth > 0 {
					inRow = true
					rowCells = rowCells[:0]
				}
			case "tc":
				if inRow {
					inCell = true
					cellParas = cellParas[:0]
				}
			case "p":
				inPara = true
				paraStyle = ""
				paraBuf.Reset()
			case "pStyle":
				if inPara {
					for _, a := range el.Attr {
						if a.Name.Local == "val" {
							paraStyle = a.Value
							break
						}
					}
				}
			case "t":
				if inPara {
					inText = true
				}
			case "tab":
				if inPara {
					paraBuf.WriteByte('\t')
				}
			case "br", "cr":
				if inPara {
					paraBuf.WriteByte('\n')
				}
			}

		case xml.CharData:
			if skipDepth == 0 && inText {
				paraBuf.Write(el)
			}

		case xml.EndElement:
			name := el.Name.Local
			if skipDepth > 0 {
				skipDepth--
				continue
			}
			switch name {
			case "t":
				inText = false
			case "p":
				if inPara {
					flushPara()
					inPara = false
				}
			case "tc":
				if inCell {
					rowCells = append(rowCells, strings.Join(cellParas, " "))
					cellParas = cellParas[:0]
					inCell = false
				}
			case "tr":
				if inRow {
					line := strings.TrimSpace(strings.Join(rowCells, " | "))
					if line != "" {
						blocks = append(blocks, line)
						totalBytes += len(line) + 1
					}
					rowCells = rowCells[:0]
					inRow = false
				}
			case "tbl":
				if tableDepth > 0 {
					tableDepth--
				}
			}
		}
	}

	return strings.Join(blocks, "\n\n"), nil
}

func docxHeadingPrefix(style string) string {
	s := strings.TrimSpace(style)
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	if lower == "title" {
		return "# "
	}
	if strings.HasPrefix(lower, "heading") {
		rest := strings.TrimSpace(strings.TrimPrefix(lower, "heading"))
		if n, err := strconv.Atoi(rest); err == nil && n >= 1 && n <= 6 {
			return strings.Repeat("#", n) + " "
		}
	}
	return ""
}
