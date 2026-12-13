package builtin

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

func buildTestDOCX(t *testing.T, members map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range members {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// buildTestPDF constructs a minimal valid PDF 1.4 document with one content
// stream per page in pageStreams.
func buildTestPDF(pageStreams ...string) []byte {
	var objs []string
	// Object 1: Catalog, Object 2: Pages, Object 3: Font
	kids := make([]string, len(pageStreams))
	for i := range pageStreams {
		pageObjNum := 4 + i*2
		kids[i] = fmt.Sprintf("%d 0 R", pageObjNum)
	}
	objs = append(objs,
		`<< /Type /Catalog /Pages 2 0 R >>`,
		fmt.Sprintf(`<< /Type /Pages /Kids [%s] /Count %d >>`, strings.Join(kids, " "), len(pageStreams)),
		`<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>`,
	)
	for i, stream := range pageStreams {
		contentObjNum := 5 + i*2
		objs = append(objs,
			fmt.Sprintf(`<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>`, contentObjNum),
			fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream),
		)
	}

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs)+1)
	for i, body := range objs {
		offsets[i+1] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	xrefStart := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", len(objs)+1)
	buf.WriteString("0000000000 65535 f \n")
	for i := 1; i <= len(objs); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xrefStart)
	return buf.Bytes()
}

func TestReadFileDOCX(t *testing.T) {
	ws := newWS(t)
	docXML := `<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p>
      <w:pPr><w:pStyle w:val="Title"/></w:pPr>
      <w:r><w:t>Annual Health Report</w:t></w:r>
    </w:p>
    <w:p>
      <w:pPr><w:pStyle w:val="Heading2"/></w:pPr>
      <w:r><w:t>Summary</w:t></w:r>
    </w:p>
    <w:p>
      <w:r><w:t>Daily average</w:t><w:tab/><w:t>looks great.</w:t></w:r>
      <w:del><w:r><w:delText>DELETED TEXT</w:delText></w:r></w:del>
      <w:r><w:instrText>HYPERLINK "ignored"</w:instrText></w:r>
    </w:p>
    <w:tbl>
      <w:tr>
        <w:tc><w:p><w:r><w:t>Metric</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>Value</w:t></w:r></w:p></w:tc>
      </w:tr>
      <w:tr>
        <w:tc><w:p><w:r><w:t>Steps</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>9500</w:t></w:r></w:p></w:tc>
      </w:tr>
    </w:tbl>
  </w:body>
</w:document>`

	footnotesXML := `<?xml version="1.0" encoding="UTF-8"?>
<w:footnotes xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:footnote w:type="separator" w:id="-1"><w:p><w:r><w:t>---</w:t></w:r></w:p></w:footnote>
  <w:footnote w:id="1"><w:p><w:r><w:t>Measured via Apple Watch.</w:t></w:r></w:p></w:footnote>
</w:footnotes>`

	docxBytes := buildTestDOCX(t, map[string]string{
		"word/document.xml":  docXML,
		"word/footnotes.xml": footnotesXML,
	})
	path := filepath.Join(ws.Root, "report.docx")
	if err := os.WriteFile(path, docxBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	tool := NewReadFile(ws)
	res := run(t, tool, map[string]any{"path": "report.docx"})
	if res.IsError {
		t.Fatalf("read_file(docx) failed: %s", res.Content)
	}
	for _, want := range []string{
		"# Annual Health Report",
		"## Summary",
		"Daily average\tlooks great.",
		"Metric | Value",
		"Steps | 9500",
		"--- Footnotes ---",
		"Measured via Apple Watch.",
	} {
		if !strings.Contains(res.Content, want) {
			t.Errorf("docx output missing %q:\n%s", want, res.Content)
		}
	}
	if strings.Contains(res.Content, "DELETED TEXT") || strings.Contains(res.Content, "HYPERLINK") {
		t.Errorf("docx output leaked deleted or field text:\n%s", res.Content)
	}

	// Pagination via offset/limit works identically to text files.
	paged := run(t, tool, map[string]any{"path": "report.docx", "offset": 1, "limit": 2})
	if paged.IsError || !strings.Contains(paged.Content, "1| # Annual Health Report") || !strings.Contains(paged.Content, "use offset=3") {
		t.Errorf("paged docx = %+v", paged)
	}

	// Corrupt DOCX returns a clear error instead of panicking.
	corrupt := filepath.Join(ws.Root, "broken.docx")
	if err := os.WriteFile(corrupt, append([]byte{'P', 'K', 0x03, 0x04}, []byte("not-a-valid-zip")...), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := run(t, tool, map[string]any{"path": "broken.docx"}); !r.IsError {
		t.Errorf("expected error for corrupt docx, got: %+v", r)
	}
}

func TestReadFilePDF(t *testing.T) {
	ws := newWS(t)
	pdfBytes := buildTestPDF(
		"BT /F1 12 Tf 72 720 Td (Hello Wally) Tj 0 -20 Td (First page summary.) Tj ET",
		"BT /F1 12 Tf 72 720 Td (Second page details.) Tj ET",
	)
	if err := os.WriteFile(filepath.Join(ws.Root, "guide.pdf"), pdfBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	tool := NewReadFile(ws)
	res := run(t, tool, map[string]any{"path": "guide.pdf"})
	if res.IsError {
		t.Fatalf("read_file(pdf) failed: %s", res.Content)
	}
	for _, want := range []string{
		"--- Page 1 / 2 ---",
		"Hello Wally",
		"First page summary.",
		"--- Page 2 / 2 ---",
		"Second page details.",
	} {
		if !strings.Contains(res.Content, want) {
			t.Errorf("pdf output missing %q:\n%s", want, res.Content)
		}
	}

	// Pagination via offset/limit works on extracted PDF text.
	paged := run(t, tool, map[string]any{"path": "guide.pdf", "offset": 1, "limit": 2})
	if paged.IsError || !strings.Contains(paged.Content, "1| --- Page 1 / 2 ---") || !strings.Contains(paged.Content, "use offset=3") {
		t.Errorf("paged pdf = %+v", paged)
	}

	// Scanned/image-only PDF (valid structure, no text ops) reports clearly.
	blankPDF := buildTestPDF("0 0 100 100 re f")
	if err := os.WriteFile(filepath.Join(ws.Root, "scan.pdf"), blankPDF, 0o644); err != nil {
		t.Fatal(err)
	}
	scanRes := run(t, tool, map[string]any{"path": "scan.pdf"})
	if scanRes.IsError || !strings.Contains(scanRes.Content, "no extractable text") {
		t.Errorf("blank pdf = %+v", scanRes)
	}

	// Corrupt PDF returns an error safely.
	if err := os.WriteFile(filepath.Join(ws.Root, "bad.pdf"), []byte("%PDF-1.4\ngarbage\x00data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := run(t, tool, map[string]any{"path": "bad.pdf"}); !r.IsError {
		t.Errorf("expected error for corrupt pdf, got: %+v", r)
	}

	// PDF inside a read-only allowed path works cleanly.
	roDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	roPDF := filepath.Join(roDir, "lab.pdf")
	if err := os.WriteFile(roPDF, pdfBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ws.AddAllowedPath(roDir, true); err != nil {
		t.Fatal(err)
	}
	if r := run(t, tool, map[string]any{"path": roPDF}); r.IsError || !strings.Contains(r.Content, "Hello Wally") {
		t.Errorf("read_file(ro pdf) = %+v", r)
	}
}

func TestReadFilePDFToUnicodeCJK(t *testing.T) {
	ws := newWS(t)
	cmapStream := strings.Join([]string{
		"/CIDInit /ProcSet findresource begin",
		"12 dict begin",
		"begincmap",
		"1 begincodespacerange",
		"<0000> <FFFF>",
		"endcodespacerange",
		"2 beginbfchar",
		"<0001> <4F60>",
		"<0002> <597D>",
		"endbfchar",
		"endcmap",
		"end",
		"end",
	}, "\n")
	pageStream := "BT /F1 12 Tf 72 720 Td <00010002> Tj ET"

	objs := []string{
		`<< /Type /Catalog /Pages 2 0 R >>`,
		`<< /Type /Pages /Kids [3 0 R] /Count 1 >>`,
		`<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 6 0 R >>`,
		`<< /Type /Font /Subtype /Type0 /BaseFont /TestCJK /Encoding /Identity-H /ToUnicode 5 0 R >>`,
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(cmapStream), cmapStream),
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(pageStream), pageStream),
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs)+1)
	for i, body := range objs {
		offsets[i+1] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	xrefStart := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", len(objs)+1)
	buf.WriteString("0000000000 65535 f \n")
	for i := 1; i <= len(objs); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xrefStart)

	if err := os.WriteFile(filepath.Join(ws.Root, "cjk.pdf"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	res := run(t, NewReadFile(ws), map[string]any{"path": "cjk.pdf"})
	if res.IsError || !strings.Contains(res.Content, "你好") {
		t.Fatalf("read_file(cjk.pdf) = %+v, want 你好", res)
	}
}

func encodeUTF16BEHex(s string) string {
	u16 := utf16.Encode([]rune(s))
	var b strings.Builder
	b.WriteByte('<')
	for _, v := range u16 {
		fmt.Fprintf(&b, "%04X", v)
	}
	b.WriteByte('>')
	return b.String()
}

func TestReadFilePDFPredefinedUTF16CJKAndXObject(t *testing.T) {
	ws := newWS(t)

	// Reproduces Chinese tax-bureau PDFs using /Encoding /UniGB-UTF16-H
	// (SimHei) without an embedded /ToUnicode stream, plus a Form XObject.
	titleHex := encodeUTF16BEHex("国家税务总局电子发票")
	noHex := encodeUTF16BEHex("No.20261213")
	xobjHex := encodeUTF16BEHex("金额：¥128.50")

	pageStream := fmt.Sprintf("BT /F1 14 Tf 72 720 Td %s Tj 0 -20 Td %s Tj ET\nq 1 0 0 1 72 660 cm /X1 Do Q", titleHex, noHex)
	formStream := fmt.Sprintf("BT /F1 12 Tf 0 0 Td %s Tj ET", xobjHex)

	objs := []string{
		`<< /Type /Catalog /Pages 2 0 R >>`,
		`<< /Type /Pages /Kids [3 0 R] /Count 1 >>`,
		`<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> /XObject << /X1 5 0 R >> >> /Contents 6 0 R >>`,
		`<< /Type /Font /Subtype /Type0 /BaseFont /SimHei /Encoding /UniGB-UTF16-H >>`,
		fmt.Sprintf("<< /Type /XObject /Subtype /Form /BBox [0 0 300 50] /Resources << /Font << /F1 4 0 R >> >> /Length %d >>\nstream\n%s\nendstream", len(formStream), formStream),
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(pageStream), pageStream),
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs)+1)
	for i, body := range objs {
		offsets[i+1] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	xrefStart := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", len(objs)+1)
	buf.WriteString("0000000000 65535 f \n")
	for i := 1; i <= len(objs); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xrefStart)

	if err := os.WriteFile(filepath.Join(ws.Root, "tax.pdf"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	res := run(t, NewReadFile(ws), map[string]any{"path": "tax.pdf"})
	if res.IsError {
		t.Fatalf("read_file(tax.pdf) failed: %s", res.Content)
	}
	for _, want := range []string{"国家税务总局电子发票", "No.20261213", "金额：¥128.50"} {
		if !strings.Contains(res.Content, want) {
			t.Errorf("tax.pdf output missing %q:\n%s", want, res.Content)
		}
	}
	if strings.ContainsRune(res.Content, 0) {
		t.Errorf("tax.pdf output contains NUL bytes: %q", res.Content)
	}

	// Verify CMap name helper matches all standard Adobe Unicode CJK CMaps.
	for _, name := range []string{"UniGB-UTF16-H", "UniGB-UCS2-H", "UniCNS-UTF16-V", "UniJIS-UTF16-H", "UniKS-UTF16-H"} {
		if !isUTF16CMapName(name) {
			t.Errorf("isUTF16CMapName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"WinAnsiEncoding", "Identity-H", "MacRomanEncoding"} {
		if isUTF16CMapName(name) {
			t.Errorf("isUTF16CMapName(%q) = true, want false", name)
		}
	}
}

func TestReadFileOtherBinaryStillRejected(t *testing.T) {
	ws := newWS(t)
	if err := os.WriteFile(filepath.Join(ws.Root, "image.png"), []byte{0x89, 'P', 'N', 'G', 0x00, 0x01}, 0o644); err != nil {
		t.Fatal(err)
	}
	if r := run(t, NewReadFile(ws), map[string]any{"path": "image.png"}); !r.IsError || !strings.Contains(r.Content, "binary file") {
		t.Errorf("binary file = %+v, want binary error", r)
	}
}
