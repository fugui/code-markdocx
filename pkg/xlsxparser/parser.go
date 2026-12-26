package xlsxparser

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"

	"code-markdocx/pkg/docxparser"
)

const (
	DefaultMaxRows = 2000
	DefaultMaxCols = 40

	MergeStyleTopLeft    = "top_left"
	MergeStyleFill       = "fill"
	MergeStyleFillMarked = "fill_marked"
)

// ParseOptions controls selective sheet conversion and safety bounds for .xlsx files.
type ParseOptions struct {
	Sheets     []string // empty or ["all"] converts all sheets
	MaxRows    int      // default 2000
	MaxCols    int      // default 40 (beyond this, render as TSV fenced block)
	HeaderRows int      // 0 auto-detects first non-empty row; >0 merges first N rows
	MergeStyle string   // top_left (default) | fill | fill_marked
	ZipLimits  docxparser.ZipLimits
}

func (o ParseOptions) withDefaults() ParseOptions {
	if o.MaxRows <= 0 {
		o.MaxRows = DefaultMaxRows
	}
	if o.MaxCols <= 0 {
		o.MaxCols = DefaultMaxCols
	}
	switch strings.ToLower(strings.TrimSpace(o.MergeStyle)) {
	case MergeStyleFill:
		o.MergeStyle = MergeStyleFill
	case MergeStyleFillMarked:
		o.MergeStyle = MergeStyleFillMarked
	default:
		o.MergeStyle = MergeStyleTopLeft
	}
	return o
}

// SheetResult holds parsed rows and warnings for a single worksheet.
type SheetResult struct {
	Name       string
	Rows       [][]string
	TotalCols  int
	Truncated  bool
	RenderTSV  bool
	Warnings   []string
	HeaderRows int
}

// WorkbookResult holds all converted sheets and workbook-level warnings.
type WorkbookResult struct {
	Sheets   []SheetResult
	Warnings []string
}

type sheetMeta struct {
	Name   string
	RelID  string
	Target string
}

type mergeRange struct {
	startRow, startCol int
	endRow, endCol     int
}

// ParseFile parses an .xlsx file from disk using seekable safe zip reads.
func ParseFile(filePath string, opts ParseOptions) (*WorkbookResult, error) {
	opts = opts.withDefaults()
	sz, err := docxparser.OpenOOXMLZipFile(filePath, opts.ZipLimits, "xl/workbook.xml", ".xlsx")
	if err != nil {
		return nil, err
	}
	defer sz.Close()
	return parseSafeZip(sz, opts)
}

// ParseBytes parses an in-memory .xlsx payload with safe zip validation.
func ParseBytes(data []byte, opts ParseOptions) (*WorkbookResult, error) {
	opts = opts.withDefaults()
	sz, err := docxparser.OpenOOXMLZipBytes(data, opts.ZipLimits, "xl/workbook.xml", ".xlsx")
	if err != nil {
		return nil, err
	}
	return parseSafeZip(sz, opts)
}

func parseSafeZip(sz *docxparser.SafeZip, opts ParseOptions) (*WorkbookResult, error) {
	wbBytes, err := sz.ReadEntry("xl/workbook.xml")
	if err != nil {
		return nil, err
	}
	rels := make(map[string]string)
	if relBytes, err := sz.ReadEntry("xl/_rels/workbook.xml.rels"); err == nil {
		rels = parseWorkbookRels(relBytes)
	}
	sheetsMeta := parseWorkbookSheets(wbBytes, rels)
	if len(sheetsMeta) == 0 {
		return nil, fmt.Errorf("xlsx workbook contains no sheets")
	}

	var sharedStrings []string
	if sz.Has("xl/sharedStrings.xml") {
		rc, err := sz.OpenEntryStream("xl/sharedStrings.xml")
		if err == nil {
			sharedStrings = parseSharedStrings(rc)
			_ = rc.Close()
		}
	}

	var styles *workbookStyles
	if sz.Has("xl/styles.xml") {
		if stBytes, err := sz.ReadEntry("xl/styles.xml"); err == nil {
			styles = parseStyles(stBytes)
		}
	}

	selected, warnings := selectSheets(sheetsMeta, opts.Sheets)
	res := &WorkbookResult{Warnings: warnings}

	for _, meta := range selected {
		if meta.Target == "" || !sz.Has(meta.Target) {
			res.Warnings = append(res.Warnings, fmt.Sprintf("工作表 %q 对应 XML 缺失 (%s)", meta.Name, meta.Target))
			continue
		}
		rc, err := sz.OpenEntryStream(meta.Target)
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("打开工作表 %q 失败: %v", meta.Name, err))
			continue
		}
		sheet, err := parseWorksheet(meta.Name, rc, sharedStrings, styles, opts)
		_ = rc.Close()
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("解析工作表 %q 失败: %v", meta.Name, err))
			continue
		}
		res.Sheets = append(res.Sheets, sheet)
		res.Warnings = append(res.Warnings, sheet.Warnings...)
	}

	return res, nil
}

func selectSheets(all []sheetMeta, filter []string) ([]sheetMeta, []string) {
	if len(filter) == 0 {
		return all, nil
	}
	wantAll := false
	wantSet := make(map[string]bool, len(filter))
	for _, f := range filter {
		s := strings.TrimSpace(f)
		if s == "" {
			continue
		}
		if strings.EqualFold(s, "all") {
			wantAll = true
			break
		}
		wantSet[s] = true
	}
	if wantAll || len(wantSet) == 0 {
		return all, nil
	}
	var out []sheetMeta
	found := make(map[string]bool, len(wantSet))
	for _, m := range all {
		if wantSet[m.Name] {
			out = append(out, m)
			found[m.Name] = true
		}
	}
	var warnings []string
	for _, f := range filter {
		s := strings.TrimSpace(f)
		if s != "" && !strings.EqualFold(s, "all") && !found[s] {
			warnings = append(warnings, fmt.Sprintf("未找到指定工作表: %s", s))
		}
	}
	return out, warnings
}

func parseWorkbookRels(data []byte) map[string]string {
	rels := make(map[string]string)
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err == io.EOF || err != nil {
			break
		}
		if el, ok := tok.(xml.StartElement); ok && el.Name.Local == "Relationship" {
			id := attrVal(el.Attr, "Id")
			target := strings.ReplaceAll(attrVal(el.Attr, "Target"), "\\", "/")
			if id == "" || target == "" {
				continue
			}
			target = strings.TrimPrefix(target, "/")
			if !strings.HasPrefix(target, "xl/") {
				target = path.Clean(path.Join("xl", target))
			} else {
				target = path.Clean(target)
			}
			rels[id] = target
		}
	}
	return rels
}

func parseWorkbookSheets(data []byte, rels map[string]string) []sheetMeta {
	var sheets []sheetMeta
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err == io.EOF || err != nil {
			break
		}
		if el, ok := tok.(xml.StartElement); ok && el.Name.Local == "sheet" {
			name := attrVal(el.Attr, "name")
			rid := attrVal(el.Attr, "id")
			target := rels[rid]
			if target == "" {
				idx := len(sheets) + 1
				target = fmt.Sprintf("xl/worksheets/sheet%d.xml", idx)
			}
			sheets = append(sheets, sheetMeta{Name: name, RelID: rid, Target: target})
		}
	}
	return sheets
}

func parseSharedStrings(r io.Reader) []string {
	var out []string
	dec := xml.NewDecoder(r)
	inSI := false
	inT := false
	var buf strings.Builder
	for {
		tok, err := dec.Token()
		if err == io.EOF || err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "si":
				inSI = true
				buf.Reset()
			case "t":
				if inSI {
					inT = true
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				inT = false
			case "si":
				if inSI {
					out = append(out, buf.String())
					inSI = false
				}
			}
		case xml.CharData:
			if inSI && inT {
				buf.Write(t)
			}
		}
	}
	return out
}

func parseWorksheet(name string, r io.Reader, sharedStrings []string, styles *workbookStyles, opts ParseOptions) (SheetResult, error) {
	sheet := SheetResult{
		Name:       name,
		HeaderRows: opts.HeaderRows,
	}
	dec := xml.NewDecoder(r)

	rowCells := make(map[int]string)
	var merges []mergeRange
	rowCount := 0
	maxCol := 0

	inRow := false
	currentRowIdx := 0 // 0-based
	inCell := false
	cellColIdx := 0
	cellType := ""
	cellStyleIdx := -1
	inValue := false
	inInlineT := false
	var valBuf strings.Builder
	// Keep raw row map by 0-based row index so merges can be applied accurately.
	type rawRow struct {
		idx   int
		cells map[int]string
	}
	var rawRows []rawRow
	truncated := false

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return sheet, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "row":
				if rowCount >= opts.MaxRows {
					truncated = true
					continue
				}
				inRow = true
				cellColIdx = 0
				rowCells = make(map[int]string)
				if rStr := attrVal(t.Attr, "r"); rStr != "" {
					if rn, err := strconv.Atoi(rStr); err == nil && rn > 0 {
						currentRowIdx = rn - 1
					} else {
						currentRowIdx = rowCount
					}
				} else {
					currentRowIdx = rowCount
				}
			case "c":
				if !inRow || truncated {
					continue
				}
				inCell = true
				cellType = attrVal(t.Attr, "t")
				ref := attrVal(t.Attr, "r")
				if ref != "" {
					cellColIdx = parseCellCol(ref)
				}
				cellStyleIdx = -1
				if sStr := attrVal(t.Attr, "s"); sStr != "" {
					if idx, err := strconv.Atoi(sStr); err == nil {
						cellStyleIdx = idx
					}
				}
				valBuf.Reset()
			case "v":
				if inCell {
					inValue = true
				}
			case "t":
				if inCell && cellType == "inlineStr" {
					inInlineT = true
				}
			case "mergeCell":
				if ref := attrVal(t.Attr, "ref"); ref != "" {
					if mr, ok := parseMergeRange(ref); ok {
						merges = append(merges, mr)
					}
				}
			}
		case xml.CharData:
			if inCell && (inValue || inInlineT) {
				valBuf.Write(t)
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "v":
				inValue = false
			case "t":
				inInlineT = false
			case "c":
				if inCell {
					val := decodeCellValue(cellType, valBuf.String(), cellStyleIdx, sharedStrings, styles)
					if val != "" {
						rowCells[cellColIdx] = val
						if cellColIdx+1 > maxCol {
							maxCol = cellColIdx + 1
						}
					}
					cellColIdx++
					inCell = false
				}
			case "row":
				if inRow {
					if len(rowCells) > 0 {
						rawRows = append(rawRows, rawRow{idx: currentRowIdx, cells: rowCells})
					}
					rowCount++
					inRow = false
				}
			}
		}
	}

	if truncated {
		sheet.Truncated = true
		sheet.Warnings = append(sheet.Warnings, fmt.Sprintf("工作表 %q 超过最大行数限制 (%d)，已截断", name, opts.MaxRows))
	}

	if len(rawRows) == 0 {
		return sheet, nil
	}

	// Build row-index lookup for applying merged cells accurately.
	rowMap := make(map[int]map[int]string, len(rawRows))
	maxRowIdx := 0
	for _, rr := range rawRows {
		rowMap[rr.idx] = rr.cells
		if rr.idx > maxRowIdx {
			maxRowIdx = rr.idx
		}
	}

	headerLimit := opts.HeaderRows
	if headerLimit == 0 {
		headerLimit = 1
	}

	for _, mr := range merges {
		if mr.startRow > maxRowIdx {
			continue
		}
		topRow := rowMap[mr.startRow]
		val := ""
		if topRow != nil {
			val = topRow[mr.startCol]
		}
		if val == "" {
			continue
		}
		endR := mr.endRow
		if endR > maxRowIdx {
			endR = maxRowIdx
		}
		for rIdx := mr.startRow; rIdx <= endR; rIdx++ {
			cells, ok := rowMap[rIdx]
			if !ok {
				continue
			}
			for cIdx := mr.startCol; cIdx <= mr.endCol; cIdx++ {
				if rIdx == mr.startRow && cIdx == mr.startCol {
					continue
				}
				if _, exists := cells[cIdx]; !exists {
					if rIdx < rawRows[0].idx+headerLimit {
						cells[cIdx] = val
					} else {
						switch opts.MergeStyle {
						case MergeStyleFill:
							cells[cIdx] = val
						case MergeStyleFillMarked:
							cells[cIdx] = val + " (merged)"
						default:
							// top_left: keep value only in origin cell; leave merged data sub-cells blank
							continue
						}
					}
					if cIdx+1 > maxCol {
						maxCol = cIdx + 1
					}
				}
			}
		}
	}

	sheet.TotalCols = maxCol
	if maxCol > opts.MaxCols {
		sheet.RenderTSV = true
		sheet.Warnings = append(sheet.Warnings, fmt.Sprintf("工作表 %q 列数 (%d) 超过上限 (%d)，已降级为 TSV 代码块", name, maxCol, opts.MaxCols))
	}

	rows := make([][]string, 0, len(rawRows))
	for _, rr := range rawRows {
		row := make([]string, maxCol)
		for cIdx, v := range rr.cells {
			if cIdx >= 0 && cIdx < maxCol {
				row[cIdx] = v
			}
		}
		rows = append(rows, row)
	}

	if opts.HeaderRows > 1 && len(rows) >= opts.HeaderRows {
		mergedHeader := make([]string, maxCol)
		for c := 0; c < maxCol; c++ {
			var parts []string
			seen := ""
			for r := 0; r < opts.HeaderRows; r++ {
				val := strings.TrimSpace(rows[r][c])
				if val != "" && val != seen {
					parts = append(parts, val)
					seen = val
				}
			}
			mergedHeader[c] = strings.Join(parts, " / ")
		}
		rows = append([][]string{mergedHeader}, rows[opts.HeaderRows:]...)
	}

	sheet.Rows = rows
	return sheet, nil
}

func decodeCellValue(cellType, raw string, styleIdx int, sharedStrings []string, styles *workbookStyles) string {
	switch cellType {
	case "s":
		idx, err := strconv.Atoi(strings.TrimSpace(raw))
		if err == nil && idx >= 0 && idx < len(sharedStrings) {
			return sharedStrings[idx]
		}
		return raw
	case "b":
		if strings.TrimSpace(raw) == "1" {
			return "TRUE"
		}
		return "FALSE"
	case "inlineStr", "str", "e":
		return raw
	default:
		// Numeric or cached formula result: preserve leading zeros for pure zero formats.
		return styles.formatValueWithStyle(raw, styleIdx)
	}
}

func parseCellCol(ref string) int {
	col := 0
	for i := 0; i < len(ref); i++ {
		ch := ref[i]
		if ch >= 'A' && ch <= 'Z' {
			col = col*26 + int(ch-'A'+1)
		} else if ch >= 'a' && ch <= 'z' {
			col = col*26 + int(ch-'a'+1)
		} else {
			break
		}
	}
	if col > 0 {
		return col - 1
	}
	return 0
}

func parseCellRef(ref string) (row, col int, ok bool) {
	ref = strings.TrimSpace(ref)
	i := 0
	for i < len(ref) && ((ref[i] >= 'A' && ref[i] <= 'Z') || (ref[i] >= 'a' && ref[i] <= 'z')) {
		i++
	}
	if i == 0 || i >= len(ref) {
		return 0, 0, false
	}
	col = parseCellCol(ref[:i])
	rn, err := strconv.Atoi(ref[i:])
	if err != nil || rn <= 0 {
		return 0, 0, false
	}
	return rn - 1, col, true
}

func parseMergeRange(ref string) (mergeRange, bool) {
	parts := strings.SplitN(ref, ":", 2)
	if len(parts) != 2 {
		return mergeRange{}, false
	}
	sr, sc, ok1 := parseCellRef(parts[0])
	er, ec, ok2 := parseCellRef(parts[1])
	if !ok1 || !ok2 || er < sr || ec < sc {
		return mergeRange{}, false
	}
	return mergeRange{startRow: sr, startCol: sc, endRow: er, endCol: ec}, true
}

func attrVal(attrs []xml.Attr, local string) string {
	for _, a := range attrs {
		if a.Name.Local == local {
			return a.Value
		}
	}
	return ""
}

// RenderMarkdown renders the parsed workbook into clean Markdown sections.
func (w *WorkbookResult) RenderMarkdown(title string) string {
	var b strings.Builder
	if strings.TrimSpace(title) != "" {
		b.WriteString("# ")
		b.WriteString(strings.TrimSpace(title))
		b.WriteString("\n\n")
	}
	for _, sh := range w.Sheets {
		b.WriteString("## ")
		b.WriteString(strings.TrimSpace(sh.Name))
		b.WriteString("\n\n")
		if len(sh.Rows) == 0 {
			b.WriteString("_（空工作表）_\n\n")
			continue
		}
		if sh.RenderTSV {
			b.WriteString("```tsv\n")
			for _, row := range sh.Rows {
				escaped := make([]string, len(row))
				for i, c := range row {
					escaped[i] = strings.ReplaceAll(strings.ReplaceAll(c, "\r\n", " "), "\n", " ")
				}
				b.WriteString(strings.Join(escaped, "\t"))
				b.WriteString("\n")
			}
			b.WriteString("```\n\n")
		} else {
			writeGFMTable(&b, sh.Rows)
			b.WriteString("\n")
		}
		for _, warn := range sh.Warnings {
			b.WriteString("> [!WARNING]\n> ")
			b.WriteString(warn)
			b.WriteString("\n\n")
		}
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

func writeGFMTable(b *strings.Builder, rows [][]string) {
	cols := len(rows[0])
	if cols == 0 {
		return
	}
	writeRow := func(r []string) {
		b.WriteByte('|')
		for i := 0; i < cols; i++ {
			cell := ""
			if i < len(r) {
				cell = sanitizeMDCell(r[i])
			}
			b.WriteByte(' ')
			b.WriteString(cell)
			b.WriteString(" |")
		}
		b.WriteByte('\n')
	}
	writeRow(rows[0])
	b.WriteByte('|')
	for i := 0; i < cols; i++ {
		b.WriteString(" :--- |")
	}
	b.WriteByte('\n')
	for _, r := range rows[1:] {
		writeRow(r)
	}
}

func sanitizeMDCell(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "<br>")
	s = strings.ReplaceAll(s, "\n", "<br>")
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.TrimSpace(s)
}
