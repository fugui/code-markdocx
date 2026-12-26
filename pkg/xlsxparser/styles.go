package xlsxparser

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"strconv"
	"strings"
)

type workbookStyles struct {
	customNumFmts map[int]string
	xfNumFmtIDs   []int
}

// builtInNumFmts maps standard OOXML built-in numeric format IDs relevant to leading zeros.
var builtInNumFmts = map[int]string{
	49: "@", // Text
}

func parseStyles(data []byte) *workbookStyles {
	st := &workbookStyles{
		customNumFmts: make(map[int]string),
	}
	if len(data) == 0 {
		return st
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	inCellXfs := false
	for {
		tok, err := dec.Token()
		if err == io.EOF || err != nil {
			break
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "numFmt":
				idStr := attrVal(el.Attr, "numFmtId")
				code := attrVal(el.Attr, "formatCode")
				if id, err := strconv.Atoi(idStr); err == nil && code != "" {
					st.customNumFmts[id] = code
				}
			case "cellXfs":
				inCellXfs = true
			case "xf":
				if inCellXfs {
					idStr := attrVal(el.Attr, "numFmtId")
					id, _ := strconv.Atoi(idStr)
					st.xfNumFmtIDs = append(st.xfNumFmtIDs, id)
				}
			}
		case xml.EndElement:
			if el.Name.Local == "cellXfs" {
				inCellXfs = false
			}
		}
	}
	return st
}

// formatValueWithStyle preserves leading zeros for pure zero-padded numeric formats (e.g. "00", "0000").
func (st *workbookStyles) formatValueWithStyle(rawVal string, styleIdx int) string {
	if st == nil || styleIdx < 0 || styleIdx >= len(st.xfNumFmtIDs) {
		return rawVal
	}
	fmtID := st.xfNumFmtIDs[styleIdx]
	code := st.customNumFmts[fmtID]
	if code == "" {
		code = builtInNumFmts[fmtID]
	}
	if code == "" || code == "@" {
		return rawVal
	}
	// Strip quoted literals and section separators (take positive section).
	pos := strings.SplitN(code, ";", 2)[0]
	clean := strings.TrimSpace(pos)
	if isPureZeroFormat(clean) {
		return applyZeroPad(rawVal, len(clean))
	}
	// Support prefix + pure zeros, e.g., "\"0\"00" or simple text prefix? Handle pure 0s with optional decimal like 0.00.
	return rawVal
}

func isPureZeroFormat(code string) bool {
	if len(code) < 2 {
		return false
	}
	for _, r := range code {
		if r != '0' {
			return false
		}
	}
	return true
}

func applyZeroPad(raw string, width int) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return raw
	}
	// Parse integer (handle Excel floats like "1.0" or scientific notation carefully).
	if i, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		if i < 0 {
			return fmt.Sprintf("-%0*d", width-1, -i)
		}
		return fmt.Sprintf("%0*d", width, i)
	}
	if f, err := strconv.ParseFloat(trimmed, 64); err == nil && f == float64(int64(f)) {
		i := int64(f)
		if i < 0 {
			return fmt.Sprintf("-%0*d", width-1, -i)
		}
		return fmt.Sprintf("%0*d", width, i)
	}
	return raw
}
