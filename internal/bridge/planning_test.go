package bridge

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// graphOf answers Graph with what the test gives for "METHOD path" and keeps what was sent.
func graphOf(f *fake, answers map[string]any, denied string) *[]string {
	calls := &[]string{}
	f.set(func() {
		f.token = func(w http.ResponseWriter, form url.Values) {
			if denied != "" && strings.Contains(form.Get("scope"), denied) {
				reply(w, 400, map[string]any{"error": "invalid_grant", "error_description": "AADSTS65001"})
				return
			}
			reply(w, 200, map[string]any{"access_token": "p", "expires_in": 3600})
		}
		f.graph = func(w http.ResponseWriter, r *http.Request, path string, body []byte) {
			f.mu.Lock()
			*calls = append(*calls, r.Method+" "+path+" "+string(body))
			f.mu.Unlock()
			if v, ok := answers[r.Method+" "+path]; ok {
				reply(w, 200, v)
				return
			}
			reply(w, 404, map[string]any{"error": map[string]any{"code": "itemNotFound", "message": "gone"}})
		}
	})
	return calls
}

func list(v ...any) map[string]any { return map[string]any{"value": v} }

type m = map[string]any

// The booking links get only when his own calendars are taken: no names, no colleague's calendar, nothing free or declined.
func TestBusy(t *testing.T) {
	b, f := setup(t)
	b.accounts.Put("teams", "t", creds("o", "tenant", "r"), access{"x", now() + 3600})
	event := func(from, to string, more m) m {
		e := m{"id": from, "subject": "Tajné", "start": m{"dateTime": "2026-12-22T" + from + ":00.0000000"}, "end": m{"dateTime": "2026-12-22T" + to + ":00.0000000"}, "showAs": "busy"}
		for k, v := range more {
			e[k] = v
		}
		return e
	}
	graphOf(f, map[string]any{
		"GET /me/calendars": list(m{"id": "own", "owner": m{"address": "o@school.test"}}, m{"id": "eva", "owner": m{"address": "eva@school.test"}}),
		"GET /me/calendars/own/calendarView": list(event("10:00", "11:00", nil), event("09:00", "09:30", m{"showAs": "tentative"}), event("12:00", "13:00", m{"showAs": "free"}),
			event("14:00", "15:00", m{"isCancelled": true}), event("15:00", "16:00", m{"responseStatus": m{"response": "declined"}}),
			event("00:00", "00:00", m{"isAllDay": true})),
		"GET /me/calendars/eva/calendarView": list(event("16:00", "17:00", nil)),
	}, "")
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.cfg.ArchiveTokenFile = token
	ask := func(bearer string) (int, string) {
		r := httptest.NewRequest("GET", "/busy?from=2026-12-22T00:00:00Z&to=2026-12-23T00:00:00Z", nil)
		r.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		b.handle(w, r)
		return w.Code, w.Body.String()
	}
	if code, _ := ask("other"); code != 401 {
		t.Fatal("busy without the token", code)
	}
	if code, body := ask("secret"); code != 200 || body != `{"busy": [["2026-12-22T09:00:00Z", "2026-12-22T09:30:00Z"], ["2026-12-22T10:00:00Z", "2026-12-22T11:00:00Z"]], "failed": []}` {
		t.Fatal(code, body)
	}
	b, f = setup(t)
	b.accounts.Put("teams", "t", creds("o", "tenant", "r"), access{"x", now() + 3600})
	graphOf(f, nil, "Calendars")
	if out, err := b.busy(rangeOf("2026-12-22T00:00:00Z", "2026-12-23T00:00:00Z")); err != nil || string(py.Marshal(out)) != `{"busy": [], "failed": ["SK.KARCHI.NEEDS_CONSENT"]}` {
		t.Fatal(out, err)
	}
}

func TestSchedule(t *testing.T) {
	b, f := setup(t)
	b.accounts.Put("teams", "t", creds("o", "tenant", "r"), access{"x", now() + 3600})
	item := func(status, from, to string) m {
		return m{"status": status, "subject": "Tajné", "start": m{"dateTime": "2026-12-22T" + from + ":00.0000000"}, "end": m{"dateTime": "2026-12-22T" + to + ":00.0000000"}}
	}
	calls := graphOf(f, map[string]any{"POST /me/calendar/getSchedule": list(m{"scheduleId": "eva@school.test", "scheduleItems": []any{item("busy", "10:00", "11:00"), item("free", "12:00", "13:00")}},
		m{"scheduleId": "x@else.test", "error": m{"message": "no"}})}, "")
	ask := func(who string) (py.Obj, error) {
		return b.schedule(py.Obj{{K: "product", V: "teams"}, {K: "login", V: "t"}, {K: "from", V: "2026-12-22T00:00:00Z"}, {K: "to", V: "2026-12-23T00:00:00Z"}, {K: "who", V: who}})
	}
	out, err := ask("Eva <eva@school.test>, x@else.test")
	if err != nil {
		t.Fatal(err)
	}
	if got := string(py.Marshal(out)); got != `{"people": [{"address": "eva@school.test", "busy": [{"start": "2026-12-22T10:00:00Z", "end": "2026-12-22T11:00:00Z", "status": "busy"}]}, `+
		`{"address": "x@else.test", "error": "Microsoft nepovie, kedy m\u00e1 \u010das.", "busy": []}]}` {
		t.Fatal(got)
	}
	if !strings.Contains((*calls)[0], `"schedules": ["eva@school.test", "x@else.test"]`) {
		t.Fatal(*calls)
	}
	for _, who := range []string{"", "eva", strings.Repeat("a@b.test,", 21)} {
		if _, err := ask(who); err == nil {
			t.Fatal("taken:", who)
		}
	}
}

func TestPeople(t *testing.T) {
	b, f := setup(t)
	b.accounts.Put("teams", "t", creds("o", "tenant", "r"), access{"x", now() + 3600})
	mail := func(a string) []any { return []any{m{"address": a}} }
	answers := map[string]any{
		"GET /me/contacts": list(m{"displayName": "Ján Horváth", "emailAddresses": mail("jan@home.test")}, m{"displayName": "Eva Malá", "emailAddresses": mail("eva@home.test")}),
		"GET /me/people":   list(m{"displayName": "Jana", "scoredEmailAddresses": mail("jana@school.test")}, m{"displayName": "Ján H.", "scoredEmailAddresses": mail("JAN@home.test")}),
		"GET /users":       list(m{"displayName": "Janko", "mail": "janko@school.test"}, m{"displayName": "Bez pošty", "mail": nil}),
	}
	graphOf(f, answers, "")
	names := func(q string) string {
		out, err := b.people(map[string]string{"q": q})
		if err != nil {
			return err.Error()
		}
		var got []string
		for _, p := range py.List(out.Get("people")) {
			got = append(got, py.Or(py.Get(p, "address")))
		}
		return strings.Join(got, " ")
	}
	if got := names("jan"); got != "jan@home.test jana@school.test janko@school.test" {
		t.Fatal(got)
	}
	if got := names("j"); got != "" {
		t.Fatal(got)
	}
	b.tokens.held = nil
	graphOf(f, answers, "Contacts")
	if got := names("jan"); got != "jana@school.test JAN@home.test janko@school.test" {
		t.Fatal("without the contacts' consent:", got)
	}
	b.tokens.held = nil
	graphOf(f, answers, "graph")
	if got := names("jan"); !strings.Contains(got, "adminconsent") {
		t.Fatal(got)
	}
}

func TestTasks(t *testing.T) {
	b, f := setup(t)
	b.accounts.Put("teams", "t", creds("o", "tenant", "r"), access{"x", now() + 3600})
	b.accounts.Put("outlook", "o", creds("o", "tenant", "r"), access{"x", now() + 3600})
	task := m{"id": "1=", "title": "Kúpiť", "status": "notStarted", "importance": "high", "dueDateTime": m{"dateTime": "2026-12-22T23:00:00.0000000", "timeZone": "UTC"},
		"body": m{"content": "mlieko\r\n"}, "checklistItems": []any{m{"isChecked": true}, m{}}}
	calls := graphOf(f, map[string]any{
		"GET /me/todo/lists":                list(m{"id": "L", "displayName": "Tasks", "wellknownListName": "defaultList"}, m{"id": "B", "displayName": "Pokazený"}),
		"GET /me/todo/lists/L/tasks":        list(task),
		"POST /me/todo/lists/L/tasks":       task,
		"PATCH /me/todo/lists/L/tasks/1%3D": task, "DELETE /me/todo/lists/L/tasks/1%3D": m{},
	}, "")
	out, err := b.tasks()
	if err != nil {
		t.Fatal(err)
	}
	accounts := py.List(out.Get("accounts"))
	lists := py.List(py.Get(accounts[0], "lists"))
	if len(accounts) != 1 || len(lists) != 2 || py.Get(lists[0], "isDefault") != true || !py.Truthy(py.Get(lists[1], "error")) {
		t.Fatal(string(py.Marshal(out)))
	}
	if got := string(py.Marshal(py.List(py.Get(lists[0], "tasks"))[0])); got != `{"id": "1=", "title": "K\u00fapi\u0165", "notes": "mlieko", "due": "2026-12-22T23:00:00Z", "important": true, "done": false, "repeats": false, "steps": 2, "stepsDone": 1}` {
		t.Fatal(got)
	}
	do := func(op, id string, task ...py.KV) (map[string]any, error) {
		_, err := b.taskOp(py.Obj{{K: "op", V: op}, {K: "product", V: "teams"}, {K: "login", V: "t"}, {K: "list", V: "L"}, {K: "id", V: id}, {K: "task", V: py.Obj(task)}})
		sent := map[string]any{}
		last := (*calls)[len(*calls)-1]
		_ = json.Unmarshal([]byte(last[strings.LastIndex(last[:strings.Index(last+"{", "{")], " ")+1:]), &sent)
		return sent, err
	}
	due := []py.KV{{K: "due", V: "2026-12-24"}, {K: "zone", V: "Europe/Bratislava"}}
	if sent, err := do("create", "", append(due, py.KV{K: "title", V: " Nová "}, py.KV{K: "important", V: false})...); err != nil || sent["title"] != "Nová" ||
		sent["dueDateTime"].(m)["dateTime"] != "2026-12-24T00:00:00" || sent["importance"] != "normal" {
		t.Fatal(sent, err)
	}
	if sent, err := do("update", "1=", py.KV{K: "done", V: true}, py.KV{K: "due", V: nil}); err != nil || sent["status"] != "completed" || len(sent) != 2 || sent["dueDateTime"] != nil {
		t.Fatal(sent, err)
	}
	if _, err := do("delete", "1="); err != nil {
		t.Fatal(err)
	}
	n := len(*calls)
	for name, try := range map[string]func() (map[string]any, error){
		"no title": func() (map[string]any, error) { return do("create", "") },
		"no id":    func() (map[string]any, error) { return do("delete", "") },
		"a day":    func() (map[string]any, error) { return do("update", "1=", py.KV{K: "due", V: "zajtra"}, due[1]) },
	} {
		if _, err := try(); err == nil {
			t.Error(name, "was taken")
		}
	}
	if len(*calls) != n {
		t.Fatal("a refused change reached Microsoft")
	}
	if _, err := do("update", "gone", py.KV{K: "done", V: true}); err == nil || !strings.Contains(err.Error(), "zmizla") {
		t.Fatal(err)
	}
}

func TestPresence(t *testing.T) {
	b, f := setup(t)
	b.accounts.Put("teams", "t", creds(me, "tenant", "r"), access{"x", now() + 3600})
	tm := b.teams
	exec(t, tm, "INSERT INTO chats (account, chat, room) VALUES ('t', 'c', '!r')")
	exec(t, tm, "INSERT INTO members VALUES ('!r', '@teams_"+eva+":weft.test')")
	of := "/users/" + me + "/presence/"
	calls := graphOf(f, map[string]any{"POST /communications/getPresencesByUserId": list(m{"id": me, "availability": "Available", "activity": "Available"},
		m{"id": eva, "availability": "Busy", "activity": "InAMeeting", "outOfOfficeSettings": m{"isOutOfOffice": true}}),
		"POST " + of + "setPresence": m{}, "POST " + of + "setUserPreferredPresence": m{}, "POST " + of + "clearUserPreferredPresence": m{}}, "")
	set := func(status string) {
		*calls = nil
		if _, err := tm.setPresence(py.Obj{{K: "status", V: status}}); err != nil {
			t.Fatal(status, err)
		}
	}
	set("DoNotDisturb")
	if got := strings.Join(*calls, "\n"); !strings.Contains(got, `setPresence {"sessionId": "14d82eec-`) || !strings.Contains(got, `"expirationDuration": "PT4H"`) ||
		!strings.Contains(got, `setUserPreferredPresence {"availability": "DoNotDisturb", "activity": "DoNotDisturb"}`) {
		t.Fatal(got)
	}
	*calls = nil
	stranger := "00000000-0000-0000-0000-000000000009"
	out, err := tm.presence(map[string]string{"ids": eva + "," + stranger + ",x"})
	if err != nil || strings.Contains((*calls)[0], stranger) {
		t.Fatal(err, *calls)
	}
	if got := string(py.Marshal(out)); got != `{"people": {"`+eva+`": {"availability": "Busy", "activity": "InAMeeting", "away": true}}, "me": [{"login": "t", "name": "`+me+`@school.test", "chosen": "DoNotDisturb", `+
		`"availability": "Available", "activity": "Available", "away": false}]}` {
		t.Fatal(got)
	}
	set("Offline")
	if got := strings.Join(*calls, "\n"); !strings.Contains(got, `"activity": "OffWork"`) || !strings.Contains(got, "clearPresence") {
		t.Fatal(got)
	}
	set("")
	if got := strings.Join(*calls, "\n"); !strings.Contains(got, "clearUserPreferredPresence") {
		t.Fatal(got)
	}
	if _, err := tm.setPresence(py.Obj{{K: "status", V: "Spím"}}); err == nil {
		t.Fatal("a status Teams has not")
	}
}
