package bridge

import (
	"database/sql"
	"errors"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

var reactionNames = [][2]string{{"like", "👍"}, {"heart", "❤️"}, {"laugh", "😆"}, {"surprised", "😮"}, {"sad", "😢"}, {"angry", "😡"}}

// reactionKey is Teams' reaction as the emoji Weft shows; reactions are kept by it in both directions.
func reactionKey(kind string) string {
	key := kind
	for _, r := range reactionNames {
		if r[0] == kind {
			key = r[1]
			break
		}
	}
	if key == "❤" || key == "♥️" || key == "♥" {
		return "❤️"
	}
	return key
}

// teamsReaction is Weft's emoji as Teams takes it: its six classic names, any other emoji as itself.
func teamsReaction(key string) string {
	want := reactionKey(key)
	for _, r := range reactionNames {
		if r[1] == want {
			return r[0]
		}
	}
	return key
}

var (
	emojiTag      = py.MustCompile(`<emoji\b[^>]*\balt="([^"]*)"[^>]*>(\s*</emoji>)?`, "is")
	attachmentTag = py.MustCompile(`<attachment\b[^>]*>\s*</attachment>`, "is")
	atTag         = py.MustCompile(`<at\b[^>]*>(.*?)</at>`, "is")
	imgTag        = py.MustCompile(`<img\b[^>]*>`, "is")
	atRe          = py.MustCompile(`<at\b[^>]*\bid="?(\d+)"?[^>]*>(.*?)</at>`, "is")
	pinRe         = py.MustCompile("(\\d+)", "")
	linkRe        = py.MustCompile(`<a\b[^>]*\bhref="https://matrix\.to/#/(@[^"/?]+)"[^>]*>(.*?)</a>`, "is")
	mxReply       = py.MustCompile(`<mx-reply>.*?</mx-reply>`, "is")
	hostedRe      = py.MustCompile(`<img\b[^>]*\bsrc="([^"]+/hostedContents/[^"/]+/\$value)"`, "i")
	ghostKey      = py.MustCompile(`[^a-z0-9-]`, "")
	entraID       = py.MustCompile(`[0-9a-f-]{36}`, "")
	durationRe    = py.MustCompile(`P(?:(\d+)D)?T?(?:(\d+)H)?(?:(\d+)M)?(?:(\d+)(?:\.\d+)?S)?`, "")
	quotedLines   = py.MustCompile(`^(> .*\n)+\n`, "")
	guidRe        = py.MustCompile(`[0-9A-Fa-f]{8}-[0-9A-Fa-f-]{27}`, "")
	ghostOid      = py.MustCompile(`@teams_([0-9a-f-]{36}):`, "")
)

func teamsText(markup string) string {
	s := emojiTag.Sub(markup, func(m *py.Match) string { return m.G(1) })
	s = attachmentTag.SubStr(s, "")
	s = atTag.Sub(s, func(m *py.Match) string { return "@" + m.G(1) })
	s = imgTag.SubStr(s, "")
	return htmlText(s)
}

// mentionMarkup is Weft's formatted_body (escaped text, <br> and matrix.to links, app.js textMessage) as Teams HTML: a
// link to a Teams person becomes <at>, listed in mentions; people maps ghost mxid -> Entra id.
func mentionMarkup(formatted string, people map[string]string) (string, []any) {
	formatted = mxReply.SubStr(formatted, "")
	mentions := []any{}
	out := linkRe.Sub(formatted, func(m *py.Match) string {
		mxid, name := py.Unquote(m.G(1)), strings.TrimLeft(htmlText(m.G(2)), "@")
		oid := people[mxid]
		if oid == "" {
			return py.Escape(name, true)
		}
		mentions = append(mentions, py.Obj{{K: "id", V: int64(len(mentions))}, {K: "mentionText", V: name},
			{K: "mentioned", V: py.Obj{{K: "user", V: py.Obj{{K: "id", V: oid}, {K: "displayName", V: name}, {K: "userIdentityType", V: "aadUser"}}}}}})
		return `<at id="` + strconv.Itoa(len(mentions)-1) + `">` + py.Escape(name, true) + `</at>`
	})
	return out, mentions
}

var teamsSchema = `
    CREATE TABLE IF NOT EXISTS chats (account TEXT NOT NULL, chat TEXT NOT NULL, room TEXT NOT NULL UNIQUE,
        kind TEXT NOT NULL DEFAULT '', name TEXT NOT NULL DEFAULT '', cursor TEXT NOT NULL DEFAULT '',
        preview INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (account, chat));
    CREATE TABLE IF NOT EXISTS ghosts (mxid TEXT PRIMARY KEY, name TEXT NOT NULL, photo INTEGER NOT NULL DEFAULT 0);
    CREATE TABLE IF NOT EXISTS members (room TEXT NOT NULL, mxid TEXT NOT NULL, PRIMARY KEY (room, mxid));
    -- A Teams message and the events it became (text first, then its files), edited: Teams' lastEditedDateTime.
    -- A message id is unique only within its chat, so everything is per room (one account's chat).
    CREATE TABLE IF NOT EXISTS messages (room TEXT NOT NULL, msg TEXT NOT NULL,
        event TEXT NOT NULL, edited TEXT NOT NULL DEFAULT '', deleted INTEGER NOT NULL DEFAULT 0,
        PRIMARY KEY (room, msg));
    CREATE INDEX IF NOT EXISTS messages_event ON messages (event);
    CREATE TABLE IF NOT EXISTS parts (event TEXT PRIMARY KEY, room TEXT NOT NULL, msg TEXT NOT NULL);
    CREATE TABLE IF NOT EXISTS reactions (room TEXT NOT NULL, msg TEXT NOT NULL, user TEXT NOT NULL,
        kind TEXT NOT NULL, event TEXT NOT NULL, PRIMARY KEY (room, msg, user, kind));
    -- A channel's reply and the post it is under.
    CREATE TABLE IF NOT EXISTS roots (room TEXT NOT NULL, msg TEXT NOT NULL, root TEXT NOT NULL, PRIMARY KEY (room, msg));
    CREATE TABLE IF NOT EXISTS kv (key TEXT PRIMARY KEY, value TEXT NOT NULL)
`

// chatDB opens teams.db, made or carried over from the first version (per account) in one transaction.
func chatDB(stateDir string) (*sql.DB, error) {
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(stateDir, "teams.db")+"?_busy_timeout=30000&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	cols := func(t string) map[string]bool {
		out := map[string]bool{}
		rows, err := tx.Query("PRAGMA table_info(" + t + ")")
		if err != nil {
			return out
		}
		defer rows.Close()
		for rows.Next() {
			var cid, notnull, pk int
			var name, kind string
			var def any
			if rows.Scan(&cid, &name, &kind, &notnull, &def, &pk) == nil {
				out[name] = true
			}
		}
		return out
	}
	names := func() map[string]bool {
		out := map[string]bool{}
		rows, err := tx.Query("SELECT name FROM sqlite_master WHERE type = 'table'")
		if err != nil {
			return out
		}
		defer rows.Close()
		for rows.Next() {
			var n string
			if rows.Scan(&n) == nil {
				out[n] = true
			}
		}
		return out
	}
	run := func() error {
		for _, t := range []string{"messages", "parts", "reactions"} {
			if cols(t)["account"] && !names()["old_"+t] {
				if _, err := tx.Exec("ALTER TABLE " + t + " RENAME TO old_" + t); err != nil {
					return err
				}
			}
		}
		if names()["old_messages"] {
			if _, err := tx.Exec("DROP INDEX IF EXISTS messages_event"); err != nil {
				return err
			}
		}
		for _, st := range strings.Split(teamsSchema, ";") {
			if strings.TrimSpace(st) != "" {
				if _, err := tx.Exec(st); err != nil {
					return err
				}
			}
		}
		old := names()
		if old["old_messages"] {
			stmts := []string{"INSERT OR IGNORE INTO messages SELECT room, msg, event, edited, deleted FROM old_messages"}
			if old["old_parts"] {
				stmts = append(stmts, "INSERT OR IGNORE INTO parts SELECT p.event, m.room, p.msg FROM old_parts p JOIN old_messages m USING (account, msg)")
			}
			if old["old_reactions"] {
				stmts = append(stmts, "INSERT OR IGNORE INTO reactions SELECT m.room, r.msg, r.user, r.kind, r.event FROM old_reactions r "+
					"JOIN old_messages m USING (account, msg)")
			}
			for _, st := range stmts {
				if _, err := tx.Exec(st); err != nil {
					return err
				}
			}
		}
		for _, t := range []string{"messages", "parts", "reactions"} {
			if _, err := tx.Exec("DROP TABLE IF EXISTS old_" + t); err != nil {
				return err
			}
		}
		return nil
	}
	if err := run(); err != nil {
		_ = tx.Rollback()
		db.Close()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// callEnded is (who started it, „Call (3:12)“) when a Teams system note says a call or meeting ended.
func callEnded(msg py.Obj) (py.Obj, string, bool) {
	detail, _ := msg.Get("eventDetail").(py.Obj)
	if !strings.HasSuffix(py.Or(detail.Get("@odata.type")), "callEndedEventMessageDetail") {
		return nil, "", false
	}
	if t, _ := detail.Get("callEventType").(string); t != "call" && t != "meeting" {
		return nil, "", false
	}
	var n [4]int64
	if took := durationRe.FullMatch(py.Or(detail.Get("callDuration"))); took != nil {
		for i := range n {
			if g := took.G(i + 1); g != "" {
				n[i], _ = py.Int(g)
			}
		}
	}
	days, hours, minutes, seconds := n[0], n[1], n[2], n[3]
	hours += days * 24
	length := ""
	if hours != 0 {
		length = " (" + strconv.FormatInt(hours, 10) + ":" + pad2(minutes) + ":" + pad2(seconds) + ")"
	} else if minutes != 0 || seconds != 0 {
		length = " (" + strconv.FormatInt(minutes, 10) + ":" + pad2(seconds) + ")"
	}
	who := py.Dict(py.Dict(detail.Get("initiator")).Get("user"))
	if !py.Truthy(detail.Get("initiator")) || !py.Truthy(py.Dict(detail.Get("initiator")).Get("user")) {
		who = py.Obj{{K: "displayName", V: "Teams"}}
	}
	return who, "Call" + length, true
}

func pad2(n int64) string {
	s := strconv.FormatInt(n, 10)
	if len(s) < 2 && n >= 0 {
		return "0" + s
	}
	return s
}

// Teams is Teams chats as Matrix rooms, for every connected Teams login.
type Teams struct {
	b  *Bridge
	db *sql.DB
	mu sync.Mutex // the database, as the Python bridge's self.lock

	wake   chan struct{}
	outMu  sync.Mutex
	outbox []py.Obj

	turn, sweep map[string]int // per account: which recently active chats, and which of all, are looked at again next
	roomsMu     sync.Mutex     // one room per chat, also when Ctrl+N and a poll meet

	readMu    sync.Mutex
	readKick  chan struct{}
	receipts  map[string][]string // room -> the events Karchi's last receipts there named
	receiptAt map[string]float64  // event -> when Karchi's receipt on it came (wall clock)
	dirty     map[string]bool     // rooms to look at again (a receipt, or a message of someone else)
	busy      map[string]bool     // rooms being looked at now
	readAt    map[string]time.Time
	readNext  time.Time

	lookMu   sync.Mutex
	lookedAt map[string]time.Time // account and channel -> when it was last read

	historyMu sync.Mutex // the archive's history pages go to Graph one at a time, HISTORY_GAP apart
	historyAt time.Time
}

func newTeams(b *Bridge) (*Teams, error) {
	db, err := chatDB(b.cfg.StateDir)
	if err != nil {
		return nil, err
	}
	return &Teams{b: b, db: db, wake: make(chan struct{}, 1), turn: map[string]int{}, sweep: map[string]int{},
		readKick: make(chan struct{}, 1), receipts: map[string][]string{}, receiptAt: map[string]float64{},
		dirty: map[string]bool{}, busy: map[string]bool{}, readAt: map[string]time.Time{}, lookedAt: map[string]time.Time{}}, nil
}

// ---------------------------------------------------------------- small helpers

func (t *Teams) kvGet(key string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var v string
	if err := t.db.QueryRow("SELECT value FROM kv WHERE key = ?", key).Scan(&v); err != nil {
		return "", false
	}
	return v, true
}

func (t *Teams) kvSet(key, value string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, err := t.db.Exec("INSERT OR REPLACE INTO kv VALUES (?, ?)", key, value)
	return err
}

func (t *Teams) graph(account, method, url string, c call) (py.Obj, error) {
	if t.b.ofChannels(url) {
		v, _, _, err := t.channelGraph(account, method, url, c)
		if err != nil {
			return nil, err
		}
		return py.Dict(v), nil
	}
	return t.b.accounts.GraphObj("teams", account, method, url, c)
}

func (t *Teams) graphRaw(account, url string, timeout int) ([]byte, string, error) {
	if t.b.ofChannels(url) {
		_, data, kind, err := t.channelGraph(account, "GET", url, call{raw: true, timeout: timeout})
		return data, kind, err
	}
	_, data, kind, err := t.b.accounts.Graph("teams", account, "GET", url, call{raw: true, timeout: timeout})
	return data, kind, err
}

func (t *Teams) me(account string) string {
	c := t.b.accounts.Get("teams", account)
	if c == nil || !c.Has("oid") {
		return py.Lower(account)
	}
	return py.Lower(py.Str(c.Get("oid")))
}

func (t *Teams) uuid() string { return randHex(16) }

func eventID(o py.Obj) (string, error) {
	if !o.Has("event_id") {
		return "", &PyError{"KeyError", "'event_id'"}
	}
	return py.Str(o.Get("event_id")), nil
}

func (t *Teams) ghost(account string, user py.Obj) (string, error) {
	oid := py.Lower(py.Or(user.Get("id")))
	if oid == t.me(account) {
		return t.b.cfg.Admin, nil
	}
	key := ghostKey.SubStr(oid, "")
	if key == "" {
		dn := py.Or(user.Get("displayName"))
		if dn == "" {
			dn = "Teams"
		}
		key = short(dn, 16)
	}
	mxid := "@teams_" + key + ":" + t.b.cfg.ServerName
	name := py.Strip(py.Or(user.Get("displayName")))
	var rowName string
	var rowPhoto int64
	t.mu.Lock()
	err := t.db.QueryRow("SELECT name, photo FROM ghosts WHERE mxid = ?", mxid).Scan(&rowName, &rowPhoto)
	t.mu.Unlock()
	found := err == nil
	if !found {
		if _, err := t.b.matrix("POST", "/register", py.Obj{{K: "type", V: "m.login.application_service"}, {K: "username", V: "teams_" + key}}, ""); err != nil && !isMatrix(err, "M_USER_IN_USE") {
			return "", err
		}
	}
	if name != "" && (!found || rowName != name) {
		if _, err := t.b.matrix("PUT", "/profile/"+q(mxid)+"/displayname", py.Obj{{K: "displayname", V: name}}, mxid); err != nil {
			return "", err
		}
	}
	if !found || (name != "" && rowName != name) {
		keep := name
		if keep == "" {
			keep = "Teams"
			if found {
				keep = rowName
			}
		}
		t.mu.Lock()
		_, err := t.db.Exec("INSERT INTO ghosts VALUES (?, ?, 0) ON CONFLICT(mxid) DO UPDATE SET name = excluded.name", mxid, keep)
		t.mu.Unlock()
		if err != nil {
			return "", err
		}
	}
	if (!found || rowPhoto == 0) && oid != "" && entraID.FullMatch(oid) != nil {
		if err := t.photo(account, oid, mxid); err != nil {
			return "", err
		}
	}
	return mxid, nil
}

// swallowed are the errors the Python bridge caught as (GraphError, Throttled, ApiError, MatrixError, OSError).
func swallowed(err error) bool {
	var p *PyError
	return !errors.As(err, &p) || p.Kind == "HTTPError"
}

// photo is the person's Teams photo, once; nobody's photo is tried again and again.
func (t *Teams) photo(account, oid, mxid string) error {
	err := func() error {
		data, kind, err := t.graphRaw(account, "/users/"+q(oid)+"/photos/96x96/$value", 30)
		if err != nil {
			return err
		}
		if len(data) > 0 && strings.HasPrefix(kind, "image/") {
			url, err := t.b.matrixUpload(data, "photo.jpg", kind)
			if err != nil {
				return err
			}
			if _, err := t.b.matrix("PUT", "/profile/"+q(mxid)+"/avatar_url", py.Obj{{K: "avatar_url", V: url}}, mxid); err != nil {
				return err
			}
		}
		return nil
	}()
	if err != nil && !swallowed(err) {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_, err = t.db.Exec("UPDATE ghosts SET photo = 1 WHERE mxid = ?", mxid)
	return err
}

func (t *Teams) join(room, mxid string) error {
	t.mu.Lock()
	var one int
	known := t.db.QueryRow("SELECT 1 FROM members WHERE room = ? AND mxid = ?", room, mxid).Scan(&one) == nil
	t.mu.Unlock()
	if known {
		return nil
	}
	if mxid != t.b.cfg.Admin {
		if _, err := t.b.matrix("POST", "/rooms/"+q(room)+"/invite", py.Obj{{K: "user_id", V: mxid}}, t.b.bot); err != nil && !isMatrix(err, "M_FORBIDDEN") {
			return err
		}
	}
	if _, err := t.b.matrix("POST", "/join/"+q(room), py.Obj{}, mxid); err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_, err := t.db.Exec("INSERT OR IGNORE INTO members VALUES (?, ?)", room, mxid)
	return err
}

func (t *Teams) chatOfRoom(room string) (account, chat string, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	ok = t.db.QueryRow("SELECT account, chat FROM chats WHERE room = ?", room).Scan(&account, &chat) == nil
	return
}

func (t *Teams) roomOf(account, chat string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var room string
	_ = t.db.QueryRow("SELECT room FROM chats WHERE account = ? AND chat = ?", account, chat).Scan(&room)
	return room
}

func (t *Teams) notice(room, text, about string) error {
	content := py.Obj{{K: "msgtype", V: "m.notice"}, {K: "body", V: text}, {K: mark, V: int64(1)}}
	if about != "" {
		content = append(content, py.KV{K: "m.relates_to", V: py.Obj{{K: "m.in_reply_to", V: py.Obj{{K: "event_id", V: about}}}}})
	}
	_, err := t.b.matrix("PUT", "/rooms/"+q(room)+"/send/m.room.message/"+t.uuid(), content, t.b.bot)
	return err
}

// sent is Weft's ✓ beside the message: Teams took it. The same event the mautrix bridges send (MSS).
func (t *Teams) sent(room, event string) error {
	_, err := t.b.matrix("PUT", "/rooms/"+q(room)+"/send/com.beeper.message_send_status/"+t.uuid(), py.Obj{
		{K: "m.relates_to", V: py.Obj{{K: "rel_type", V: "m.reference"}, {K: "event_id", V: event}}},
		{K: "status", V: "SUCCESS"}, {K: "network", V: "teams"}}, t.b.bot)
	if isMatrix(err) {
		t.b.log("teams: send status", err)
		return nil
	}
	return err
}

// failed is Weft's „neodišlo“ under the message: the wording of the mautrix bridges' notice (app.js bridgeFailure).
func (t *Teams) failed(room, event, reason string) error {
	err := t.notice(room, "⚠️ Your message was not bridged: "+reason, event)
	if isMatrix(err) {
		t.b.log("teams: failure notice", err)
		return nil
	}
	return err
}

// ---------------------------------------------------------------- rooms

func (t *Teams) membersOf(account, chat string) ([]py.Obj, error) {
	found, err := t.graph(account, "GET", "/chats/"+q(chat)+"/members", call{})
	if err != nil {
		return nil, err
	}
	var out []py.Obj
	for _, m := range py.List(found.Get("value")) {
		if o, ok := m.(py.Obj); ok && py.Truthy(o.Get("userId")) {
			out = append(out, o)
		}
	}
	return out, nil
}

func (t *Teams) chatName(account string, info py.Obj, members []py.Obj) string {
	if py.Truthy(info.Get("topic")) {
		return py.Str(info.Get("topic"))
	}
	if s, _ := info.Get("chatType").(string); s == "oneOnOne" {
		var other []py.Obj
		for _, m := range members {
			if py.Lower(py.Str(m.Get("userId"))) != t.me(account) {
				other = append(other, m)
			}
		}
		pick := py.Obj{}
		if len(other) > 0 {
			pick = other[0]
		} else if len(members) > 0 {
			pick = members[0]
		}
		return py.Or(pick.Get("displayName"))
	}
	return "" // a group without a name: Weft names it by its people, as Teams does
}

func (t *Teams) ensureRoom(account string, info py.Obj) (string, error) {
	t.roomsMu.Lock()
	defer t.roomsMu.Unlock()
	return t.makeRoom(account, info)
}

func (t *Teams) bridgeState(chat, name string) py.Obj {
	return py.Obj{{K: "bridgebot", V: t.b.bot}, {K: "creator", V: t.b.bot},
		{K: "protocol", V: py.Obj{{K: "id", V: "teams"}, {K: "displayname", V: "Microsoft Teams"}}},
		{K: "channel", V: py.Obj{{K: "id", V: chat}, {K: "displayname", V: name}}}}
}

func (t *Teams) makeRoom(account string, info py.Obj) (string, error) {
	if !info.Has("id") {
		return "", &PyError{"KeyError", "'id'"}
	}
	chat := py.Str(info.Get("id"))
	if room := t.roomOf(account, chat); room != "" {
		return room, nil
	}
	members, err := t.membersOf(account, chat)
	if err != nil {
		return "", err
	}
	var ghosts []string
	for _, m := range members {
		g, err := t.ghost(account, py.Obj{{K: "id", V: m.Get("userId")}, {K: "displayName", V: m.Get("displayName")}})
		if err != nil {
			return "", err
		}
		ghosts = append(ghosts, g)
	}
	name := t.chatName(account, info, members)
	kind, _ := info.Get("chatType").(string)
	direct := kind == "oneOnOne"
	state := []any{py.Obj{{K: "type", V: "m.bridge"}, {K: "state_key", V: "teams://" + short(account+chat, 20)}, {K: "content", V: t.bridgeState(chat, name)}}}
	create := py.Obj{{K: "preset", V: "private_chat"}, {K: "invite", V: []any{t.b.cfg.Admin}}, {K: "is_direct", V: direct}}
	if name != "" && !direct {
		create = append(create, py.KV{K: "name", V: name})
	}
	create = append(create, py.KV{K: "initial_state", V: state}, py.KV{K: "creation_content", V: py.Obj{{K: "m.federate", V: false}}})
	made, err := t.b.matrix("POST", "/createRoom", create, t.b.bot)
	if err != nil {
		return "", err
	}
	if !made.Has("room_id") {
		return "", &PyError{"KeyError", "'room_id'"}
	}
	room := py.Str(made.Get("room_id"))
	t.mu.Lock()
	tx, err := t.db.Begin()
	if err == nil {
		_, err = tx.Exec("INSERT INTO chats (account, chat, room, kind, name) VALUES (?, ?, ?, ?, ?)", account, chat, room, py.Or(info.Get("chatType")), name)
		if err == nil {
			_, err = tx.Exec("INSERT OR IGNORE INTO members VALUES (?, ?)", room, t.b.bot)
		}
		if err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
	}
	t.mu.Unlock()
	if err != nil {
		return "", err
	}
	if err := t.join(room, t.b.cfg.Admin); err != nil {
		return "", err
	}
	for _, mxid := range ghosts {
		if mxid != t.b.cfg.Admin {
			if err := t.join(room, mxid); err != nil {
				return "", err
			}
		}
	}
	return room, nil
}

// rename gives a group renamed in Teams its new name in Weft.
func (t *Teams) rename(account string, info py.Obj, room string) error {
	topic := py.Or(info.Get("topic"))
	var name, kind string
	t.mu.Lock()
	err := t.db.QueryRow("SELECT name, kind FROM chats WHERE room = ?", room).Scan(&name, &kind)
	t.mu.Unlock()
	if err != nil || kind == "oneOnOne" || topic == "" || topic == name {
		return nil
	}
	if _, err := t.b.matrix("PUT", "/rooms/"+q(room)+"/state/m.room.name/", py.Obj{{K: "name", V: topic}}, t.b.bot); err != nil {
		return err
	}
	chat := py.Str(info.Get("id"))
	if _, err := t.b.matrix("PUT", "/rooms/"+q(room)+"/state/m.bridge/"+q("teams://"+short(account+chat, 20)), t.bridgeState(chat, topic), t.b.bot); err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_, err = t.db.Exec("UPDATE chats SET name = ? WHERE room = ?", topic, room)
	return err
}

// sortedSet is sorted(set(xs)).
func sortedSet(xs []string) []any {
	seen := map[string]bool{}
	var keep []string
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			keep = append(keep, x)
		}
	}
	sort.Strings(keep)
	out := make([]any, len(keep))
	for i, s := range keep {
		out[i] = s
	}
	return out
}
