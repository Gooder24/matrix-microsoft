package py

import (
	"strings"
	"time"
	"unicode"

	"github.com/dlclark/regexp2"
)

// Re is a Python 3.13 regular expression on str, run by regexp2 (a backtracking engine like Python's sre): the
// pattern is written in Python's syntax and \s, \d, \w and \b get Python's Unicode meaning, case-insensitive letters
// Python's equivalents (i also matches İ and ı, s ſ, k the Kelvin sign).
type Re struct{ re, match, full *regexp2.Regexp }

var (
	wordClass  = class(tables.Word)
	spaceClass = class(tables.Space)
	digitClass string
)

func init() {
	var r [][2]rune
	for _, d := range tables.Decimal {
		r = append(r, [2]rune{d[0], d[1]})
	}
	digitClass = class(r)
}

// folds are the characters Python's IGNORECASE takes for an ASCII letter besides its two cases.
var folds = map[rune]string{'i': `İı`, 's': `ſ`, 'k': `K`}

// MustCompile translates and compiles a Python pattern; flags holds i (IGNORECASE), s (DOTALL) and m (MULTILINE).
func MustCompile(pattern, flags string) *Re {
	opts := regexp2.None
	if strings.Contains(flags, "s") {
		opts |= regexp2.Singleline
	}
	if strings.Contains(flags, "m") {
		opts |= regexp2.Multiline
	}
	t := translate(pattern, strings.Contains(flags, "i"))
	out := &Re{regexp2.MustCompile(t, opts), regexp2.MustCompile(`\A(?:`+t+`)`, opts), regexp2.MustCompile(`\A(?:`+t+`)\z`, opts)}
	for _, re := range []*regexp2.Regexp{out.re, out.match, out.full} {
		re.MatchTimeout = time.Minute
	}
	return out
}

func translate(p string, fold bool) string {
	var b strings.Builder
	rs := []rune(p)
	inClass := false
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case r == '\\' && i+1 < len(rs):
			i++
			e := rs[i]
			switch e {
			case 's':
				b.WriteString(wrap(spaceClass, inClass, false))
			case 'S':
				b.WriteString(wrap(spaceClass, inClass, true))
			case 'd':
				b.WriteString(wrap(digitClass, inClass, false))
			case 'D':
				b.WriteString(wrap(digitClass, inClass, true))
			case 'w':
				b.WriteString(wrap(wordClass, inClass, false))
			case 'W':
				b.WriteString(wrap(wordClass, inClass, true))
			case 'b':
				if inClass {
					panic("py: \\b in a class")
				}
				w := "[" + wordClass + "]"
				b.WriteString("(?:(?<=" + w + ")(?!" + w + ")|(?<!" + w + ")(?=" + w + "))")
			case 'A':
				b.WriteString(`\A`)
			case 'Z':
				b.WriteString(`\z`)
			case 'n', 't', 'r', 'f', 'v', '1', '2', '3', '4', '5', '6', '7', '8', '9': // line ends, tabs, backreferences
				if inClass && e >= '1' && e <= '9' {
					panic("py: an octal escape in a class")
				}
				b.WriteRune('\\')
				b.WriteRune(e)
			default:
				if unicode.IsLetter(e) || unicode.IsDigit(e) {
					panic("py: escape \\" + string(e) + " is not translated")
				}
				b.WriteRune('\\')
				b.WriteRune(e)
			}
		case r == '[' && !inClass:
			inClass = true
			b.WriteRune(r)
			if i+1 < len(rs) && rs[i+1] == '^' {
				b.WriteRune('^')
				i++
			}
			if i+1 < len(rs) && rs[i+1] == ']' { // a ] first is a character
				b.WriteString(`\]`)
				i++
			}
		case r == ']' && inClass:
			inClass = false
			b.WriteRune(r)
		case fold && r < 0x80 && unicode.IsLetter(r):
			if inClass {
				panic("py: a letter in a class of a case-insensitive pattern")
			}
			l := unicode.ToLower(r)
			b.WriteString("[" + string(l) + string(unicode.ToUpper(l)) + folds[l] + "]")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func wrap(body string, inClass, negate bool) string {
	if inClass {
		if negate {
			panic("py: a negated escape in a class")
		}
		return body
	}
	if negate {
		return "[^" + body + "]"
	}
	return "[" + body + "]"
}

// Match is one match: its groups, "" and false where a group took no part.
type Match struct{ m *regexp2.Match }

// Group is m.group(n); ok is false when the group did not take part (Python's None).
func (m *Match) Group(n int) (string, bool) {
	g := m.m.GroupByNumber(n)
	if g == nil || len(g.Captures) == 0 {
		return "", false
	}
	return g.String(), true
}

// G is m.group(n) or "".
func (m *Match) G(n int) string { s, _ := m.Group(n); return s }

// Search is re.search.
func (r *Re) Search(s string) *Match {
	m, err := r.re.FindStringMatch(s)
	if err != nil || m == nil {
		return nil
	}
	return &Match{m}
}

// FullMatch is re.fullmatch.
func (r *Re) FullMatch(s string) *Match {
	m, err := r.full.FindStringMatch(s)
	if err != nil || m == nil {
		return nil
	}
	return &Match{m}
}

// Match is re.match: a match at the start.
func (r *Re) Match(s string) *Match {
	m, err := r.match.FindStringMatch(s)
	if err != nil || m == nil {
		return nil
	}
	return &Match{m}
}

// Sub is re.sub with a function.
func (r *Re) Sub(s string, fn func(*Match) string) string {
	out, err := r.re.ReplaceFunc(s, func(m regexp2.Match) string { return fn(&Match{&m}) }, -1, -1)
	if err != nil {
		panic(err) // only the minute-long match timeout
	}
	return out
}

// SubStr is re.sub with a fixed replacement where \1 names group 1.
func (r *Re) SubStr(s, repl string) string {
	return r.Sub(s, func(m *Match) string {
		var b strings.Builder
		for i := 0; i < len(repl); i++ {
			if repl[i] == '\\' && i+1 < len(repl) && repl[i+1] >= '0' && repl[i+1] <= '9' {
				b.WriteString(m.G(int(repl[i+1] - '0')))
				i++
				continue
			}
			b.WriteByte(repl[i])
		}
		return b.String()
	})
}

// FindAll is re.findall of a pattern with one group: each match's group 1.
func (r *Re) FindAll(s string) []string {
	var out []string
	m, err := r.re.FindStringMatch(s)
	for err == nil && m != nil {
		out = append(out, (&Match{m}).G(1))
		m, err = r.re.FindNextMatch(m)
	}
	return out
}
