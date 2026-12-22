package bridge

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

const (
	calFrom = "2026-12-01T00:00:00Z"
	calTo   = "2027-01-01T00:00:00Z"
)

// calendarWorld is a mailbox with its own calendar and a colleague's shared one; granted says which scopes Microsoft gives.
type calendarWorld struct {
	mu      sync.Mutex
	granted func(scope string) bool
	tokens  []string
	calls   []string
	sent    map[string]any
}

func (c *calendarWorld) install(f *fake) {
	f.set(func() {
		f.token = func(w http.ResponseWriter, form url.Values) {
			c.mu.Lock()
			defer c.mu.Unlock()
			scope := form.Get("scope")
			c.tokens = append(c.tokens, scope)
			if !c.granted(scope) {
				reply(w, 400, map[string]any{"error": "invalid_grant", "error_description": "AADSTS65001: no consent"})
				return
			}
			reply(w, 200, map[string]any{"access_token": "cal", "expires_in": 3600, "refresh_token": "r2"})
		}
		f.graph = func(w http.ResponseWriter, r *http.Request, path string, body []byte) {
			c.mu.Lock()
			defer c.mu.Unlock()
			if r.Header.Get("Authorization") != "Bearer cal" || !strings.Contains(r.Header.Get("Prefer"), "UTC") && path != "/me/calendars" {
				reply(w, 401, map[string]any{})
				return
			}
			if r.Method != "GET" {
				c.calls = append(c.calls, r.Method+" "+path)
				c.sent = map[string]any{}
				_ = json.Unmarshal(body, &c.sent)
			}
			event := func(id, subject string, more map[string]any) map[string]any {
				e := map[string]any{"id": id, "subject": subject, "isOrganizer": true,
					"start": map[string]any{"dateTime": "2026-12-22T09:00:00.0000000", "timeZone": "UTC"},
					"end":   map[string]any{"dateTime": "2026-12-22T09:30:00.0000000", "timeZone": "UTC"}}
				for k, v := range more {
					e[k] = v
				}
				return e
			}
			switch {
			case r.Method == "GET" && path == "/me/calendars":
				reply(w, 200, map[string]any{"value": []any{
					map[string]any{"id": "own=", "name": "Calendar", "canEdit": true, "isDefaultCalendar": true, "owner": map[string]any{"name": "O", "address": "O@school.test"}},
					map[string]any{"id": "eva", "name": "Eva", "canEdit": false, "owner": map[string]any{"name": "Eva", "address": "eva@school.test"}},
					map[string]any{"id": "bad", "name": "Broken", "canEdit": false}}})
			case r.Method == "GET" && path == "/me/calendars/own%3D/calendarView" && r.URL.Query().Get("page") == "":
				reply(w, 200, map[string]any{"value": []any{event("m1", "Porada", map[string]any{"isOnlineMeeting": true, "seriesMasterId": "s1",
					"onlineMeeting": map[string]any{"joinUrl": "https://teams.microsoft.com/l/x"}, "isReminderOn": true, "reminderMinutesBeforeStart": 15,
					"body": map[string]any{"content": "Program\r\n" + strings.Repeat("_", 60) + "\r\nMicrosoft Teams\r\nJoin"}})},
					"@odata.nextLink": "http://" + r.Host + "/v1.0/me/calendars/own%3D/calendarView?page=2"})
			case r.Method == "GET" && path == "/me/calendars/own%3D/calendarView":
				reply(w, 200, map[string]any{"value": []any{event("d1", "Voľno", map[string]any{"isAllDay": true,
					"start": map[string]any{"dateTime": "2026-12-21T00:00:00.0000000"}, "end": map[string]any{"dateTime": "2026-12-22T00:00:00.0000000"}})}})
			case r.Method == "GET" && path == "/me/calendars/eva/calendarView":
				reply(w, 200, map[string]any{"value": []any{event("e1", "Eva preč", map[string]any{"isOrganizer": false})}})
			case r.Method == "GET" && path == "/me/calendars/own%3D/events/m1":
				reply(w, 200, map[string]any{"attendees": []any{map[string]any{"type": "optional", "emailAddress": map[string]any{"address": "Jan@school.test", "name": "Ján"}}}})
			case r.Method == "POST" && path == "/me/calendars/own%3D/events", r.Method == "PATCH" && path == "/me/calendars/own%3D/events/m1":
				reply(w, 200, event("n1", "Nová", nil))
			case r.Method == "DELETE" && path == "/me/calendars/own%3D/events/m1":
				w.WriteHeader(204)
			case r.Method == "POST" && path == "/me/calendars/own%3D/events/m1/decline":
				w.WriteHeader(202)
			case path == "/me/calendars/bad/calendarView":
				reply(w, 403, map[string]any{"error": map[string]any{"code": "ErrorAccessDenied", "message": "no"}})
			default:
				reply(w, 404, map[string]any{"error": map[string]any{"code": "ErrorItemNotFound", "message": "gone"}})
			}
		}
	})
}

func calendarSetup(t *testing.T, granted func(string) bool) (*Bridge, *calendarWorld) {
	b, f := setup(t)
	c := &calendarWorld{granted: granted}
	c.install(f)
	b.accounts.Put("teams", "t", creds("o", "tenant", "r"), access{"x", now() + 3600})
	b.accounts.Put("outlook", "o", creds("o", "tenant", "r"), access{"x", now() + 3600})
	return b, c
}

func rangeOf(from, to string) map[string]string { return map[string]string{"from": from, "to": to} }

// One mailbox signed in to Teams and Outlook is read once, with the calendars shared with it; one that fails says so alone.
func TestCalendarRead(t *testing.T) {
	b, c := calendarSetup(t, func(string) bool { return true })
	out, err := b.calendars(rangeOf(calFrom, calTo))
	if err != nil {
		t.Fatal(err)
	}
	accounts := py.List(out.Get("accounts"))
	if len(accounts) != 1 || py.Get(accounts[0], "product") != "teams" {
		t.Fatalf("accounts %v", accounts)
	}
	cals := py.List(py.Get(accounts[0], "calendars"))
	if len(cals) != 3 || py.Get(cals[0], "mine") != true || py.Get(cals[1], "mine") != false || py.Get(cals[1], "canEdit") != false {
		t.Fatalf("calendars %v", cals)
	}
	if py.Get(cals[2], "error") == nil || len(py.List(py.Get(cals[2], "events"))) != 0 {
		t.Fatalf("a refused calendar: %v", cals[2])
	}
	events := py.List(py.Get(cals[0], "events"))
	if len(events) != 2 {
		t.Fatalf("both pages: %v", events)
	}
	day, meet := events[0], events[1]
	if py.Get(day, "start") != "2026-12-21" || py.Get(day, "end") != "2026-12-22" || py.Get(day, "allDay") != true || py.Get(day, "reminder") != nil {
		t.Fatalf("whole day %v", day)
	}
	if py.Get(meet, "start") != "2026-12-22T09:00:00Z" || py.Get(meet, "notes") != "Program" || py.Get(meet, "reminder") != int64(15) ||
		py.Get(meet, "joinUrl") != "https://teams.microsoft.com/l/x" || py.Get(meet, "series") != "s1" {
		t.Fatalf("meeting %v", meet)
	}
	if _, err := b.calendars(rangeOf(calFrom, calTo)); err != nil || len(c.tokens) != 1 || !strings.Contains(c.tokens[0], "Calendars.ReadWrite.Shared") {
		t.Fatalf("the token is kept: %v %v", c.tokens, err)
	}
	for _, r := range [][2]string{{"", calTo}, {calTo, calFrom}, {"2020-01-01T00:00:00Z", calTo}} {
		if _, err := b.calendars(rangeOf(r[0], r[1])); err == nil {
			t.Fatalf("a wrong range was taken: %v", r)
		}
	}
}

// Without consent the account says so, with the admin's link, and Microsoft is not asked again each time; with only the
// own calendar granted that one is read.
func TestCalendarConsent(t *testing.T) {
	b, c := calendarSetup(t, func(string) bool { return false })
	for range 3 {
		out, err := b.calendars(rangeOf(calFrom, calTo))
		if err != nil {
			t.Fatal(err)
		}
		a := py.List(out.Get("accounts"))[0]
		if py.Get(a, "errcode") != "SK.KARCHI.NEEDS_CONSENT" || !strings.Contains(py.Str(py.Get(a, "error")), "/tenant/v2.0/adminconsent?") {
			t.Fatalf("answer %v", a)
		}
	}
	if len(c.tokens) != 2 {
		t.Fatalf("asked again: %v", c.tokens)
	}
	b, c = calendarSetup(t, func(scope string) bool { return !strings.Contains(scope, "Shared") })
	out, _ := b.calendars(rangeOf(calFrom, calTo))
	if a := py.List(out.Get("accounts"))[0]; py.Get(a, "error") != nil || len(py.List(py.Get(a, "calendars"))) != 3 {
		t.Fatalf("own calendar only: %v", a)
	}
	if err := b.setFeatures(py.Obj{{K: "changes", V: py.Obj{{K: "calendar", V: false}}}}); err != nil {
		t.Fatal(err)
	}
	asked := len(c.tokens)
	if _, err := b.calendars(rangeOf(calFrom, calTo)); err == nil || len(c.tokens) != asked {
		t.Fatal("a calendar turned off was read")
	}
}

func TestCalendarOps(t *testing.T) {
	b, c := calendarSetup(t, func(string) bool { return true })
	do := func(op, id string, more ...py.KV) error {
		_, err := b.calendarOp(append(py.Obj{{K: "op", V: op}, {K: "product", V: "teams"}, {K: "login", V: "t"}, {K: "calendar", V: "own="}, {K: "id", V: id}}, more...))
		return err
	}
	event := func(kv ...py.KV) py.KV { return py.KV{K: "event", V: py.Obj(kv)} }
	when := []py.KV{{K: "start", V: "2026-12-22T10:00:00"}, {K: "end", V: "2026-12-22T11:00:00"}, {K: "zone", V: "Europe/Bratislava"}, {K: "allDay", V: false}}
	if err := do("create", "", event(append(when, py.KV{K: "title", V: " Nová "}, py.KV{K: "uid", V: "kx-1"}, py.KV{K: "online", V: true},
		py.KV{K: "attendees", V: "jan@school.test"}, py.KV{K: "reminder", V: nil})...)); err != nil {
		t.Fatal(err)
	}
	if s := c.sent; s["subject"] != "Nová" || s["transactionId"] != "kx-1" || s["isOnlineMeeting"] != true || s["isReminderOn"] != false ||
		s["start"].(map[string]any)["timeZone"] != "Europe/Bratislava" || len(s["attendees"].([]any)) != 1 {
		t.Fatalf("created %v", c.sent)
	}
	// only what changed goes out, and who was optional stays so
	if err := do("update", "m1", event(py.KV{K: "location", V: "Aula"}, py.KV{K: "attendees", V: "jan@school.test, eva@school.test"})); err != nil {
		t.Fatal(err)
	}
	people := c.sent["attendees"].([]any)
	if len(c.sent) != 2 || people[0].(map[string]any)["type"] != "optional" || people[1].(map[string]any)["type"] != "required" {
		t.Fatalf("changed %v", c.sent)
	}
	if err := do("answer", "m1", py.KV{K: "answer", V: "no"}); err != nil || c.sent["sendResponse"] != true {
		t.Fatal(err, c.sent)
	}
	if err := do("delete", "m1"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.calls, ", "); got != "POST /me/calendars/own%3D/events, PATCH /me/calendars/own%3D/events/m1, POST /me/calendars/own%3D/events/m1/decline, DELETE /me/calendars/own%3D/events/m1" {
		t.Fatal(got)
	}
	n := len(c.calls)
	for name, err := range map[string]error{
		"no title":      do("create", "", event(when...)),
		"no zone":       do("create", "", event(py.KV{K: "title", V: "x"}, when[0], when[1])),
		"end first":     do("update", "m1", event(py.KV{K: "start", V: "2026-12-22T10:00:00"}, py.KV{K: "end", V: "2026-12-22T09:00:00"}, when[2])),
		"a wrong mail":  do("update", "m1", event(py.KV{K: "attendees", V: "jan"})),
		"no answer":     do("answer", "m1"),
		"no id":         do("delete", ""),
		"an unknown op": do("move", "m1"),
	} {
		if err == nil {
			t.Error(name, "was taken")
		}
	}
	if len(c.calls) != n {
		t.Fatalf("a refused change reached Microsoft: %v", c.calls[n:])
	}
	if err := do("delete", "gone"); err == nil || !strings.Contains(err.Error(), "zmizla") {
		t.Fatal(err)
	}
}
