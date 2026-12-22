package bridge

import (
	"errors"
	"strings"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// Who is available in Teams, and Karchi's own status:
//
//	GET  …/presence?ids=<Entra ids>   {"people": {id: {"availability", "activity", "away"}}, "me": [{"login", "name", …}]}
//	POST …/presence {"login", "status": "Available" | … | ""}   "" lets Teams decide again

const presenceMax = 100

// Teams' statuses a person may choose, with the activity each goes with.
var statuses = map[string]string{"Available": "Available", "Busy": "Busy", "DoNotDisturb": "DoNotDisturb", "BeRightBack": "BeRightBack",
	"Away": "Away", "Offline": "OffWork"}

// What an app may say of its own session; the chosen status lies over it.
var sessions = map[string][2]string{"Available": {"Available", "Available"}, "Busy": {"Available", "Available"},
	"DoNotDisturb": {"Available", "Available"}, "BeRightBack": {"Away", "Away"}, "Away": {"Away", "Away"}}

const sessionLasts = "PT4H" // the longest Microsoft keeps an app's session

func (t *Teams) presence(args map[string]string) (py.Obj, error) {
	if err := t.b.partOn("presence"); err != nil {
		return nil, err
	}
	asked := map[string]bool{}
	for _, id := range strings.Split(args["ids"], ",") {
		if id = py.Lower(py.Strip(id)); entraID.FullMatch(id) != nil && len(asked) < presenceMax {
			asked[id] = true
		}
	}
	people, me := py.Obj{}, []any{}
	var failed error
	for _, key := range t.b.accounts.Usable("teams") {
		own := t.me(key)
		ids := []any{own}
		for _, id := range t.known(key) { // a person of one school is asked for with that school's account only
			if asked[id] {
				ids = append(ids, id)
				delete(asked, id)
			}
		}
		got, err := t.b.partCall("teams", key, "presence", "", "POST", "/communications/getPresencesByUserId", py.Obj{{K: "ids", V: ids}}, nil)
		if err != nil {
			failed = err
			continue
		}
		for _, p := range py.List(got.Get("value")) {
			id := py.Lower(py.Or(py.Get(p, "id")))
			is := py.Obj{{K: "availability", V: py.Or(py.Get(p, "availability"))}, {K: "activity", V: py.Or(py.Get(p, "activity"))},
				{K: "away", V: py.Get(p, "outOfOfficeSettings", "isOutOfOffice") == true}}
			if id == own {
				chosen, _ := t.kvGet("status:" + key)
				me = append(me, append(py.Obj{{K: "login", V: key}, {K: "name", V: py.Or(t.b.accounts.Get("teams", key).Get("email"))}, {K: "chosen", V: chosen}}, is...))
			} else {
				people = append(people, py.KV{K: id, V: is})
			}
		}
	}
	if len(me) == 0 && failed != nil {
		return nil, failed
	}
	return py.Obj{{K: "people", V: people}, {K: "me", V: me}}, nil
}

// known are the Entra ids of everyone in an account's rooms.
func (t *Teams) known(account string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	rows, err := t.db.Query("SELECT DISTINCT m.mxid FROM members m JOIN chats c ON c.room = m.room WHERE c.account = ?", account)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var mxid string
		if rows.Scan(&mxid) == nil {
			if m := ghostOid.Match(mxid); m != nil {
				out = append(out, m.G(1))
			}
		}
	}
	return out
}

// setPresence: a chosen status shows only while some session of the person's Teams exists, so Weft also says it is one
// for the next hours; without that somebody who has Weft instead of Teams would read as offline whatever they chose.
func (t *Teams) setPresence(body py.Obj) (py.Obj, error) {
	if err := t.b.partOn("presence"); err != nil {
		return nil, err
	}
	key, err := t.loginFor(py.Or(body.Get("login")))
	if err != nil {
		return nil, err
	}
	status := py.Or(body.Get("status"))
	if status != "" && statuses[status] == "" {
		return nil, invalid("Taký stav Teams nemá.")
	}
	base := "/users/" + q(t.me(key)) + "/presence/"
	do := func(action string, what py.Obj) error {
		_, err := t.b.partCall("teams", key, "presence", "Microsoft tento účet nepozná.", "POST", base+action, what, nil)
		return err
	}
	app := py.Str(t.b.appOf("teams", key))
	if s, ok := sessions[status]; ok {
		if err := do("setPresence", py.Obj{{K: "sessionId", V: app}, {K: "availability", V: s[0]}, {K: "activity", V: s[1]}, {K: "expirationDuration", V: sessionLasts}}); err != nil {
			return nil, err
		}
		err = do("setUserPreferredPresence", py.Obj{{K: "availability", V: status}, {K: "activity", V: statuses[status]}})
	} else {
		if status == "" {
			err = do("clearUserPreferredPresence", py.Obj{})
		} else {
			err = do("setUserPreferredPresence", py.Obj{{K: "availability", V: status}, {K: "activity", V: statuses[status]}})
		}
		if err == nil { // Weft's own session ends too, if there is one
			var ae *ApiError
			if err = do("clearPresence", py.Obj{{K: "sessionId", V: app}}); errors.As(err, &ae) && ae.Status == 404 {
				err = nil
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if err := t.kvSet("status:"+key, status); err != nil {
		return nil, err
	}
	t.b.log("teams: status changed")
	return py.Obj{}, nil
}

// appOf is the id of the app a login was made with.
func (b *Bridge) appOf(product, key string) any {
	if id := b.accounts.Get(product, key).Get("client"); py.Truthy(id) {
		return id
	}
	return b.clientOrDefault().Get("client_id")
}
