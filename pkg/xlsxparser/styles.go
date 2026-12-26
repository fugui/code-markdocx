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

// formatValueWithStyle preserves leading zeros for pure zero-padded numeric formats
// (e.g. "00", "0000") as well as literal prefix/suffix or fixed-separator zero templates
// (e.g. "\"EV-\"0000", "\"0\"0000", "0000-0000", "00_00").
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
	pos := strings.TrimSpace(strings.SplitN(code, ";", 2)[0])
	if isPureZeroFormat(pos) {
		return applyZeroPad(rawVal, len(pos))
	}
	if formatted, ok := formatZeroTemplate(rawVal, pos); ok {
		return formatted
	}
	return rawVal
}

// formatZeroTemplate handles Excel custom formats composed strictly of '0' placeholders,
// quoted literal strings, and simple separators ('-', '_', '/', ':', ' ').
func formatZeroTemplate(raw, tmpl string) (string, bool) {
	type token struct {
		isZero bool
		lit    string
	}
	var tokens []token
	zeroCount := 0
	inQuote := false
	for i := 0; i < len(tmpl); i++ {
		ch := tmpl[i]
		if ch == '"' {
			inQuote = !inQuote
			continue
		}
		if inQuote {
			tokens = append(tokens, token{lit: string(ch)})
			continue
		}
		switch ch {
		case '0':
			tokens = append(tokens, token{isZero: true})
			zeroCount++
		case '-', '_', '/', ':', ' ':
			tokens = append(tokens, token{lit: string(ch)})
		case '\\':
			if i+1 < len(tmpl) {
				i++
				tokens = append(tokens, token{lit: string(tmpl[i])})
			}
		default:
			return "", false
		}
	}
	if zeroCount < 2 {
		return "", false
	}
	padded := applyZeroPad(raw, zeroCount)
	if padded == raw && !isAllDigits(strings.TrimSpace(raw)) {
		return "", false
	}
	// If value is negative, keep sign prefix outside template.
	sign := ""
	digits := padded
	if strings.HasPrefix(digits, "-") {
		sign = "-"
		digits = digits[1:]
		if len(digits) < zeroCount {
			digits = strings.Repeat("0", zeroCount-len(digits)) + digits
		}
	}
	// If integer exceeds template width, prepend extra digits into the first '0' slot.
	extra := 0
	if len(digits) > zeroCount {
		extra = len(digits) - zeroCount
	}
	var out strings.Builder
	out.WriteString(sign)
	dIdx := 0
	firstZero := true
	for _, tk := range tokens {
		if tk.isZero {
			if firstZero && extra > 0 {
				out.WriteString(digits[dIdx : dIdx+extra])
				dIdx += extra
			}
			firstZero = false
			if dIdx < len(digits) {
				out.WriteByte(digits[dIdx])
				dIdx++
			}
		} else {
			out.WriteString(tk.lit)
		}
	}
	return out.String(), true
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 0 && c == '-' && len(s) > 1 {
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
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
