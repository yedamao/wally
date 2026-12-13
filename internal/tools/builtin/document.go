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
		fontCache   = map[string]*pdf.Font{}
	)

	for pageNum := 1; pageNum <= limitPages; pageNum++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		page := r.Page(pageNum)
		if page.V.IsNull() {
			continue
		}
		pageText := extractPDFPageText(page, fontCache)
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

func extractPDFPageText(page pdf.Page, fontCache map[string]*pdf.Font) (res string) {
	defer func() {
		if recover() != nil {
			res = ""
		}
	}()

	content := page.Content()
	if len(content.Text) > 0 {
		if s := assemblePDFGlyphs(content.Text); s != "" {
			return s
		}
	}

	// Fallback to plain text extraction when positioning yields no output.
	for _, name := range page.Fonts() {
		if _, ok := fontCache[name]; !ok {
			f := page.Font(name)
			fontCache[name] = &f
		}
	}
	plain, err := page.GetPlainText(fontCache)
	if err != nil {
		return ""
	}
	return cleanExtractedLines(plain)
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

func cleanExtractedLines(raw string) string {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")
	lines := strings.Split(raw, "\n")
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if trimmed := strings.TrimSpace(l); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return strings.Join(out, "\n")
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
