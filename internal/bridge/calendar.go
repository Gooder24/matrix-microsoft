package bridge

import (
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// The Microsoft calendar, which Outlook and Teams share. Nothing of it is stored: Weft asks for a range of days and
// draws it beside its own calendars, and what Karchi changes there goes straight to Microsoft.
//
//	GET  …/calendar?from=&to= (UTC, …Z)  every account once, whichever of the two products it is signed in to, with
//	                                      each of its calendars (shared ones too) and their events, a series as its
//	                                      occurrences
//	POST …/calendar  {"op": "create" | "update" | "delete" | "answer", "product", "login", "calendar", …}
//
// Microsoft itself writes to the people invited (a new, changed or cancelled meeting, an answer to one).

const (
	calendarMaxDays = 1800 // Graph's calendarView takes at most five years
	calendarPages   = 12   // pages of 250 events read of one calendar
	refusedFor      = 300  // seconds a refused permission is not asked for again
	eventFields     = "id,subject,start,end,isAllDay,location,body,isReminderOn,reminderMinutesBeforeStart,onlineMeeting," +
		"onlineMeetingUrl,isOnlineMeeting,webLink,organizer,isOrganizer,attendees,responseStatus,responseRequested," +
		"seriesMasterId,type,isCancelled,showAs"
)

var (
	localTime = py.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}`, "")
	zoneName  = py.MustCompile(`[A-Za-z0-9_+\-/ ]{1,60}`, "")
	utcZone   = map[string]string{"Prefer": `outlook.timezone="UTC", outlook.body-content-type="text"`}
)

type calendarAccess struct {
	signin  float64
	scopes  string
	token   string
	expires float64
	refused *ApiError
}

type calendarTokens struct {
	mu   sync.Mutex
	held map[pk]calendarAccess
}

// calendarScopes are asked for in this order; the first Microsoft grants is used.
func (b *Bridge) calendarScopes(tid string) [][]string {
	own := []string{g + "Calendars.ReadWrite"}
	if tid == consumers || !b.featureOn("shared") {
		return [][]string{own}
	}
	return [][]string{append(append([]string{}, own...), g+"Calendars.ReadWrite.Shared"), own}
}

// calendarToken is an access token for a login's calendars, kept until it runs out; so is a refusal for a while, as
// Weft asks every two minutes and a missing consent does not change that often.
func (b *Bridge) calendarToken(product, key string) (string, error) {
	p := pk{product, key}
	signin := b.accounts.Signin(product, key)
	tries := b.calendarScopes(b.accounts.TenantOf(product, key))
	asked := strings.Join(tries[0], " ")
	b.calendar.mu.Lock()
	held, ok := b.calendar.held[p]
	b.calendar.mu.Unlock()
	if ok && held.signin == signin && held.scopes == asked && held.expires > now()+60 {
		if held.refused != nil {
			return "", held.refused
		}
		return held.token, nil
	}
	keep := func(c calendarAccess) {
		c.signin, c.scopes = signin, asked
		b.calendar.mu.Lock()
		defer b.calendar.mu.Unlock()
		if b.calendar.held == nil {
			b.calendar.held = map[pk]calendarAccess{}
		}
		b.calendar.held[p] = c
	}
	for _, scopes := range tries {
		ans, err := b.accounts.redeem(product, key, scopes)
		if err == nil {
			token := py.Str(ans.Get("access_token"))
			keep(calendarAccess{token: token, expires: now() + float64(expiresIn(ans))})
			return token, nil
		}
		var ae *ApiError
		if !errors.As(err, &ae) || ae.Errcode != "SK.KARCHI.DENIED" {
			return "", err
		}
	}
	refused := b.calendarRefusal(product, key)
	keep(calendarAccess{refused: refused, expires: now() + 60 + refusedFor})
	return "", refused
}

func (b *Bridge) calendarRefusal(product, key string) *ApiError {
	return apiErr(403, "SK.KARCHI.NEEDS_CONSENT", "Kalendár Weft ešte nesmie čítať. "+b.needsAdmin(b.accounts.TenantOf(product, key)))
}

func calendarOff() *ApiError {
	return apiErr(403, "SK.KARCHI.FEATURE_OFF", "Kalendár a stretnutia máš vo Wefte vypnuté. Zapni ich v Nastavenia → "+
		"Účty → Teams → Čo smie Weft.")
}

func calendarPath(id string) string { return "/me/calendars/" + q(id) }

// calendars is GET …/calendar.
func (b *Bridge) calendars(args map[string]string) (py.Obj, error) {
	from, errFrom := time.Parse(time.RFC3339, args["from"])
	to, errTo := time.Parse(time.RFC3339, args["to"])
	if errFrom != nil || errTo != nil || !to.After(from) || to.Sub(from) > calendarMaxDays*24*time.Hour {
		return nil, invalid("Rozsah dní píš v UTC, najviac päť rokov.")
	}
	if !b.featureOn("calendar") {
		return nil, calendarOff()
	}
	type account struct {
		product, key string
	}
	var accounts []account
	seen := map[string]bool{}
	for _, product := range []string{"teams", "outlook"} { // one mailbox signed in to both is one calendar
		for _, key := range b.accounts.Usable(product) {
			c := b.accounts.Get(product, key)
			if c == nil {
				continue
			}
			who := py.Str(c.Get("tid")) + "/" + py.Lower(py.Str(c.Get("oid")))
			if !seen[who] {
				seen[who] = true
				accounts = append(accounts, account{product, key})
			}
		}
	}
	out := make([]any, len(accounts))
	var wg sync.WaitGroup
	for i, a := range accounts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := b.accounts.Get(a.product, a.key)
			email := py.Or(c.Get("email"))
			entry := py.Obj{{K: "product", V: a.product}, {K: "login", V: a.key}, {K: "name", V: email}}
			list, err := b.readCalendars(a.product, a.key, email, from, to)
			if err != nil {
				code, text := calendarFailure(err)
				entry = append(entry, py.KV{K: "errcode", V: code}, py.KV{K: "error", V: text})
				list = []any{}
			}
			out[i] = append(entry, py.KV{K: "calendars", V: list})
		}()
	}
	wg.Wait()
	return py.Obj{{K: "accounts", V: out}}, nil
}

// calendarFailure is why something could not be read or done, for Weft to show.
func calendarFailure(err error) (string, string) {
	var ae *ApiError
	var ge *GraphError
	var th *Throttled
	switch {
	case errors.As(err, &ae):
		return ae.Errcode, ae.Message
	case errors.As(err, &th):
		return "M_LIMIT_EXCEEDED", "Microsoft teraz obmedzuje požiadavky."
	case errors.As(err, &ge) && ge.Status == 404:
		return "M_NOT_FOUND", "Microsoft to už nemá."
	case errors.As(err, &ge):
		return "SK.KARCHI.REFUSED", "Microsoft odmietol: " + py.Runes(ge.Message, 200)
	}
	return "SK.KARCHI.UNREACHABLE", unreachable
}

func (b *Bridge) readCalendars(product, key, email string, from, to time.Time) ([]any, error) {
	token, err := b.calendarToken(product, key)
	if err != nil {
		return nil, err
	}
	v, _, _, err := b.graphRaw(token, "GET", "/me/calendars?$top=50&$select=id,name,hexColor,canEdit,isDefaultCalendar,owner", nil, nil, nil, 20, false)
	if err != nil {
		return nil, b.calendarGraph(product, key, err)
	}
	found := py.List(py.Get(v, "value"))
	out := make([]any, len(found))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 3) // Exchange takes at most four requests of one app for one mailbox at a time
	for i, c := range found {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			cal := py.Dict(c)
			owner := py.Or(py.Get(cal.Get("owner"), "address"))
			entry := py.Obj{{K: "id", V: cal.Get("id")}, {K: "name", V: py.Or(cal.Get("name"))}, {K: "color", V: py.Or(cal.Get("hexColor"))},
				{K: "canEdit", V: cal.Get("canEdit") == true}, {K: "isDefault", V: cal.Get("isDefaultCalendar") == true},
				{K: "owner", V: py.Get(cal.Get("owner"), "name")}, {K: "mine", V: owner == "" || strings.EqualFold(owner, email)}}
			events, err := b.readEvents(token, py.Str(cal.Get("id")), from, to)
			if err != nil {
				_, text := calendarFailure(err)
				entry = append(entry, py.KV{K: "error", V: text})
			}
			out[i] = append(entry, py.KV{K: "events", V: events})
		}()
	}
	wg.Wait()
	return out, nil
}

func (b *Bridge) readEvents(token, calendar string, from, to time.Time) ([]any, error) {
	url := calendarPath(calendar) + "/calendarView?" + py.URLEncode([2]string{"startDateTime", from.UTC().Format("2006-01-02T15:04:05Z")},
		[2]string{"endDateTime", to.UTC().Format("2006-01-02T15:04:05Z")}, [2]string{"$top", "250"}, [2]string{"$select", eventFields})
	out := []any{}
	for page := 0; url != "" && page < calendarPages; page++ {
		v, _, _, err := b.graphRaw(token, "GET", url, nil, nil, utcZone, 30, false)
		if err != nil {
			return []any{}, err // part of a calendar would read as deleted events
		}
		for _, e := range py.List(py.Get(v, "value")) {
			out = append(out, calendarEvent(py.Dict(e)))
		}
		url = py.Or(py.Get(v, "@odata.nextLink"))
		if url != "" && !strings.HasPrefix(url, b.cfg.Graph) {
			break
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return py.Str(py.Get(out[i], "start")) < py.Str(py.Get(out[j], "start")) })
	return out, nil
}

// meetingRule starts what Teams itself writes at the end of a meeting's description: a rule of underscores, how to join.
var meetingRule = strings.Repeat("_", 20)

// calendarEvent is one of Graph's events (read in UTC, its description as text) in Weft's words. A whole-day event has
// days without a time and its end is the day after the last.
func calendarEvent(e py.Obj) py.Obj {
	allDay := e.Get("isAllDay") == true
	when := func(k string) string {
		s := py.Or(py.Get(e.Get(k), "dateTime"))
		if allDay {
			return s[:min(10, len(s))]
		}
		return s[:min(19, len(s))] + "Z"
	}
	online := e.Get("isOnlineMeeting") == true
	notes := py.Or(py.Get(e.Get("body"), "content"))
	if online {
		notes, _, _ = strings.Cut(notes, meetingRule)
	}
	join := py.Or(py.Get(e.Get("onlineMeeting"), "joinUrl"))
	if join == "" {
		join = py.Or(e.Get("onlineMeetingUrl"))
	}
	people := []any{}
	for _, a := range py.List(e.Get("attendees")) {
		people = append(people, py.Obj{{K: "name", V: py.Or(py.Get(a, "emailAddress", "name"))}, {K: "address", V: py.Or(py.Get(a, "emailAddress", "address"))},
			{K: "answer", V: py.Or(py.Get(a, "status", "response"))}})
	}
	var reminder any
	if e.Get("isReminderOn") == true {
		reminder = e.Get("reminderMinutesBeforeStart")
	}
	return py.Obj{{K: "id", V: e.Get("id")}, {K: "title", V: py.Or(e.Get("subject"))}, {K: "start", V: when("start")}, {K: "end", V: when("end")},
		{K: "allDay", V: allDay}, {K: "location", V: py.Or(py.Get(e.Get("location"), "displayName"))},
		{K: "notes", V: py.Runes(py.Strip(notes), 4000)}, {K: "reminder", V: reminder}, {K: "online", V: online}, {K: "joinUrl", V: join},
		{K: "webLink", V: py.Or(e.Get("webLink"))}, {K: "organizer", V: py.Obj{{K: "name", V: py.Or(py.Get(e.Get("organizer"), "emailAddress", "name"))},
			{K: "address", V: py.Or(py.Get(e.Get("organizer"), "emailAddress", "address"))}}}, {K: "isOrganizer", V: e.Get("isOrganizer") == true},
		{K: "attendees", V: people}, {K: "answer", V: py.Or(py.Get(e.Get("responseStatus"), "response"))}, {K: "series", V: py.Or(e.Get("seriesMasterId"))},
		{K: "cancelled", V: e.Get("isCancelled") == true}, {K: "showAs", V: py.Or(e.Get("showAs"))}}
}

// calendarGraph: Graph's own refusal of the permission reads like the sign-in's.
func (b *Bridge) calendarGraph(product, key string, err error) error {
	var ge *GraphError
	if errors.As(err, &ge) {
		if ge.Status == 401 {
			b.calendar.mu.Lock()
			delete(b.calendar.held, pk{product, key})
			b.calendar.mu.Unlock()
		}
		if ge.Status == 401 || ge.Status == 403 && ge.Code != "ErrorAccessDenied" {
			return b.calendarRefusal(product, key)
		}
	}
	return err
}

// eventBody is what a new or changed event says to Graph: only the fields Weft sent. Times are local with their zone,
// so a series keeps its hour when the clocks change.
func eventBody(e py.Obj, isNew bool) (py.Obj, error) {
	out := py.Obj{}
	if title, ok := e.Get("title").(string); ok || isNew {
		if title = py.Strip(title); title == "" {
			return nil, invalid("Udalosť potrebuje názov.")
		}
		out = append(out, py.KV{K: "subject", V: title})
	}
	start, hasStart := e.Get("start").(string)
	end, hasEnd := e.Get("end").(string)
	if hasStart || hasEnd || isNew {
		zone, _ := e.Get("zone").(string)
		if localTime.FullMatch(start) == nil || localTime.FullMatch(end) == nil || zoneName.FullMatch(zone) == nil {
			return nil, invalid("Začiatku alebo koncu chýba čas.")
		}
		allDay := e.Get("allDay") == true
		if end < start || allDay && end == start {
			return nil, invalid("Koniec je pred začiatkom.")
		}
		if allDay && !(strings.HasSuffix(start, "T00:00:00") && strings.HasSuffix(end, "T00:00:00")) {
			return nil, invalid("Celodenná udalosť je od polnoci do polnoci.")
		}
		at := func(t string) py.Obj { return py.Obj{{K: "dateTime", V: t}, {K: "timeZone", V: zone}} }
		out = append(out, py.KV{K: "start", V: at(start)}, py.KV{K: "end", V: at(end)}, py.KV{K: "isAllDay", V: allDay})
	}
	if place, ok := e.Get("location").(string); ok {
		out = append(out, py.KV{K: "location", V: py.Obj{{K: "displayName", V: py.Strip(place)}}})
	}
	if notes, ok := e.Get("notes").(string); ok {
		out = append(out, py.KV{K: "body", V: py.Obj{{K: "contentType", V: "text"}, {K: "content", V: notes}}})
	}
	if e.Has("reminder") {
		minutes, ok := e.Get("reminder").(int64)
		out = append(out, py.KV{K: "isReminderOn", V: ok})
		if ok {
			out = append(out, py.KV{K: "reminderMinutesBeforeStart", V: max(minutes, 0)})
		}
	}
	return out, nil
}

// calendarOp is POST …/calendar.
func (b *Bridge) calendarOp(body py.Obj) (py.Obj, error) {
	product, _ := body.Get("product").(string)
	key, _ := body.Get("login").(string)
	calendar, _ := body.Get("calendar").(string)
	id, _ := body.Get("id").(string)
	op, _ := body.Get("op").(string)
	if products[product] == nil || calendar == "" || op != "create" && id == "" {
		return nil, invalid("Chýba kalendár alebo udalosť.")
	}
	if !b.featureOn("calendar") {
		return nil, calendarOff()
	}
	if b.accounts.Get(product, key) == nil {
		return nil, noLogin()
	}
	event := py.Dict(body.Get("event"))
	path := calendarPath(calendar) + "/events"
	method, url := "POST", path
	var send any
	switch op {
	case "create":
		made, err := eventBody(event, true)
		if err != nil {
			return nil, err
		}
		people, err := recipients(event.Get("attendees"))
		if err != nil {
			return nil, err
		}
		if len(people) > 0 {
			made = append(made, py.KV{K: "attendees", V: invited(people, nil)})
		}
		if event.Get("online") == true {
			made = append(made, py.KV{K: "isOnlineMeeting", V: true})
			if b.accounts.TenantOf(product, key) != consumers {
				made = append(made, py.KV{K: "onlineMeetingProvider", V: "teamsForBusiness"})
			}
		}
		if rule, ok := event.Get("recurrence").(py.Obj); ok {
			made = append(made, py.KV{K: "recurrence", V: rule})
		}
		if uid := py.Or(event.Get("uid")); uid != "" { // the same create sent again after a lost answer makes one event
			made = append(made, py.KV{K: "transactionId", V: py.Runes(uid, 100)})
		}
		send = made
	case "update":
		changed, err := eventBody(event, false)
		if err != nil {
			return nil, err
		}
		if event.Has("attendees") {
			people, err := recipients(event.Get("attendees"))
			if err != nil {
				return nil, err
			}
			old, err := b.calendarCall(product, key, "GET", path+"/"+q(id)+"?$select=attendees", nil)
			if err != nil {
				return nil, err
			}
			changed = append(changed, py.KV{K: "attendees", V: invited(people, py.List(old.Get("attendees")))})
		}
		if len(changed) == 0 {
			return py.Obj{}, nil
		}
		method, url, send = "PATCH", path+"/"+q(id), changed
	case "delete":
		method, url = "DELETE", path+"/"+q(id)
	case "answer":
		how := map[string]string{"yes": "accept", "maybe": "tentativelyAccept", "no": "decline"}[py.Or(body.Get("answer"))]
		if how == "" {
			return nil, invalid("Odpoveď je áno, možno alebo nie.")
		}
		url, send = path+"/"+q(id)+"/"+how, py.Obj{{K: "sendResponse", V: true}}
	default:
		return nil, invalid("Toto kalendár nevie.")
	}
	out, err := b.calendarCall(product, key, method, url, send)
	if err != nil {
		return nil, err
	}
	b.log("calendar:", op)
	if op == "create" || op == "update" {
		return py.Obj{{K: "event", V: calendarEvent(out)}}, nil
	}
	return py.Obj{}, nil
}

// invited are Graph's attendees: who was invited already stays as they were (optional, a room).
func invited(people, old []any) []any {
	out := []any{}
	for _, p := range people {
		kind := any("required")
		for _, o := range old {
			if strings.EqualFold(py.Or(py.Get(o, "emailAddress", "address")), py.Or(py.Get(p, "emailAddress", "address"))) {
				p, kind = py.Obj{{K: "emailAddress", V: py.Get(o, "emailAddress")}}, py.Get(o, "type")
				break
			}
		}
		out = append(out, append(p.(py.Obj), py.KV{K: "type", V: kind}))
	}
	return out
}

func (b *Bridge) calendarCall(product, key, method, url string, body any) (py.Obj, error) {
	token, err := b.calendarToken(product, key)
	if err != nil {
		return nil, err
	}
	v, _, _, err := b.graphRaw(token, method, url, body, nil, utcZone, 30, false)
	if err == nil {
		return py.Dict(v), nil
	}
	code, text := calendarFailure(b.calendarGraph(product, key, err))
	status := 502
	switch code {
	case "SK.KARCHI.NEEDS_CONSENT":
		status = 403
	case "M_NOT_FOUND":
		status, text = 404, "Udalosť medzitým zmizla."
	case "SK.KARCHI.REFUSED":
		status = 400
	case "M_LIMIT_EXCEEDED":
		status, text = 429, "Microsoft teraz neprijíma, skús to o chvíľu."
	case "SK.KARCHI.UNREACHABLE":
		status = 504
	}
	return nil, apiErr(status, code, text)
}
