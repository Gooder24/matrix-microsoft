package py

import (
	_ "embed"
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// unicode.json is Python 3.13's own idea of \w (str.isalnum() or _), \d (str.isdecimal(), with each digit's value)
// and \s (str.isspace()), dumped from the Python the bridge ran on, so Go's newer Unicode tables change nothing.
//
//go:embed unicode.json
var unicodeJSON []byte

type unicodeTables struct {
	Word    [][2]rune `json:"word"`
	Decimal [][3]rune `json:"decimal"`
	Space   [][2]rune `json:"space"`
}

// tables is set before the package's other variables that use it (the regular expressions' classes) and before any
// init.
var tables = func() (t unicodeTables) {
	if err := json.Unmarshal(unicodeJSON, &t); err != nil {
		panic(err)
	}
	return t
}()

func in(r rune, ranges [][2]rune) bool {
	i := sort.Search(len(ranges), func(i int) bool { return ranges[i][1] >= r })
	return i < len(ranges) && ranges[i][0] <= r
}

// IsWord is Python's \w for one character.
func IsWord(r rune) bool { return in(r, tables.Word) }

// IsSpace is Python's \s and str.isspace for one character.
func IsSpace(r rune) bool { return in(r, tables.Space) }

// Decimal is the value of a character Python's \d takes, or -1.
func Decimal(r rune) int {
	i := sort.Search(len(tables.Decimal), func(i int) bool { return tables.Decimal[i][1] >= r })
	if i < len(tables.Decimal) && tables.Decimal[i][0] <= r {
		return int(tables.Decimal[i][2] + r - tables.Decimal[i][0])
	}
	return -1
}

// class writes ranges as the body of a regexp2 character class.
func class(ranges [][2]rune) string {
	var b strings.Builder
	one := func(r rune) {
		if r < 0x10000 {
			b.WriteString(`\u` + strconv.FormatInt(int64(r)+0x10000, 16)[1:])
		} else {
			b.WriteRune(r)
		}
	}
	for _, rg := range ranges {
		if rg[0] < 0x10000 && rg[1] >= 0x10000 { // regexp2 escapes reach only the BMP
			one(rg[0])
			b.WriteString(`-￿`)
			rg[0] = 0x10000
		}
		one(rg[0])
		if rg[1] != rg[0] {
			b.WriteByte('-')
			one(rg[1])
		}
	}
	return b.String()
}

// Strip is str.strip() without arguments.
func Strip(s string) string { return strings.TrimFunc(s, IsSpace) }

// Lower is str.lower(): Unicode's full lowercase, where İ (U+0130) becomes i and a combining dot, and Σ at the end of
// a word ς.
func Lower(s string) string {
	if isASCII(s) {
		return strings.ToLower(s)
	}
	rs := []rune(s)
	var b strings.Builder
	for i, r := range rs {
		switch {
		case r == 0x130:
			b.WriteString("i\u0307")
		case r == 0x3a3 && finalSigma(rs, i):
			b.WriteRune(0x3c2)
		default:
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func cased(r rune) bool {
	return unicode.In(r, unicode.Lu, unicode.Ll, unicode.Lt) || unicode.In(r, unicode.Other_Lowercase, unicode.Other_Uppercase)
}

func caseIgnorable(r rune) bool {
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk) || strings.ContainsRune("'.:^`\u00b7\u2018\u2019\u2024\u2027", r)
}

// finalSigma: a cased letter before (case-ignorable ones skipped) and none after.
func finalSigma(rs []rune, i int) bool {
	j := i - 1
	for j >= 0 && caseIgnorable(rs[j]) {
		j--
	}
	if j < 0 || !cased(rs[j]) {
		return false
	}
	k := i + 1
	for k < len(rs) && caseIgnorable(rs[k]) {
		k++
	}
	return k == len(rs) || !cased(rs[k])
}

// Truthy is Python's bool() of a decoded JSON value.
func Truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case int64:
		return x != 0
	case float64:
		return x != 0
	case Obj:
		return len(x) > 0
	case []any:
		return len(x) > 0
	case json.RawMessage:
		return true // a whole number too large for int64 is never 0
	}
	return true
}

// Str is Python's str() of a decoded JSON value.
func Str(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case json.RawMessage:
		return string(x)
	case float64:
		if math.IsInf(x, 1) {
			return "inf"
		} else if math.IsInf(x, -1) {
			return "-inf"
		} else if math.IsNaN(x) {
			return "nan"
		}
		return float(x)
	case Obj:
		return repr(x)
	case []any:
		return repr(x)
	}
	return string(Marshal(v))
}

// repr is Python's repr() of a list or dict from JSON (what str() of one gives).
func repr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return reprString(x)
	case Obj:
		var b strings.Builder
		b.WriteByte('{')
		for i, kv := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(reprString(kv.K) + ": " + repr(kv.V))
		}
		b.WriteByte('}')
		return b.String()
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = repr(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return Str(v)
}

// reprString is repr() of a str: single quotes unless the text has ' and no ", Python's escapes.
func reprString(s string) string {
	q := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = '"'
	}
	var b strings.Builder
	b.WriteByte(q)
	for _, r := range s {
		switch {
		case r == rune(q) || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			b.WriteString(`\x` + strconv.FormatInt(int64(r)+0x100, 16)[1:])
		case r >= 0x80 && !printable(r):
			switch {
			case r <= 0xff:
				b.WriteString(`\x` + strconv.FormatInt(int64(r)+0x100, 16)[1:])
			case r <= 0xffff:
				b.WriteString(`\u` + strconv.FormatInt(int64(r)+0x10000, 16)[1:])
			default:
				b.WriteString(`\U` + strconv.FormatInt(int64(r)+0x100000000, 16)[1:])
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(q)
	return b.String()
}

// printable is close to str.isprintable for one character: not a control, format, separator other than the space,
// surrogate, private use or unassigned character.
func printable(r rune) bool {
	if r == ' ' {
		return true
	}
	return !unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zs, unicode.Zl, unicode.Zp, unicode.Co, unicode.Cs) && unicode.In(r,
		unicode.L, unicode.M, unicode.N, unicode.P, unicode.S)
}

// Or is str(v or ""): an empty, zero or missing value is "".
func Or(v any) string {
	if !Truthy(v) {
		return ""
	}
	return Str(v)
}

// Get is (v or {}).get(k) for a JSON object; anything that is no object has no keys.
func Get(v any, keys ...string) any {
	for _, k := range keys {
		o, ok := v.(Obj)
		if !ok {
			return nil
		}
		v = o.Get(k)
	}
	return v
}

// Dict is v if it is a JSON object, else an empty one ((v or {}) where v is never another truthy type).
func Dict(v any) Obj {
	if o, ok := v.(Obj); ok {
		return o
	}
	return Obj{}
}

// List is v if it is a JSON array, else none.
func List(v any) []any {
	if a, ok := v.([]any); ok {
		return a
	}
	return nil
}

// Set puts k into the object (replacing its value, or adding it last).
func (o Obj) Set(k string, v any) Obj {
	for i := range o {
		if o[i].K == k {
			o[i].V = v
			return o
		}
	}
	return append(o, KV{k, v})
}

// Has says whether k is a key.
func (o Obj) Has(k string) bool {
	for _, kv := range o {
		if kv.K == k {
			return true
		}
	}
	return false
}

func unhex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// Unquote is urllib.parse.unquote: %XX escapes become bytes, a broken escape stays as it is, and bytes that are
// not UTF-8 become U+FFFD.
func Unquote(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var out []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := unhex(s[i+1])
			lo, ok2 := unhex(s[i+2])
			if ok1 && ok2 {
				out = append(out, hi<<4|lo)
				i += 2
				continue
			}
		}
		out = append(out, s[i])
	}
	return strings.ToValidUTF8(string(out), "�")
}

// Quote is urllib.parse.quote(s, safe=""): every byte but letters, digits and _.-~ as %XX.
func Quote(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("_.-~", c) >= 0 {
			b.WriteByte(c)
		} else {
			b.WriteString("%" + strings.ToUpper(strconv.FormatInt(int64(c)+0x100, 16)[1:]))
		}
	}
	return b.String()
}

// quotePlus is quote_plus(s, safe=""), what urlencode uses: spaces as +.
func quotePlus(s string) string {
	return strings.ReplaceAll(Quote(strings.ReplaceAll(s, " ", "\x00")), "%00", "+")
}

// URLEncode is urllib.parse.urlencode of pairs in their order.
func URLEncode(pairs ...[2]string) string {
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = quotePlus(p[0]) + "=" + quotePlus(p[1])
	}
	return strings.Join(parts, "&")
}

// ParseQS is dict((k, v[0]) for k, v in urllib.parse.parse_qs(qs).items()): the first value of each name; pairs
// without "=" or with an empty value are left out, + is a space.
func ParseQS(qs string) map[string]string {
	out := map[string]string{}
	for _, pair := range strings.Split(qs, "&") {
		if pair == "" {
			continue
		}
		name, value, ok := strings.Cut(pair, "=")
		if !ok || value == "" {
			continue
		}
		k := Unquote(strings.ReplaceAll(name, "+", " "))
		if _, seen := out[k]; !seen {
			out[k] = Unquote(strings.ReplaceAll(value, "+", " "))
		}
	}
	return out
}

// Runes cuts s to its first n characters (Python's s[:n]).
func Runes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// Int is int() of a run of Python decimal digits (what \d+ took), or false when it is too large for int64.
func Int(s string) (int64, bool) {
	var n int64
	for _, r := range s {
		d := Decimal(r)
		if d < 0 || n > (math.MaxInt64-int64(d))/10 {
			return 0, false
		}
		n = n*10 + int64(d)
	}
	return n, true
}

// Float is float() of a string: Python's spelling (spaces around, _ between digits, inf, nan, any digits Python
// counts as decimal).
func ParseFloat(s string) (float64, bool) {
	s = Strip(s)
	var b strings.Builder
	prev := rune(0)
	for i, r := range s {
		if r == '_' {
			next, _ := utf8.DecodeRuneInString(s[i+1:])
			if Decimal(prev) < 0 || Decimal(next) < 0 {
				return 0, false
			}
			prev = r
			continue
		}
		if d := Decimal(r); d >= 0 {
			b.WriteByte(byte('0' + d))
		} else if r < 0x80 {
			b.WriteRune(r)
		} else {
			return 0, false
		}
		prev = r
	}
	t := strings.ToLower(b.String())
	switch strings.TrimLeft(t, "+-") {
	case "inf", "infinity":
		if strings.HasPrefix(t, "-") {
			return math.Inf(-1), true
		}
		return math.Inf(1), true
	case "nan":
		return math.NaN(), true
	}
	if t == "" || strings.ContainsAny(t, "xpn") || strings.HasPrefix(strings.TrimLeft(t, "+-"), "i") {
		return 0, false
	}
	f, err := strconv.ParseFloat(t, 64)
	if err != nil && !math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}
