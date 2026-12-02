package py

import "strings"

// Address is one (realname, address) pair of email.utils.getaddresses.
type Address struct{ Name, Addr string }

// GetAddresses is email.utils.getaddresses([value]) of Python 3.13.5 (strict): the old _parseaddr parser, with the
// checks that give [("", "")] for a value it would read as more addresses than it has.
func GetAddresses(value string) []Address {
	if !checkParenthesis(value) {
		value = "('', '')"
	}
	var result []Address
	for _, a := range addrList(value) {
		if strings.Contains(a.Addr, "[") {
			a = Address{}
		}
		result = append(result, a)
	}
	n := 1 + strings.Count(stripQuotedRealnames(value), ",")
	if len(result) != n {
		return []Address{{}}
	}
	return result
}

type escaped struct {
	pos int
	ch  string
}

func iterEscaped(rs []rune) []escaped {
	var out []escaped
	esc, pos := false, 0
	for i, c := range rs {
		pos = i
		switch {
		case esc:
			out = append(out, escaped{i, `\` + string(c)})
			esc = false
		case c == '\\':
			esc = true
		default:
			out = append(out, escaped{i, string(c)})
		}
	}
	if esc {
		out = append(out, escaped{pos, `\`})
	}
	return out
}

func stripQuotedRealnames(addr string) string {
	if !strings.Contains(addr, `"`) {
		return addr
	}
	rs := []rune(addr)
	start, open := 0, -1
	var b strings.Builder
	for _, e := range iterEscaped(rs) {
		if e.ch == `"` {
			if open < 0 {
				open = e.pos
			} else {
				if start != open {
					b.WriteString(string(rs[start:open]))
				}
				start, open = e.pos+1, -1
			}
		}
	}
	if start < len(rs) {
		b.WriteString(string(rs[start:]))
	}
	return b.String()
}

func checkParenthesis(addr string) bool {
	opens := 0
	for _, e := range iterEscaped([]rune(stripQuotedRealnames(addr))) {
		switch e.ch {
		case "(":
			opens++
		case ")":
			opens--
			if opens < 0 {
				return false
			}
		}
	}
	return opens == 0
}

// addrParser is _parseaddr.AddrlistClass.
type addrParser struct {
	f        []rune
	pos      int
	comments []string
}

const (
	specials   = "()<>@,:;.\"[]"
	lws        = " \t"
	crlf       = "\r\n"
	fws        = lws + crlf
	atomends   = specials + lws + crlf
	phraseends = "()<>@,:;\"[]" + lws + crlf
)

func addrList(field string) []Address {
	p := &addrParser{f: []rune(field)}
	var out []Address
	for p.pos < len(p.f) {
		if ad := p.address(); len(ad) > 0 {
			out = append(out, ad...)
		} else {
			out = append(out, Address{})
		}
	}
	return out
}

func (p *addrParser) at() rune { return p.f[p.pos] }

func (p *addrParser) isIn(set string) bool { return strings.ContainsRune(set, p.at()) }

func (p *addrParser) gotonext() string {
	var ws []rune
	for p.pos < len(p.f) {
		switch {
		case p.isIn(lws + "\n\r"):
			if !p.isIn("\n\r") {
				ws = append(ws, p.at())
			}
			p.pos++
		case p.at() == '(':
			p.comments = append(p.comments, p.comment())
		default:
			return string(ws)
		}
	}
	return string(ws)
}

func (p *addrParser) address() []Address {
	p.comments = nil
	p.gotonext()
	oldpos, oldcl := p.pos, p.comments
	plist := p.phraselist()
	p.gotonext()
	var out []Address
	switch {
	case p.pos >= len(p.f):
		if len(plist) > 0 {
			out = []Address{{strings.Join(p.comments, " "), plist[0]}}
		}
	case p.isIn(".@"):
		p.pos, p.comments = oldpos, oldcl
		spec := p.addrspec()
		out = []Address{{strings.Join(p.comments, " "), spec}}
	case p.at() == ':':
		p.pos++
		for p.pos < len(p.f) {
			p.gotonext()
			if p.pos < len(p.f) && p.at() == ';' {
				p.pos++
				break
			}
			out = append(out, p.address()...)
		}
	case p.at() == '<':
		route := p.routeaddr()
		if len(p.comments) > 0 {
			out = []Address{{strings.Join(plist, " ") + " (" + strings.Join(p.comments, " ") + ")", route}}
		} else {
			out = []Address{{strings.Join(plist, " "), route}}
		}
	default:
		if len(plist) > 0 {
			out = []Address{{strings.Join(p.comments, " "), plist[0]}}
		} else if p.isIn(specials) {
			p.pos++
		}
	}
	p.gotonext()
	if p.pos < len(p.f) && p.at() == ',' {
		p.pos++
	}
	return out
}

func (p *addrParser) routeaddr() string {
	expect := false
	p.pos++
	p.gotonext()
	ad := ""
	for p.pos < len(p.f) {
		switch {
		case expect:
			p.domain()
			expect = false
		case p.at() == '>':
			p.pos++
			return ad
		case p.at() == '@':
			p.pos++
			expect = true
		case p.at() == ':':
			p.pos++
		default:
			ad = p.addrspec()
			p.pos++
			return ad
		}
		p.gotonext()
	}
	return ad
}

func (p *addrParser) addrspec() string {
	var as []string
	p.gotonext()
	for p.pos < len(p.f) {
		preserve := true
		switch {
		case p.at() == '.':
			if len(as) > 0 && Strip(as[len(as)-1]) == "" {
				as = as[:len(as)-1]
			}
			as = append(as, ".")
			p.pos++
			preserve = false
		case p.at() == '"':
			as = append(as, `"`+strings.ReplaceAll(strings.ReplaceAll(p.delimited('"', "\"\r", false), `\`, `\\`), `"`, `\"`)+`"`)
		case p.isIn(atomends):
			if len(as) > 0 && Strip(as[len(as)-1]) == "" {
				as = as[:len(as)-1]
			}
			goto done
		default:
			as = append(as, p.atom(atomends))
		}
		if ws := p.gotonext(); preserve && ws != "" {
			as = append(as, ws)
		}
	}
done:
	if p.pos >= len(p.f) || p.at() != '@' {
		return strings.Join(as, "")
	}
	as = append(as, "@")
	p.pos++
	p.gotonext()
	d := p.domain()
	if d == "" {
		return ""
	}
	return strings.Join(as, "") + d
}

func (p *addrParser) domain() string {
	var sd []string
	for p.pos < len(p.f) {
		switch {
		case p.isIn(lws):
			p.pos++
		case p.at() == '(':
			p.comments = append(p.comments, p.comment())
		case p.at() == '[':
			sd = append(sd, "["+p.delimited('[', "]\r", false)+"]")
		case p.at() == '.':
			p.pos++
			sd = append(sd, ".")
		case p.at() == '@':
			return ""
		case p.isIn(atomends):
			return strings.Join(sd, "")
		default:
			sd = append(sd, p.atom(atomends))
		}
	}
	return strings.Join(sd, "")
}

func (p *addrParser) delimited(begin rune, ends string, comments bool) string {
	if p.at() != begin {
		return ""
	}
	var s []string
	quote := false
	p.pos++
	for p.pos < len(p.f) {
		switch {
		case quote:
			s = append(s, string(p.at()))
			quote = false
		case p.isIn(ends):
			p.pos++
			return strings.Join(s, "")
		case comments && p.at() == '(':
			s = append(s, p.comment())
			continue
		case p.at() == '\\':
			quote = true
		default:
			s = append(s, string(p.at()))
		}
		p.pos++
	}
	return strings.Join(s, "")
}

func (p *addrParser) comment() string { return p.delimited('(', ")\r", true) }

func (p *addrParser) atom(ends string) string {
	var a []rune
	for p.pos < len(p.f) && !p.isIn(ends) {
		a = append(a, p.at())
		p.pos++
	}
	return string(a)
}

func (p *addrParser) phraselist() []string {
	var pl []string
	for p.pos < len(p.f) {
		switch {
		case p.isIn(fws):
			p.pos++
		case p.at() == '"':
			pl = append(pl, p.delimited('"', "\"\r", false))
		case p.at() == '(':
			p.comments = append(p.comments, p.comment())
		case p.isIn(phraseends):
			return pl
		default:
			pl = append(pl, p.atom(phraseends))
		}
	}
	return pl
}
