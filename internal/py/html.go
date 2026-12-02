package py

import (
	_ "embed"
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"
)

// tables.json is from Python 3.13 itself: html.entities.html5, html's invalid character references and the default
// tables of mimetypes, in their order.
//
//go:embed tables.json
var tablesJSON []byte

var data struct {
	Types           [][2]string `json:"types"`
	Common          [][2]string `json:"common"`
	Suffix          [][2]string `json:"suffix"`
	Encodings       [][2]string `json:"encodings"`
	HTML5           [][2]string `json:"html5"`
	InvalidCharrefs [][]any     `json:"invalid_charrefs"`
	InvalidPoints   []int64     `json:"invalid_codepoints"`
}

var (
	html5         = map[string]string{}
	invalidRefs   = map[int64]string{}
	invalidPoints = map[int64]bool{}
)

func init() {
	if err := json.Unmarshal(tablesJSON, &data); err != nil {
		panic(err)
	}
	for _, e := range data.HTML5 {
		html5[e[0]] = e[1]
	}
	for _, e := range data.InvalidCharrefs {
		invalidRefs[int64(e[0].(float64))] = e[1].(string)
	}
	for _, n := range data.InvalidPoints {
		invalidPoints[n] = true
	}
	mimeInit()
}

var charref = regexp.MustCompile(`&(#[0-9]+;?|#[xX][0-9a-fA-F]+;?|[^\t\n\f <&#;]{1,32};?)`)

// Unescape is html.unescape: HTML 5's named and numeric character references, valid or not, as browsers read them.
func Unescape(s string) string {
	if !strings.Contains(s, "&") {
		return s
	}
	return charref.ReplaceAllStringFunc(s, func(m string) string {
		ref := m[1:]
		if ref[0] == '#' {
			var digits string
			base := 10
			if ref[1] == 'x' || ref[1] == 'X' {
				digits, base = strings.TrimRight(ref[2:], ";"), 16
			} else {
				digits = strings.TrimRight(ref[1:], ";")
			}
			num, big := int64(0), false
			for _, c := range digits {
				d := int64(strings.IndexRune("0123456789abcdef", c|0x20))
				num = num*int64(base) + d
				if num > 0x10FFFF {
					big = true
					break
				}
			}
			if !big {
				if r, ok := invalidRefs[num]; ok {
					return r
				}
			}
			if big || 0xD800 <= num && num <= 0xDFFF {
				return "�"
			}
			if invalidPoints[num] {
				return ""
			}
			return string(rune(num))
		}
		if v, ok := html5[ref]; ok {
			return v
		}
		// the longest name that is one, as the standard reads it
		n := utf8.RuneCountInString(ref)
		rs := []rune(ref)
		for x := n - 1; x > 1; x-- {
			if v, ok := html5[string(rs[:x])]; ok {
				return v + string(rs[x:])
			}
		}
		return "&" + ref
	})
}

// Escape is html.escape(s, quote).
func Escape(s string, quote bool) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	if quote {
		s = strings.ReplaceAll(s, `"`, "&quot;")
		s = strings.ReplaceAll(s, "'", "&#x27;")
	}
	return s
}
