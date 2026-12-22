package bridge

import (
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// When people have time, and who they are:
//
//	GET  /busy?from=&to=     (the archive's bridge token) [start, end] of everything in Karchi's own calendars that takes
//	                         his time, for the booking links; nothing else of an event leaves the bridge there
//	POST …/schedule {"from", "to", "who": "a@x, b@y"}  when these people are busy, as Outlook's own planning shows it:
//	                         also of those who share no calendar, only the times and never what fills them
//	GET  …/people?q=         people to invite or write to: contacts, those he writes with, the company's directory

const (
	scheduleMax = 20 // Graph's getSchedule takes at most twenty people
	peopleMax   = 12
)

func utcRange(from, to string, most time.Duration) (time.Time, time.Time, error) {
	a, errA := time.Parse(time.RFC3339, from)
	z, errZ := time.Parse(time.RFC3339, to)
	if errA != nil || errZ != nil || !z.After(a) || z.Sub(a) > most {
		return a, z, invalid("Rozsah dní píš v UTC.")
	}
	return a.UTC(), z.UTC(), nil
}

// busy is GET /busy: an account that may not be read (no consent yet) or fails is named in "failed", so a booking link
// never takes silence for free time without knowing it.
func (b *Bridge) busy(args map[string]string) (py.Obj, error) {
	from, to, err := utcRange(args["from"], args["to"], 400*24*time.Hour)
	if err != nil {
		return nil, err
	}
	spans, failed := []any{}, []any{}
	if b.partOn("calendar") != nil {
		return py.Obj{{K: "busy", V: spans}, {K: "failed", V: failed}}, nil
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, a := range b.mailboxes() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			calendars, err := b.readCalendars(a.product, a.key, a.email, from, to)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				code, _ := graphFailure(err)
				failed = append(failed, code)
				return
			}
			for _, c := range calendars {
				if py.Get(c, "mine") != true {
					continue
				}
				if py.Truthy(py.Get(c, "error")) {
					failed = append(failed, "SK.KARCHI.UNREACHABLE")
				}
				for _, e := range py.List(py.Get(c, "events")) {
					if takesTime(py.Dict(e)) {
						spans = append(spans, []any{py.Get(e, "start"), py.Get(e, "end")})
					}
				}
			}
		}()
	}
	wg.Wait()
	sort.SliceStable(spans, func(i, j int) bool { return py.Str(spans[i]) < py.Str(spans[j]) })
	return py.Obj{{K: "busy", V: spans}, {K: "failed", V: failed}}, nil
}

// takesTime: a whole day (a holiday, a birthday) does not, as in Weft's own calendars, unless it is time off.
func takesTime(e py.Obj) bool {
	shown := py.Or(e.Get("showAs"))
	if e.Get("cancelled") == true || e.Get("answer") == "declined" || shown == "free" || shown == "workingElsewhere" {
		return false
	}
	return e.Get("allDay") != true || shown == "oof"
}

// schedule is POST …/schedule.
func (b *Bridge) schedule(body py.Obj) (py.Obj, error) {
	from, to, err := utcRange(py.Or(body.Get("from")), py.Or(body.Get("to")), 42*24*time.Hour)
	if err != nil {
		return nil, err
	}
	if err := b.partOn("calendar"); err != nil {
		return nil, err
	}
	a, err := b.mailboxOf(body)
	if err != nil {
		return nil, err
	}
	who, err := recipients(body.Get("who"))
	if err != nil {
		return nil, err
	}
	if len(who) == 0 || len(who) > scheduleMax {
		return nil, invalid("Pošli jedného až dvadsať ľudí.")
	}
	addresses := make([]any, len(who))
	for i, w := range who {
		addresses[i] = py.Get(w, "emailAddress", "address")
	}
	at := func(t time.Time) py.Obj {
		return py.Obj{{K: "dateTime", V: t.Format("2006-01-02T15:04:05")}, {K: "timeZone", V: "UTC"}}
	}
	got, err := b.partCall(a.product, a.key, "calendar", "Microsoft takých ľudí nemá.", "POST", "/me/calendar/getSchedule",
		py.Obj{{K: "schedules", V: addresses}, {K: "startTime", V: at(from)}, {K: "endTime", V: at(to)}, {K: "availabilityViewInterval", V: int64(30)}}, utcZone)
	if err != nil {
		return nil, err
	}
	people := []any{}
	for _, s := range py.List(got.Get("value")) {
		entry := py.Obj{{K: "address", V: py.Or(py.Get(s, "scheduleId"))}}
		spans := []any{}
		for _, i := range py.List(py.Get(s, "scheduleItems")) {
			status := py.Or(py.Get(i, "status"))
			start, end := py.Or(py.Get(i, "start", "dateTime")), py.Or(py.Get(i, "end", "dateTime"))
			if status == "free" || status == "workingElsewhere" || len(start) < 19 || len(end) < 19 {
				continue
			}
			spans = append(spans, py.Obj{{K: "start", V: start[:19] + "Z"}, {K: "end", V: end[:19] + "Z"}, {K: "status", V: status}})
		}
		if e := py.Get(s, "error"); py.Truthy(e) { // someone outside the company, or an address nobody has
			entry = append(entry, py.KV{K: "error", V: "Microsoft nepovie, kedy má čas."})
		}
		people = append(people, append(entry, py.KV{K: "busy", V: spans}))
	}
	return py.Obj{{K: "people", V: people}}, nil
}

// people is GET …/people: what each source gives, the closest first and nobody twice. A source Weft may not read yet is
// left out; when that is every source, the answer says why.
func (b *Bridge) people(args map[string]string) (py.Obj, error) {
	text := py.Strip(strings.NewReplacer(`"`, "", `\`, "", "'", "").Replace(args["q"]))
	if len([]rune(text)) < 2 {
		return py.Obj{{K: "people", V: []any{}}}, nil
	}
	type found struct {
		people []py.Obj
		err    error
	}
	person := func(name, address, from string) py.Obj {
		return py.Obj{{K: "name", V: name}, {K: "address", V: address}, {K: "from", V: from}}
	}
	addressesOf := func(v any, field string) []string {
		var out []string
		for _, a := range py.List(py.Get(v, field)) {
			out = append(out, py.Or(py.Get(a, "address")))
		}
		return out
	}
	sources := []struct {
		part, url string
		read      func(v any) []py.Obj
	}{
		// Contacts have no search that also reads the address, so the newest thousand are looked through here.
		{"contacts", "/me/contacts?$top=1000&$select=displayName,emailAddresses", func(v any) []py.Obj {
			var out []py.Obj
			name := py.Or(py.Get(v, "displayName"))
			for _, a := range addressesOf(v, "emailAddresses") {
				if matches(text, name, a) {
					out = append(out, person(name, a, "contacts"))
				}
			}
			return out
		}},
		{"people", "/me/people?$top=20&$select=displayName,scoredEmailAddresses&$search=" + q(`"`+text+`"`), func(v any) []py.Obj {
			if a := addressesOf(v, "scoredEmailAddresses"); len(a) > 0 {
				return []py.Obj{person(py.Or(py.Get(v, "displayName")), a[0], "people")}
			}
			return nil
		}},
		{"directory", "/users?$top=20&$select=displayName,mail&$search=" + q(`"displayName:`+text+`" OR "mail:`+text+`"`), func(v any) []py.Obj {
			return []py.Obj{person(py.Or(py.Get(v, "displayName")), py.Or(py.Get(v, "mail")), "directory")}
		}},
	}
	boxes := b.mailboxes()
	got := make([]found, len(boxes)*len(sources))
	var wg sync.WaitGroup
	for i, a := range boxes {
		for j, s := range sources {
			if s.part == "directory" && b.accounts.TenantOf(a.product, a.key) == consumers {
				continue
			}
			if err := b.partOn(s.part); err != nil {
				got[i*len(sources)+j].err = err
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				slot := &got[i*len(sources)+j]
				v, err := b.partCall(a.product, a.key, s.part, "", "GET", s.url, nil, map[string]string{"ConsistencyLevel": "eventual"})
				slot.err = err
				for _, x := range py.List(v.Get("value")) {
					slot.people = append(slot.people, s.read(x)...)
				}
			}()
		}
	}
	wg.Wait()
	out, seen := []any{}, map[string]bool{}
	var failed error
	answered := false
	for j := range sources { // every account's contacts, then everyone's people, then the directories
		for i := range boxes {
			slot := got[i*len(sources)+j]
			if slot.err != nil && failed == nil {
				failed = slot.err
			}
			answered = answered || slot.err == nil
			for _, p := range slot.people {
				a := py.Lower(py.Or(p.Get("address")))
				if address.FullMatch(a) != nil && !seen[a] && len(out) < peopleMax {
					seen[a] = true
					out = append(out, p)
				}
			}
		}
	}
	if !answered && failed != nil {
		return nil, failed
	}
	return py.Obj{{K: "people", V: out}}, nil
}

// matches: each word typed starts a word of the name, or is in the address.
func matches(text, name, address string) bool {
	words := strings.FieldsFunc(plain(name), func(r rune) bool { return r == ' ' || r == '-' || r == ',' || r == '.' || r == '(' })
	for _, w := range strings.Fields(plain(text)) {
		ok := strings.Contains(plain(address), w)
		for _, n := range words {
			ok = ok || strings.HasPrefix(n, w)
		}
		if !ok {
			return false
		}
	}
	return true
}

var accents = strings.NewReplacer("á", "a", "ä", "a", "č", "c", "ď", "d", "é", "e", "ě", "e", "í", "i", "ĺ", "l", "ľ", "l", "ň", "n", "ó", "o",
	"ô", "o", "ö", "o", "ő", "o", "ŕ", "r", "ř", "r", "š", "s", "ť", "t", "ú", "u", "ů", "u", "ü", "u", "ű", "u", "ý", "y", "ž", "z")

func plain(s string) string { return accents.Replace(py.Lower(s)) }
