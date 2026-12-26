package xlsxparser

import (
	"archive/zip"
	"bytes"
	"strings"
	"testing"
)

func buildTestXLSX(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create entry %s: %v", name, err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatalf("write entry %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func TestParseXLSXLeadingZerosMergesFormulasAndFilter(t *testing.T) {
	workbookXML := `<?xml version="1.0" encoding="UTF-8"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"
          xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
  <sheets>
    <sheet name="EventCodes" sheetId="1" r:id="rId1"/>
    <sheet name="Wide" sheetId="2" r:id="rId2"/>
  </sheets>
</workbook>`

	relsXML := `<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Target="worksheets/sheet1.xml"/>
  <Relationship Id="rId2" Target="worksheets/sheet2.xml"/>
</Relationships>`

	sharedStringsXML := `<?xml version="1.0" encoding="UTF-8"?>
<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <si><t>段号</t></si>
  <si><t>事件码</t></si>
  <si><t>分组</t></si>
  <si><t>01</t></si>
  <si><r><t>核心</t></r><r><t>告警</t></r></si>
</sst>`

	stylesXML := `<?xml version="1.0" encoding="UTF-8"?>
<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <numFmts count="1">
    <numFmt numFmtId="164" formatCode="0000"/>
  </numFmts>
  <cellXfs count="2">
    <xf numFmtId="0"/>
    <xf numFmtId="164"/>
  </cellXfs>
</styleSheet>`

	sheet1XML := `<?xml version="1.0" encoding="UTF-8"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <sheetData>
    <row r="1">
      <c r="A1" t="s"><v>0</v></c>
      <c r="B1" t="s"><v>1</v></c>
      <c r="C1" t="s"><v>2</v></c>
    </row>
    <row r="2">
      <c r="A2" t="s"><v>3</v></c>
      <c r="B2" s="1"><f>1+6</f><v>7</v></c>
      <c r="C2" t="s"><v>4</v></c>
    </row>
    <row r="3">
      <c r="A3" t="inlineStr"><is><t>02</t></is></c>
      <c r="B3" s="1"><v>42</v></c>
    </row>
  </sheetData>
  <mergeCells count="1"><mergeCell ref="C2:C3"/></mergeCells>
</worksheet>`

	sheet2XML := `<?xml version="1.0" encoding="UTF-8"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <sheetData>
    <row r="1"><c r="A1" t="inlineStr"><is><t>c1</t></is></c><c r="B1" t="inlineStr"><is><t>c2</t></is></c><c r="C1" t="inlineStr"><is><t>c3</t></is></c></row>
    <row r="2"><c r="A2"><v>1</v></c><c r="B2"><v>2</v></c><c r="C2"><v>3</v></c></row>
    <row r="3"><c r="A3"><v>4</v></c><c r="B3"><v>5</v></c><c r="C3"><v>6</v></c></row>
  </sheetData>
</worksheet>`

	data := buildTestXLSX(t, map[string]string{
		"xl/workbook.xml":            workbookXML,
		"xl/_rels/workbook.xml.rels": relsXML,
		"xl/sharedStrings.xml":       sharedStringsXML,
		"xl/styles.xml":              stylesXML,
		"xl/worksheets/sheet1.xml":   sheet1XML,
		"xl/worksheets/sheet2.xml":   sheet2XML,
	})

	wb, err := ParseBytes(data, ParseOptions{MaxRows: 2, MaxCols: 2})
	if err != nil {
		t.Fatalf("ParseBytes failed: %v", err)
	}
	if len(wb.Sheets) != 2 {
		t.Fatalf("expected 2 sheets, got %d", len(wb.Sheets))
	}

	s1 := wb.Sheets[0]
	if !s1.Truncated {
		t.Fatalf("expected sheet1 truncated at MaxRows=2")
	}
	if len(s1.Rows) != 2 {
		t.Fatalf("expected 2 rows after truncation, got %d", len(s1.Rows))
	}
	if s1.Rows[1][0] != "01" || s1.Rows[1][1] != "0007" || s1.Rows[1][2] != "核心告警" {
		t.Fatalf("unexpected row values (leading zero / formula / rich text): %+v", s1.Rows[1])
	}

	// Re-parse without truncation to verify merged cell styles (default top_left, fill, fill_marked).
	wbFull, err := ParseBytes(data, ParseOptions{Sheets: []string{"EventCodes", "MissingSheet"}})
	if err != nil {
		t.Fatalf("ParseBytes full failed: %v", err)
	}
	if len(wbFull.Sheets) != 1 {
		t.Fatalf("expected 1 filtered sheet, got %d", len(wbFull.Sheets))
	}
	if len(wbFull.Warnings) == 0 {
		t.Fatalf("expected warning for MissingSheet")
	}
	if wbFull.Sheets[0].Rows[2][2] != "" {
		t.Fatalf("expected blank merged sub-cell in default top_left mode, got %q", wbFull.Sheets[0].Rows[2][2])
	}
	wbFill, err := ParseBytes(data, ParseOptions{Sheets: []string{"EventCodes"}, MergeStyle: MergeStyleFill})
	if err != nil || wbFill.Sheets[0].Rows[2][2] != "核心告警" {
		t.Fatalf("expected plain filled merged cell in fill mode, got %+v err=%v", wbFill.Sheets[0].Rows[2], err)
	}
	wbMarked, err := ParseBytes(data, ParseOptions{Sheets: []string{"EventCodes"}, MergeStyle: MergeStyleFillMarked})
	if err != nil || wbMarked.Sheets[0].Rows[2][2] != "核心告警 (merged)" {
		t.Fatalf("expected marked merged cell in fill_marked mode, got %+v err=%v", wbMarked.Sheets[0].Rows[2], err)
	}
	mdFull := wbFull.RenderMarkdown("事件码表")
	if !strings.Contains(mdFull, "| 01 | 0007 | 核心告警 |") {
		t.Fatalf("expected GFM table with leading zeros:\n%s", mdFull)
	}
	mdTrunc := wb.RenderMarkdown("事件码表")
	if !strings.Contains(mdTrunc, "```tsv") {
		t.Fatalf("expected wide sheet rendered as TSV:\n%s", mdTrunc)
	}
}

func TestParseXLSXZeroTemplatesAndRowColReset(t *testing.T) {
	wbXML := `<?xml version="1.0" encoding="UTF-8"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Codes" sheetId="1" r:id="rId1"/></sheets></workbook>`
	relsXML := `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Target="worksheets/sheet1.xml"/></Relationships>`
	stylesXML := `<?xml version="1.0" encoding="UTF-8"?>
<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <numFmts count="2">
    <numFmt numFmtId="164" formatCode="&quot;EV-&quot;0000"/>
    <numFmt numFmtId="165" formatCode="0000-0000"/>
  </numFmts>
  <cellXfs count="3">
    <xf numFmtId="0"/>
    <xf numFmtId="164"/>
    <xf numFmtId="165"/>
  </cellXfs>
</styleSheet>`
	// Intentionally omit r attributes on cells to verify cellColIdx resets at each <row>.
	sheetXML := `<?xml version="1.0" encoding="UTF-8"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <sheetData>
    <row><c t="inlineStr"><is><t>c1</t></is></c><c t="inlineStr"><is><t>c2</t></is></c></row>
    <row><c s="1"><v>7</v></c><c s="2"><v>123</v></c></row>
  </sheetData>
</worksheet>`
	data := buildTestXLSX(t, map[string]string{
		"xl/workbook.xml":            wbXML,
		"xl/_rels/workbook.xml.rels": relsXML,
		"xl/styles.xml":              stylesXML,
		"xl/worksheets/sheet1.xml":   sheetXML,
	})
	wb, err := ParseBytes(data, ParseOptions{})
	if err != nil {
		t.Fatalf("ParseBytes failed: %v", err)
	}
	if len(wb.Sheets[0].Rows) != 2 || len(wb.Sheets[0].Rows[1]) != 2 {
		t.Fatalf("expected 2x2 grid after row col reset, got %+v", wb.Sheets[0].Rows)
	}
	if wb.Sheets[0].Rows[1][0] != "EV-0007" || wb.Sheets[0].Rows[1][1] != "0000-0123" {
		t.Fatalf("unexpected formatted values: %+v", wb.Sheets[0].Rows[1])
	}
}

func TestParseXLSXErrors(t *testing.T) {
	if _, err := ParseBytes(nil, ParseOptions{}); err == nil {
		t.Fatalf("expected error on empty payload")
	}
	ole2 := []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1, 0x00}
	if _, err := ParseBytes(ole2, ParseOptions{}); err == nil || !strings.Contains(err.Error(), "OLE2") {
		t.Fatalf("expected OLE2 error, got %v", err)
	}
}
