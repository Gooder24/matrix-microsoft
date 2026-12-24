package bridge

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// ---------------------------------------------------------------- Teams → Matrix

type teamsFile struct {
	name, kind string
	data       []byte // nil when too big or unreadable
	link       string
}

// filesOf are a message's photos and files.
func (t *Teams) filesOf(account string, msg py.Obj) ([]teamsFile, error) {
	var out []teamsFile
	for n, src := range hostedRe.FindAll(py.Or(py.Dict(msg.Get("body")).Get("content"))) {
		src = py.Unescape(src)
		if !strings.HasPrefix(src, t.b.cfg.Graph+"/") {
			continue // only Graph gets Karchi's token
		}
		data, kind, err := t.graphRaw(account, src, 120)
		if err != nil {
			var ge *GraphError
			var th *Throttled
			if errors.As(err, &ge) || errors.As(err, &th) {
				out = append(out, teamsFile{"obrazok-" + strconv.Itoa(n+1) + ".png", "image/png", nil, ""})
				continue
			}
			return nil, err
		}
		mime, _, _ := strings.Cut(kind, ";")
		ext := py.GuessExtension(mime)
		if ext == "" {
			ext = ".png"
		}
		if mime == "" {
			mime = "image/png"
		}
		if len(data) > fileMax {
			data = nil
		} else if data == nil {
			data = []byte{}
		}
		out = append(out, teamsFile{"obrazok-" + strconv.Itoa(n+1) + ext, mime, data, ""})
	}
	for _, a := range py.List(msg.Get("attachments")) {
		att, ok := a.(py.Obj)
		if !ok || py.Str(att.Get("contentType")) != "reference" || !py.Truthy(att.Get("contentUrl")) || att.Get("contentType") == nil {
			continue
		}
		url, name := py.Str(att.Get("contentUrl")), py.Or(att.Get("name"))
		if name == "" {
			name = "subor"
		}
		kind := py.GuessType(name)
		if kind == "" {
			kind = "application/octet-stream"
		}
		share := "u!" + base64.RawURLEncoding.EncodeToString([]byte(url))
		f, err := func() (teamsFile, error) {
			item, err := t.graph(account, "GET", "/shares/"+share+"/driveItem?$select=name,size,file,@microsoft.graph.downloadUrl", call{})
			if err != nil {
				return teamsFile{}, err
			}
			link := item.Get("@microsoft.graph.downloadUrl")
			if num(orDefault(item.Get("size"), int64(0))) > fileMax || !py.Truthy(link) {
				return teamsFile{name, kind, nil, url}, nil
			}
			_, data, _, err := t.b.graphRaw("", "GET", py.Str(link), nil, nil, nil, 180, true)
			if err != nil {
				return teamsFile{}, err
			}
			if data == nil {
				data = []byte{}
			}
			mime := py.Or(py.Dict(item.Get("file")).Get("mimeType"))
			if mime == "" {
				mime = kind
			}
			return teamsFile{name, mime, data, url}, nil
		}()
		if err != nil {
			var ge *GraphError
			var th *Throttled
			var ae *ApiError
			if errors.As(err, &ge) || errors.As(err, &th) || errors.As(err, &ae) {
				out = append(out, teamsFile{name, kind, nil, url})
				continue
			}
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}

func cardsOf(msg py.Obj) string {
	for _, a := range py.List(msg.Get("attachments")) {
		if att, ok := a.(py.Obj); ok {
			k := att.Get("contentType")
			if s, _ := k.(string); py.Truthy(k) && s != "reference" && s != "messageReference" {
				return "\n[Karta z Teams – otvor ju v Teams]"
			}
		}
	}
	return ""
}

// mentionID is a mention's id when Python's isinstance(id, int) holds (a bool counts, as 0 or 1).
func mentionID(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

// textOf is a Teams message's text, and its mentions as Weft reads them (formatted_body with matrix.to links).
func (t *Teams) textOf(account string, msg py.Obj) (string, py.Obj, error) {
	body := py.Dict(msg.Get("body"))
	markup := py.Or(body.Get("content"))
	if py.Lower(py.Str(body.Get("contentType"))) != "html" {
		return py.Strip(markup), nil, nil
	}
	people := map[int64]string{}
	for _, raw := range py.List(msg.Get("mentions")) {
		m := py.Dict(raw)
		user := py.Dict(py.Dict(m.Get("mentioned")).Get("user"))
		id, isInt := mentionID(m.Get("id"))
		if py.Truthy(user.Get("id")) && isInt {
			g, err := t.ghost(account, user)
			if err != nil {
				return "", nil, err
			}
			people[id] = g
		}
	}
	type named struct{ mxid, name string }
	var names []named
	text := teamsText(atRe.Sub(markup, func(m *py.Match) string {
		id, _ := py.Int(m.G(1))
		names = append(names, named{people[id], htmlText(m.G(2))})
		return "" + strconv.Itoa(len(names)-1) + ""
	}))
	if len(names) == 0 {
		return text, nil, nil
	}
	at := func(m *py.Match) named { i, _ := strconv.Atoi(m.G(1)); return names[i] }
	plain := pinRe.Sub(text, func(m *py.Match) string { return at(m).name })
	var linked []string
	for _, n := range names {
		if n.mxid != "" {
			linked = append(linked, n.mxid)
		}
	}
	if len(linked) == 0 {
		return plain, nil, nil
	}
	rich := pinRe.Sub(py.Escape(text, false), func(m *py.Match) string {
		n := at(m)
		if n.mxid == "" {
			return py.Escape(n.name, true)
		}
		return `<a href="https://matrix.to/#/` + py.Escape(n.mxid, true) + `">` + py.Escape(n.name, true) + `</a>`
	})
	return plain, py.Obj{{K: "format", V: "org.matrix.custom.html"}, {K: "formatted_body", V: strings.ReplaceAll(rich, "\n", "<br>")},
		{K: "m.mentions", V: py.Obj{{K: "user_ids", V: sortedSet(linked)}}}}, nil
}

func fromUser(msg py.Obj, def py.Obj) py.Obj {
	u := py.Dict(msg.Get("from")).Get("user")
	if !py.Truthy(u) {
		return def
	}
	return py.Dict(u)
}

// author is who wrote a message; what an app posted (a connector, a workflow) is the app's.
func author(msg py.Obj) py.Obj {
	name := py.Or(py.Get(msg.Get("from"), "application", "displayName"))
	if name == "" {
		name = "Teams"
	}
	return fromUser(msg, py.Obj{{K: "displayName", V: name}})
}

func (t *Teams) send(room, kind, txn string, content py.Obj, user string, ts int64) (string, error) {
	answer, err := t.b.matrix("PUT", "/rooms/"+q(room)+"/send/"+kind+"/"+txn, content, user, [2]string{"ts", strconv.FormatInt(ts, 10)})
	if err != nil {
		return "", err
	}
	return eventID(answer)
}

// post writes a new Teams message as events (text, then files); its first event. seen: history Karchi already read in
// Teams.
func (t *Teams) post(account, room string, msg py.Obj, seen bool) (string, error) {
	sender, err := t.ghost(account, author(msg))
	if err != nil {
		return "", err
	}
	if err := t.join(room, sender); err != nil {
		return "", err
	}
	ts := isoMS(msg.Get("createdDateTime"))
	if ts == 0 {
		ts = nowMS()
	}
	text, rich, err := t.textOf(account, msg)
	if err != nil {
		return "", err
	}
	if cards := cardsOf(msg); cards != "" {
		text, rich = text+cards, nil
	}
	if py.Truthy(msg.Get("subject")) {
		text, rich = py.Strip(py.Str(msg.Get("subject"))+"\n"+text), nil
	}
	reply := ""
	for _, a := range py.List(msg.Get("attachments")) {
		if att, ok := a.(py.Obj); ok && py.Str(att.Get("contentType")) == "messageReference" && att.Get("contentType") != nil && py.Truthy(att.Get("id")) {
			t.mu.Lock()
			var ev string
			if t.db.QueryRow("SELECT event FROM messages WHERE room = ? AND msg = ?", room, py.Str(att.Get("id"))).Scan(&ev) != nil {
				ev = ""
			}
			t.mu.Unlock()
			reply = ev
		}
	}
	if root := py.Or(msg.Get("replyToId")); reply == "" && root != "" { // a channel's reply
		t.mu.Lock()
		_ = t.db.QueryRow("SELECT event FROM messages WHERE room = ? AND msg = ?", room, root).Scan(&reply)
		t.mu.Unlock()
	}
	files, err := t.filesOf(account, msg)
	if err != nil {
		return "", err
	}
	if !msg.Has("id") {
		return "", &PyError{"KeyError", "'id'"}
	}
	ident := py.Str(msg.Get("id"))
	base := "teams-" + short(room+ident, 24)
	markKV := py.KV{K: mark, V: ident}
	rel := py.Obj{}
	if reply != "" {
		rel = py.Obj{{K: "m.relates_to", V: py.Obj{{K: "m.in_reply_to", V: py.Obj{{K: "event_id", V: reply}}}}}}
	}
	var events []string
	if text != "" || len(files) == 0 {
		body := text
		if body == "" {
			body = "[prázdna správa]"
		}
		content := append(append(append(py.Obj{{K: "msgtype", V: "m.text"}, {K: "body", V: body}}, rich...), markKV), rel...)
		ev, err := t.send(room, "m.room.message", base+"-0", content, sender, ts)
		if err != nil {
			return "", err
		}
		events = append(events, ev)
		rel = py.Obj{}
	}
	for n, f := range files {
		var content py.Obj
		if f.data == nil {
			tail := " (nedá sa preniesť, otvor ho v Teams)"
			if f.link != "" {
				tail = " " + f.link
			}
			content = append(append(py.Obj{{K: "msgtype", V: "m.text"}, {K: "body", V: "[Súbor: " + f.name + "]" + tail}}, markKV), rel...)
		} else {
			url, err := t.b.matrixUpload(f.data, f.name, f.kind)
			if err != nil {
				return "", err
			}
			msgtype := "m.file"
			switch {
			case strings.HasPrefix(f.kind, "image/"):
				msgtype = "m.image"
			case strings.HasPrefix(f.kind, "video/"):
				msgtype = "m.video"
			case strings.HasPrefix(f.kind, "audio/"):
				msgtype = "m.audio"
			}
			content = append(append(py.Obj{{K: "msgtype", V: msgtype}, {K: "body", V: f.name}, {K: "url", V: url},
				{K: "info", V: py.Obj{{K: "mimetype", V: f.kind}, {K: "size", V: int64(len(f.data))}}}}, markKV), rel...)
		}
		ev, err := t.send(room, "m.room.message", base+"-"+strconv.Itoa(n+1), content, sender, ts)
		if err != nil {
			return "", err
		}
		events = append(events, ev)
		rel = py.Obj{}
	}
	t.mu.Lock()
	err = func() error {
		tx, err := t.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback() // nothing of it stays for a later commit to carry
		if _, err := tx.Exec("INSERT OR REPLACE INTO messages VALUES (?, ?, ?, ?, 0)", room, ident, events[0], py.Or(msg.Get("lastEditedDateTime"))); err != nil {
			return err
		}
		for _, e := range events {
			if _, err := tx.Exec("INSERT OR IGNORE INTO parts VALUES (?, ?, ?)", e, room, ident); err != nil {
				return err
			}
		}
		if sender != t.b.cfg.Admin { // one transaction with the message: a check of Karchi's reading never sees one without the other
			if err := t.noteIncoming(tx, room, events[len(events)-1], ident, ts, seen); err != nil {
				return err
			}
		}
		return tx.Commit()
	}()
	t.mu.Unlock()
	if err != nil {
		return "", err
	}
	if sender != t.b.cfg.Admin && !seen {
		t.wantRead(room)
	}
	return events[0], nil
}

// ---------------------------------------------------------------- Karchi's reading → Teams
// Teams can only mark a whole chat read (markChatReadForUser). So it is told only when Karchi's receipt reaches the
// newest message someone else wrote there and Teams has no message of someone else the bridge has not brought: Weft's
// receipt stops before a message waiting for its reading window, so that one never shows as seen. The bridge's own
// receipts for history Karchi read in Teams come back here too; they name nothing Teams does not know. Graph's action
// has no message boundary: a message arriving in Teams between the last look (one GET) and the mark goes with it.

// noteIncoming writes the newest message of someone else in a room, in post's transaction.
func (t *Teams) noteIncoming(tx *sql.Tx, room, event, msg string, ts int64, seen bool) error {
	var raw string
	if tx.QueryRow("SELECT value FROM kv WHERE key = ?", "incoming:"+room).Scan(&raw) != nil {
		raw = "null"
	}
	now, _ := loads([]byte(raw))
	o, _ := now.(py.Obj)
	if !py.Truthy(now) || int64(num(orDefault(o.Get("ts"), int64(0)))) <= ts {
		// noted: when the bridge had it (a receipt given before then was not given for it)
		value := py.Marshal(py.Obj{{K: "event", V: event}, {K: "msg", V: msg}, {K: "ts", V: ts}, {K: "noted", V: now64()}})
		if _, err := tx.Exec("INSERT OR REPLACE INTO kv VALUES (?, ?)", "incoming:"+room, string(value)); err != nil {
			return err
		}
		if seen {
			if _, err := tx.Exec("INSERT OR REPLACE INTO kv VALUES (?, ?)", "marked:"+room, event); err != nil {
				return err
			}
		}
	}
	return nil
}

func now64() float64 { return now() }

// wantRead looks at a room again when a receipt waits there (the newest message, or one that held the chat back).
func (t *Teams) wantRead(room string) {
	t.readMu.Lock()
	defer t.readMu.Unlock()
	if len(t.receipts[room]) > 0 {
		t.dirty[room] = true
		wake(t.readKick)
	}
}

// receipt takes a receipt the homeserver pushed: Karchi's public m.read in one of this bridge's rooms.
func (t *Teams) receipt(edu py.Obj) {
	room := py.Or(edu.Get("room_id"))
	content, ok := edu.Get("content").(py.Obj)
	if py.Str(edu.Get("type")) != "m.receipt" || edu.Get("type") == nil || !ok {
		return
	}
	_, chat, known := t.chatOfRoom(room)
	if _, _, channel := channelOf(chat); !known || channel { // Graph has no „read“ of a channel
		return
	}
	for _, kv := range content {
		target := kv.K
		kinds, _ := kv.V.(py.Obj)
		readers, _ := kinds.Get("m.read").(py.Obj)
		mine, isDict := readers.Get(t.b.cfg.Admin).(py.Obj)
		thread := any("main")
		if mine.Has("thread_id") {
			thread = mine.Get("thread_id")
		}
		if !isDict || thread != "main" || !strings.HasPrefix(target, "$") {
			continue
		}
		// When Karchi gave it (the homeserver's time; a transaction can come late, after a bridge restart).
		given := now()
		switch v := mine.Get("ts").(type) {
		case int64:
			if v > 0 {
				given = float64(v) / 1000
			}
		case float64:
			if v > 0 {
				given = v / 1000
			}
		case bool:
			if v {
				given = 0.001
			}
		}
		t.readMu.Lock()
		if at, ok := t.receiptAt[target]; !ok || given < at {
			t.receiptAt[target] = given
		}
		// The last few targets, not only the newest arrived: a receipt from another device may be older.
		var seen []string
		for _, x := range t.receipts[room] {
			if x != target {
				seen = append(seen, x)
			}
		}
		seen = append(seen, target)
		if len(seen) > 20 {
			for _, x := range seen[:len(seen)-20] {
				delete(t.receiptAt, x)
			}
			seen = seen[len(seen)-20:]
		}
		t.receipts[room] = seen
		t.dirty[room] = true
		wake(t.readKick)
		t.readMu.Unlock()
	}
}

// readLoop looks at each chat with something new to tell, each in its own goroutine (one slow chat holds up no
// other), one chat at most every READ_GAP or after Microsoft's Retry-After.
func (t *Teams) readLoop() {
	pace := time.Duration(t.b.cfg.ReadPace * float64(time.Second))
	for {
		t.readMu.Lock()
		now := time.Now()
		var free, due []string
		for r := range t.dirty {
			if !t.busy[r] {
				free = append(free, r)
				if !t.readAt[r].After(now) {
					due = append(due, r)
				}
			}
		}
		sort.Strings(due)
		if len(due) > 0 && !t.readNext.After(now) {
			room := due[0]
			t.readNext = now.Add(pace)
			delete(t.dirty, room)
			t.busy[room] = true
			t.readMu.Unlock()
			go t.readOne(room)
			continue
		}
		wait := time.Duration(-1)
		for _, r := range free {
			if t.readAt[r].After(now) && (wait < 0 || t.readAt[r].Sub(now) < wait) {
				wait = t.readAt[r].Sub(now)
			}
		}
		if len(due) > 0 && (wait < 0 || t.readNext.Sub(now) < wait) {
			wait = t.readNext.Sub(now)
		}
		t.readMu.Unlock()
		if wait < 0 {
			<-t.readKick
			continue
		}
		timer := time.NewTimer(wait)
		select {
		case <-t.readKick:
		case <-timer.C:
		}
		timer.Stop()
	}
}

func (t *Teams) readOne(room string) {
	t.readMu.Lock()
	targets := append([]string(nil), t.receipts[room]...)
	t.readMu.Unlock()
	gap := time.Duration(t.b.cfg.ReadGap * float64(time.Second))
	var pause time.Duration
	again, best := false, ""
	func() {
		defer func() {
			if r := recover(); r != nil { // never leaves the chat busy for good
				t.b.log("teams: read", "panic", r)
				pause = gap
			}
		}()
		asked, b, err := t.markRead(room, targets)
		best = b
		var th *Throttled
		var ge *GraphError
		var ae *ApiError
		switch {
		case err == nil:
			if asked {
				pause = gap
			}
		case errors.As(err, &th):
			pause, again = max(gap, time.Duration(th.Seconds*float64(time.Second))), true
		case errors.As(err, &ge), errors.As(err, &ae):
			t.b.log("teams: read", err)
			pause = gap
		default:
			t.b.log("teams: read", kindOf(err), err)
			pause = gap
		}
	}()
	t.readMu.Lock()
	defer t.readMu.Unlock()
	delete(t.busy, room)
	if best != "" { // only the furthest of the looked-at receipts is kept, with those that came meanwhile
		looked := map[string]bool{}
		for _, x := range targets {
			looked[x] = true
		}
		keep := []string{best}
		for _, x := range t.receipts[room] {
			if !looked[x] && x != best {
				keep = append(keep, x)
			}
		}
		if len(keep) > 20 {
			keep = keep[:20]
		}
		t.receipts[room] = keep
		kept := map[string]bool{}
		for _, x := range keep {
			kept[x] = true
		}
		for _, x := range targets {
			if !kept[x] {
				delete(t.receiptAt, x)
			}
		}
	}
	if pause > 0 {
		t.readAt[room] = time.Now().Add(pause)
	}
	if again {
		t.dirty[room] = true
	}
	wake(t.readKick)
}

func (t *Teams) eventTS(room, event string) (int64, error) {
	got, err := t.b.matrix("GET", "/rooms/"+q(room)+"/event/"+q(event), nil, t.b.bot)
	if isMatrix(err) {
		return 0, nil // gone or not visible: it reaches nothing
	}
	if err != nil {
		return 0, err
	}
	v := got.Get("origin_server_ts")
	if !py.Truthy(v) {
		return 0, nil
	}
	return int64(num(v)), nil
}

// markRead tells Teams Karchi read the chat, if a target reaches its newest unread message. Returns whether Graph was
// asked (then the chat waits READ_GAP) and the furthest target.
func (t *Teams) markRead(room string, targets []string) (bool, string, error) {
	account, chat, _ := t.chatOfRoom(room)
	var creds py.Obj
	if account != "" {
		creds = t.b.accounts.Get("teams", account)
	}
	at := map[string]int64{}
	best, bestAt := "", int64(0)
	for i, x := range targets {
		ts, err := t.eventTS(room, x)
		if err != nil {
			return false, "", err
		}
		at[x] = ts
		if i == 0 || ts > bestAt {
			best, bestAt = x, ts
		}
	}
	// One snapshot of the newest message of someone else; the bridge writes a message and this note together.
	incoming, _ := t.kvGet("incoming:" + room)
	marked, hasMarked := t.kvGet("marked:" + room)
	newest := py.Dict(nil)
	if incoming != "" {
		v, err := loads([]byte(incoming))
		if err != nil {
			return false, "", err
		}
		newest = py.Dict(v)
	}
	if len(creds) == 0 || !py.Truthy(newest) {
		return false, best, nil
	}
	newestEvent := py.Str(newest.Get("event"))
	if hasMarked && newestEvent == marked {
		return false, best, nil // nothing came since Teams last knew the chat was read
	}
	// The newest message's last event (its last file), or an event past it whose receipt came after the bridge had the
	// message: a bridged message keeps its Teams time, so Karchi's reply sent before it arrived lies past it in time
	// without his having seen it. An earlier part, or another event at the same ms, is not enough.
	last, err := t.eventTS(room, newestEvent)
	if err != nil {
		return false, "", err
	}
	noted := num(orDefault(newest.Get("noted"), int64(0)))
	t.readMu.Lock()
	came := map[string]float64{}
	for _, x := range targets {
		came[x] = t.receiptAt[x]
	}
	t.readMu.Unlock()
	reaches := false
	for _, x := range targets {
		if x == newestEvent || (at[x] > last && came[x] > noted) {
			reaches = true
		}
	}
	if last == 0 || !reaches {
		return false, best, nil
	}
	// Teams' own newest messages: there must be one of someone else, and every such one must be one the bridge
	// brought, and nothing newer than the snapshot may have come meanwhile. Otherwise the chat would be marked with a
	// message Weft has not shown. Between this answer and the mark nothing else is asked.
	// One access token (valid at least a minute) for the look and the mark: no sign-in renewal between them.
	access, err := t.b.accounts.Token("teams", account, false)
	if err != nil {
		return false, "", err
	}
	v, _, _, err := t.b.graphRaw(access, "GET", "/chats/"+q(chat)+"/messages?$top=50&$orderby="+q("createdDateTime desc"), nil, nil, nil, 0, false)
	if err != nil {
		return false, "", err
	}
	var others []string
	for _, m := range py.List(py.Dict(v).Get("value")) {
		o, ok := m.(py.Obj)
		if !ok || py.Str(o.Get("messageType")) != "message" || o.Get("messageType") == nil || py.Truthy(o.Get("deletedDateTime")) {
			continue
		}
		if py.Lower(py.Or(fromUser(o, py.Obj{}).Get("id"))) != t.me(account) {
			others = append(others, py.Or(o.Get("id")))
		}
	}
	t.mu.Lock()
	stale := len(others) == 0
	for _, m := range others {
		var one int
		if t.db.QueryRow("SELECT 1 FROM messages WHERE room = ? AND msg = ?", room, m).Scan(&one) != nil {
			stale = true
		}
	}
	var again string
	if t.db.QueryRow("SELECT value FROM kv WHERE key = ?", "incoming:"+room).Scan(&again) != nil || again != incoming {
		stale = true
	}
	t.mu.Unlock()
	if stale {
		return true, best, nil
	}
	user := py.Obj{{K: "id", V: orDefault(creds.Get("oid"), account)}, {K: "tenantId", V: orDefault(creds.Get("tid"), "")}}
	if _, _, _, err := t.b.graphRaw(access, "POST", "/chats/"+q(chat)+"/markChatReadForUser", py.Obj{{K: "user", V: user}}, nil, nil, 0, false); err != nil {
		return false, "", err
	}
	if err := t.kvSet("marked:"+room, newestEvent); err != nil {
		return false, "", err
	}
	return true, best, nil
}

func (t *Teams) msgKnown(room, msg string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	var one int
	return t.db.QueryRow("SELECT 1 FROM messages WHERE room = ? AND msg = ?", room, msg).Scan(&one) == nil
}

// apply takes one message as Graph has it now: new, edited, deleted, or its reactions changed. Returns an event that
// may count as read (older than settleBefore).
func (t *Teams) apply(account, room string, msg py.Obj, settleBefore int64) (string, error) {
	kind, _ := msg.Get("messageType").(string)
	if kind == "systemEventMessage" && py.Truthy(msg.Get("id")) {
		return t.callLog(account, room, msg, settleBefore)
	}
	if kind != "message" || !py.Truthy(msg.Get("id")) {
		return "", nil
	}
	ident := py.Str(msg.Get("id"))
	var event, edited string
	var deleted int64
	t.mu.Lock()
	err := t.db.QueryRow("SELECT event, edited, deleted FROM messages WHERE room = ? AND msg = ?", room, ident).Scan(&event, &edited, &deleted)
	t.mu.Unlock()
	if err != nil {
		if py.Truthy(msg.Get("deletedDateTime")) {
			return "", nil
		}
		created := isoMS(msg.Get("createdDateTime"))
		if created == 0 {
			created = nowMS()
		}
		old := created < settleBefore
		ev, err := t.post(account, room, msg, old)
		if err != nil {
			return "", err
		}
		if err := t.react(account, room, ident, ev, msg); err != nil {
			return "", err
		}
		if old {
			return ev, nil
		}
		return "", nil
	}
	if deleted != 0 {
		return "", nil
	}
	if py.Truthy(msg.Get("deletedDateTime")) {
		t.mu.Lock()
		var parts []string
		rows, err := t.db.Query("SELECT event FROM parts WHERE room = ? AND msg = ?", room, ident)
		if err == nil {
			for rows.Next() {
				var p string
				if rows.Scan(&p) == nil {
					parts = append(parts, p)
				}
			}
			rows.Close()
			_, err = t.db.Exec("UPDATE messages SET deleted = 1 WHERE room = ? AND msg = ?", room, ident)
		}
		t.mu.Unlock()
		if err != nil {
			return "", err
		}
		if len(parts) == 0 {
			parts = []string{event}
		}
		for _, part := range parts {
			_, err := t.b.matrix("PUT", "/rooms/"+q(room)+"/redact/"+q(part)+"/"+t.uuid(),
				py.Obj{{K: "reason", V: "zmazané v Teams"}, {K: mark, V: int64(1)}}, t.b.bot)
			if isMatrix(err) {
				t.b.log("teams: redact", err)
			} else if err != nil {
				return "", err
			}
		}
		return "", nil
	}
	if py.Truthy(msg.Get("lastEditedDateTime")) && py.Str(msg.Get("lastEditedDateTime")) != edited {
		text, rich, err := t.textOf(account, msg)
		if err != nil {
			return "", err
		}
		if py.Truthy(msg.Get("subject")) {
			text, rich = py.Strip(py.Str(msg.Get("subject"))+"\n"+text), nil
		}
		sender, err := t.ghost(account, author(msg))
		if err != nil {
			return "", err
		}
		body := text
		if body == "" {
			body = "[prázdna správa]"
		}
		newContent := append(py.Obj{{K: "msgtype", V: "m.text"}, {K: "body", V: body}}, rich...)
		if _, err := t.b.matrix("PUT", "/rooms/"+q(room)+"/send/m.room.message/"+t.uuid(), py.Obj{
			{K: "msgtype", V: "m.text"}, {K: "body", V: "* " + body}, {K: "m.new_content", V: newContent}, {K: mark, V: ident},
			{K: "m.relates_to", V: py.Obj{{K: "rel_type", V: "m.replace"}, {K: "event_id", V: event}}}}, sender); err != nil {
			return "", err
		}
		t.mu.Lock()
		_, err = t.db.Exec("UPDATE messages SET edited = ? WHERE room = ? AND msg = ?", py.Str(msg.Get("lastEditedDateTime")), room, ident)
		t.mu.Unlock()
		if err != nil {
			return "", err
		}
	}
	return "", t.react(account, room, ident, event, msg)
}

// callLog is Teams' note that a call or meeting ended, as the call row Weft knows from the mautrix bridges: the text
// „Call (3:12)“ marked com.beeper.action_message, from whoever started it. Graph tells who started it and how long it
// took, not whether it had video or whether anybody answered; a call without a length is just „Call“. Teams' other
// system notes (somebody added, a call started, a recording) stay out of the room.
func (t *Teams) callLog(account, room string, msg py.Obj, settleBefore int64) (string, error) {
	who, body, ok := callEnded(msg)
	if !ok {
		return "", nil
	}
	ident := py.Str(msg.Get("id"))
	if t.msgKnown(room, ident) {
		return "", nil
	}
	sender, err := t.ghost(account, who)
	if err != nil {
		return "", err
	}
	if err := t.join(room, sender); err != nil {
		return "", err
	}
	ts := isoMS(msg.Get("createdDateTime"))
	if ts == 0 {
		ts = nowMS()
	}
	content := py.Obj{{K: "msgtype", V: "m.text"}, {K: "body", V: body},
		{K: "com.beeper.action_message", V: py.Obj{{K: "type", V: "call"}, {K: "call_type", V: ""}}}, {K: mark, V: ident}}
	event, err := t.send(room, "m.room.message", "teams-"+short(room+ident, 24)+"-0", content, sender, ts)
	if err != nil {
		return "", err
	}
	t.mu.Lock()
	_, err = t.db.Exec("INSERT OR REPLACE INTO messages VALUES (?, ?, ?, '', 0)", room, ident, event)
	if err == nil {
		_, err = t.db.Exec("INSERT OR IGNORE INTO parts VALUES (?, ?, ?)", event, room, ident)
	}
	t.mu.Unlock()
	if err != nil {
		return "", err
	}
	if ts < settleBefore {
		return event, nil
	}
	return "", nil
}

func (t *Teams) react(account, room, ident, event string, msg py.Obj) error {
	type uk struct{ user, kind string }
	now := map[uk]bool{}
	var order []uk
	for _, raw := range py.List(msg.Get("reactions")) {
		r, ok := raw.(py.Obj)
		if !ok {
			continue
		}
		u := py.Dict(r.Get("user"))
		id := py.Dict(u.Get("user")).Get("id")
		if !py.Truthy(id) {
			id = u.Get("id")
		}
		k := uk{py.Lower(py.Or(id)), reactionKey(py.Or(r.Get("reactionType")))}
		if k.user != "" && k.kind != "" && !now[k] {
			now[k] = true
			order = append(order, k)
		}
	}
	had := map[uk]string{}
	var hadOrder []uk
	t.mu.Lock()
	rows, err := t.db.Query("SELECT user, kind, event FROM reactions WHERE room = ? AND msg = ?", room, ident)
	if err == nil {
		for rows.Next() {
			var k uk
			var e string
			if rows.Scan(&k.user, &k.kind, &e) == nil {
				had[k] = e
				hadOrder = append(hadOrder, k)
			}
		}
		rows.Close()
	}
	t.mu.Unlock()
	if err != nil {
		return err
	}
	for _, k := range order {
		if _, ok := had[k]; ok {
			continue
		}
		mxid, err := t.ghost(account, py.Obj{{K: "id", V: k.user}})
		if err != nil {
			return err
		}
		if mxid != t.b.cfg.Admin {
			if err := t.join(room, mxid); err != nil {
				return err
			}
		}
		sent, err := t.b.matrix("PUT", "/rooms/"+q(room)+"/send/m.reaction/"+t.uuid(), py.Obj{
			{K: "m.relates_to", V: py.Obj{{K: "rel_type", V: "m.annotation"}, {K: "event_id", V: event}, {K: "key", V: k.kind}}}, {K: mark, V: ident}}, mxid)
		if err != nil {
			return err
		}
		ev, err := eventID(sent)
		if err != nil {
			return err
		}
		t.mu.Lock()
		_, err = t.db.Exec("INSERT OR REPLACE INTO reactions VALUES (?, ?, ?, ?, ?)", room, ident, k.user, k.kind, ev)
		t.mu.Unlock()
		if err != nil {
			return err
		}
	}
	for _, k := range hadOrder {
		if now[k] {
			continue
		}
		_, err := t.b.matrix("PUT", "/rooms/"+q(room)+"/redact/"+q(had[k])+"/"+t.uuid(), py.Obj{{K: mark, V: int64(1)}}, t.b.bot)
		if isMatrix(err) {
			t.b.log("teams: unreact", err)
		} else if err != nil {
			return err
		}
		t.mu.Lock()
		_, err = t.db.Exec("DELETE FROM reactions WHERE room = ? AND msg = ? AND user = ? AND kind = ?", room, ident, k.user, k.kind)
		t.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

// changes are the messages created or changed after cursor (ms; a new chat: its last page), oldest first.
func (t *Teams) changes(account, chat string, cursor int64) ([]py.Obj, error) {
	var url string
	pages := 1
	if cursor != 0 {
		url = "/chats/" + q(chat) + "/messages?$top=50&$orderby=" + q("lastModifiedDateTime desc") + "&$filter=" + q("lastModifiedDateTime gt "+iso(cursor))
		pages = 10
	} else {
		url = "/chats/" + q(chat) + "/messages?$top=" + strconv.Itoa(firstMessages) + "&$orderby=" + q("createdDateTime desc")
	}
	var out []py.Obj
	for range pages {
		page, err := t.graph(account, "GET", url, call{})
		if err != nil {
			return nil, err
		}
		for _, m := range py.List(page.Get("value")) {
			if o, ok := m.(py.Obj); ok {
				out = append(out, o)
			}
		}
		next := page.Get("@odata.nextLink")
		if !py.Truthy(next) {
			break
		}
		url = py.Str(next)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := isoMS(out[i].Get("createdDateTime")), isoMS(out[j].Get("createdDateTime"))
		if a != b {
			return a < b
		}
		return py.Str(out[i].Get("id")) < py.Str(out[j].Get("id"))
	})
	return out, nil
}

func (t *Teams) syncChat(account string, info py.Obj, settleBefore int64) error {
	room, err := t.ensureRoom(account, info)
	if err != nil {
		return err
	}
	if err := t.rename(account, info, room); err != nil {
		return err
	}
	var raw string
	t.mu.Lock()
	err = t.db.QueryRow("SELECT cursor FROM chats WHERE room = ?", room).Scan(&raw)
	t.mu.Unlock()
	if err != nil {
		return &PyError{"TypeError", "'NoneType' object is not subscriptable"}
	}
	cursor := int64(0)
	if raw != "" {
		n, ok := pyInt(raw)
		if !ok {
			return &PyError{"ValueError", "invalid literal for int() with base 10"}
		}
		cursor = n
	}
	messages, err := t.changes(account, py.Str(info.Get("id")), cursor)
	if err != nil {
		return err
	}
	settled := ""
	for _, msg := range messages {
		ev, err := t.apply(account, room, msg, settleBefore)
		if err != nil {
			return err
		}
		if ev != "" {
			settled = ev
		}
		at := isoMS(msg.Get("lastModifiedDateTime"))
		if at == 0 {
			at = isoMS(msg.Get("createdDateTime"))
		}
		cursor = max(cursor, at)
	}
	preview := isoMS(py.Dict(info.Get("lastMessagePreview")).Get("createdDateTime"))
	t.mu.Lock()
	_, err = t.db.Exec("UPDATE chats SET cursor = ?, preview = max(preview, ?) WHERE room = ?", strconv.FormatInt(cursor, 10), preview, room)
	t.mu.Unlock()
	if err != nil {
		return err
	}
	if settled != "" {
		if _, err := t.b.matrix("POST", "/rooms/"+q(room)+"/receipt/m.read/"+q(settled), py.Obj{}, t.b.cfg.Admin); err != nil {
			return err
		}
	}
	return nil
}

// pyInt is int() of a str: spaces around, a sign, _ between digits, any digits Python counts as decimal.
func pyInt(s string) (int64, bool) {
	s = py.Strip(s)
	neg := false
	if strings.HasPrefix(s, "-") || strings.HasPrefix(s, "+") {
		neg, s = s[0] == '-', s[1:]
	}
	if s == "" || strings.HasPrefix(s, "_") || strings.HasSuffix(s, "_") || strings.Contains(s, "__") {
		return 0, false
	}
	n, ok := py.Int(strings.ReplaceAll(s, "_", ""))
	if !ok {
		return 0, false
	}
	if neg {
		n = -n
	}
	return n, true
}

func (t *Teams) kvInt(key string, def int64) (int64, error) {
	v, ok := t.kvGet(key)
	if !ok || v == "" {
		return def, nil
	}
	n, good := pyInt(v)
	if !good {
		return 0, &PyError{"ValueError", "invalid literal for int() with base 10"}
	}
	return n, nil
}

// errAttrs are getattr(err, "status", "") and getattr(err, "code", "") or getattr(err, "errcode", "") of Python's
// exceptions.
func errAttrs(err error) (any, string) {
	var ae *ApiError
	var ge *GraphError
	var me *MatrixError
	switch {
	case errors.As(err, &ae):
		return ae.Status, ae.Errcode
	case errors.As(err, &ge):
		return ge.Status, ge.Code
	case errors.As(err, &me):
		return "", me.Errcode
	}
	return "", ""
}

func (t *Teams) poll(account string) error {
	sinceRaw, hasSince := t.kvGet("since:" + account)
	first := !hasSince
	since, err := t.kvInt("since:"+account, nowMS()-int64(t.b.cfg.FirstDays)*86400_000)
	if err != nil {
		return err
	}
	_ = sinceRaw
	polled, err := t.kvInt("polled:"+account, 0)
	if err != nil {
		return err
	}
	// On the first sync everything is history Karchi saw in Teams; later only what came after the last poll is new.
	settleBefore := polled
	if first {
		settleBefore = nowMS()
	}
	started := nowMS()
	// Once per account every chat Teams has, however old, gets its room (its newest page, already read); the archive
	// pages back the rest of its history (GET /history). Later polls read only the first page. A failed adoption is
	// tried again at most every ADOPT_RETRY, not on every poll.
	_, adopted := t.kvGet("adopted:" + account)
	tried, err := t.kvInt("adopt_try:"+account, 0)
	if err != nil && !adopted {
		return err
	}
	adopt := !adopted && nowMS()-tried >= int64(t.b.cfg.AdoptRetry)*1000
	if adopt {
		if err := t.kvSet("adopt_try:"+account, strconv.FormatInt(nowMS(), 10)); err != nil {
			return err
		}
	}
	url := "/me/chats?$expand=lastMessagePreview&$orderby=" + q("lastMessagePreview/createdDateTime desc") + "&$top=50"
	var chats []py.Obj
	pages := map[string]bool{}
	for url != "" && !pages[url] && len(pages) < adoptPages { // a repeated or endless nextLink ends here
		pages[url] = true
		page, err := t.graph(account, "GET", url, call{})
		if err != nil {
			return err
		}
		for _, c := range py.List(page.Get("value")) {
			if o, ok := c.(py.Obj); ok {
				chats = append(chats, o)
			}
		}
		url = ""
		if adopt && py.Truthy(page.Get("@odata.nextLink")) {
			url = py.Str(page.Get("@odata.nextLink"))
		}
	}
	whole := url == "" // the list was read to its end: only then is the adoption done
	var moved []py.Obj
	for _, info := range chats {
		if !py.Truthy(info.Get("id")) {
			continue
		}
		at := isoMS(py.Dict(info.Get("lastMessagePreview")).Get("createdDateTime"))
		var preview int64
		t.mu.Lock()
		err := t.db.QueryRow("SELECT preview FROM chats WHERE account = ? AND chat = ?", account, py.Str(info.Get("id"))).Scan(&preview)
		t.mu.Unlock()
		known := err == nil
		if !known && (at >= since || adopt && at > 0) || known && at > preview {
			moved = append(moved, info)
		}
	}
	// Edits, reactions and deletions do not move a chat: each poll looks again at two recently active chats and at
	// one more of all of them in turn, so an old chat catches up within (number of chats) polls.
	var recent, every []string
	t.mu.Lock()
	for _, q := range []struct {
		sql  string
		args []any
		into *[]string
	}{{"SELECT chat FROM chats WHERE account = ? AND preview > ? ORDER BY preview DESC LIMIT 12", []any{account, nowMS() - 3*86400_000}, &recent},
		{"SELECT chat FROM chats WHERE account = ? AND kind NOT LIKE 'channel%' ORDER BY chat", []any{account}, &every}} {
		rows, err := t.db.Query(q.sql, q.args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var c string
			if rows.Scan(&c) == nil {
				*q.into = append(*q.into, c)
			}
		}
		rows.Close()
	}
	t.mu.Unlock()
	ids := map[string]bool{}
	for _, i := range moved {
		ids[py.Str(i.Get("id"))] = true
	}
	var again []string
	for _, c := range recent {
		if !ids[c] {
			again = append(again, c)
		}
	}
	turn, sweep := t.turn[account], t.sweep[account]
	var picked []string
	for n := 0; n < min(2, len(again)); n++ {
		picked = append(picked, again[(turn+n)%len(again)])
	}
	if len(every) > 0 {
		picked = append(picked, every[sweep%len(every)])
	}
	t.turn[account], t.sweep[account] = turn+2, sweep+1
	added := map[string]bool{}
	for _, chat := range picked {
		if ids[chat] || added[chat] {
			continue
		}
		added[chat] = true
		info := py.Obj{{K: "id", V: chat}}
		for _, i := range chats {
			if py.Str(i.Get("id")) == chat {
				info = i
				break
			}
		}
		moved = append(moved, info)
	}
	failed := false
	for _, info := range moved {
		if err := t.syncChat(account, info, settleBefore); err != nil {
			var th *Throttled
			if errors.As(err, &th) {
				return err
			}
			failed = true // one chat must not hold up the others
			status, code := errAttrs(err)
			t.b.log("teams: chat sync", kindOf(err), status, code)
		}
	}
	t.readThere(account, chats)
	if first {
		if err := t.kvSet("since:"+account, strconv.FormatInt(since, 10)); err != nil {
			return err
		}
	}
	if adopt && whole && !failed { // else a later poll (ADOPT_RETRY) adopts again what is still missing
		if err := t.kvSet("adopted:"+account, strconv.FormatInt(started, 10)); err != nil {
			return err
		}
	}
	return t.kvSet("polled:"+account, strconv.FormatInt(started, 10))
}

// ---------------------------------------------------------------- older history → Weft's archive

// history is one page of a Teams chat older than before_ts (at first: than the room's oldest bridged message), for the
// archive's fetchMore (server/archive/bridges.ts): messages oldest first, cursor Graph's next page.
func (t *Teams) history(args map[string]string) (py.Obj, error) {
	room := args["room"]
	var account, chat string
	t.mu.Lock()
	err := t.db.QueryRow("SELECT account, chat FROM chats WHERE room = ?", room).Scan(&account, &chat)
	t.mu.Unlock()
	if err != nil {
		return nil, apiErr(404, "M_NOT_FOUND", "not a Teams room")
	}
	if len(t.b.accounts.Get("teams", account)) == 0 {
		return nil, apiErr(503, "SK.KARCHI.SIGNED_OUT", "Teams is signed out")
	}
	var url string
	_, _, channel := channelOf(chat)
	if channel {
		if url, err = t.channelHistoryURL(chat, args["cursor"]); err != nil {
			return nil, err
		}
	} else if cursor := args["cursor"]; cursor != "" {
		graphPath := urlPath(t.b.cfg.Graph)
		if !strings.HasPrefix(cursor, t.b.cfg.Graph+"/") || py.Unquote(urlPath(cursor)) != graphPath+"/chats/"+chat+"/messages" {
			return nil, apiErr(400, "M_INVALID_PARAM", "cursor is not this chat's page")
		}
		url = cursor
	} else {
		var before int64
		has := false
		if s := args["before_ts"]; s != "" {
			n, ok := pyInt(s)
			if !ok {
				return nil, apiErr(400, "M_INVALID_PARAM", "before_ts is a number")
			}
			before, has = n, true
		}
		if !has {
			if before, err = t.oldest(account, room, chat); err != nil {
				return nil, err
			}
		}
		if before == 0 {
			before = nowMS() + 1000
		}
		url = "/chats/" + q(chat) + "/messages?$top=50&$orderby=" + q("createdDateTime desc") + "&$filter=" + q("createdDateTime lt "+iso(before))
	}
	t.historyMu.Lock()
	gap := time.Duration(t.b.cfg.HistoryGap * float64(time.Second))
	if wait := gap - time.Since(t.historyAt); !t.historyAt.IsZero() && wait > 0 {
		time.Sleep(wait)
	}
	page, err := t.graph(account, "GET", url, call{})
	t.historyAt = time.Now()
	t.historyMu.Unlock()
	if err != nil {
		return nil, err
	}
	type entry struct {
		id string
		ts int64
		o  py.Obj
	}
	var out []entry
	found := py.List(page.Get("value"))
	if channel {
		found = nil
		messages, _ := channelMessages(page)
		for _, m := range messages {
			if !t.msgKnown(room, py.Or(m.Get("id"))) { // posts come by their last activity, so what the room has is in between
				found = append(found, m)
			}
		}
	}
	for _, raw := range found {
		msg, ok := raw.(py.Obj)
		if !ok || !py.Truthy(msg.Get("id")) || py.Truthy(msg.Get("deletedDateTime")) {
			continue
		}
		ts := isoMS(msg.Get("createdDateTime"))
		var user py.Obj
		var parts []any
		kind, _ := msg.Get("messageType").(string)
		if who, body, ended := callEnded(msg); kind == "systemEventMessage" && ended {
			user, parts = who, []any{py.Obj{{K: "kind", V: "m.text"}, {K: "body", V: body}}}
		} else if kind == "message" {
			user = author(msg)
			if parts, err = t.historyParts(account, msg); err != nil {
				return nil, err
			}
		} else {
			continue
		}
		if ts != 0 && len(parts) > 0 {
			sender := py.Or(user.Get("displayName"))
			if sender == "" {
				sender = "Teams"
			}
			id := py.Str(msg.Get("id"))
			out = append(out, entry{id, ts, py.Obj{{K: "id", V: id}, {K: "ts", V: ts}, {K: "sender", V: sender},
				{K: "me", V: py.Lower(py.Or(user.Get("id"))) == t.me(account)}, {K: "parts", V: parts}}})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].ts != out[j].ts {
			return out[i].ts < out[j].ts
		}
		return out[i].id < out[j].id
	})
	messages := make([]any, len(out))
	for i, e := range out {
		messages[i] = e.o
	}
	next := py.Or(page.Get("@odata.nextLink"))
	return py.Obj{{K: "messages", V: messages}, {K: "cursor", V: next}, {K: "has_more", V: next != ""}}, nil
}

// urlPath is urllib.parse.urlsplit(url).path.
func urlPath(url string) string {
	s := url
	if i := strings.Index(s, "://"); i >= 0 && !strings.ContainsAny(s[:i], "/?#") {
		s = s[i+3:]
		if j := strings.IndexAny(s, "/?#"); j >= 0 {
			s = s[j:]
		} else {
			return ""
		}
	}
	if j := strings.IndexAny(s, "?#"); j >= 0 {
		s = s[:j]
	}
	return s
}

// oldest is when the room's oldest bridged message was written (Teams ids grow with time); 0 for an empty room.
func (t *Teams) oldest(account, room, chat string) (int64, error) {
	t.mu.Lock()
	rows, err := t.db.Query("SELECT msg FROM messages WHERE room = ?", room)
	first, firstN, any := "", int64(0), false
	if err == nil {
		for rows.Next() {
			var m string
			if rows.Scan(&m) != nil || m == "" || strings.Trim(m, "0123456789") != "" {
				continue
			}
			n, ok := py.Int(m)
			if ok && (!any || n < firstN) {
				first, firstN, any = m, n, true
			}
		}
		rows.Close()
	}
	t.mu.Unlock()
	if err != nil {
		return 0, err
	}
	if !any {
		return 0, nil
	}
	got, err := t.graph(account, "GET", "/chats/"+q(chat)+"/messages/"+q(first), call{})
	var ge *GraphError
	if errors.As(err, &ge) && ge.Status == 404 {
		if firstN < nowMS() {
			return firstN, nil // gone from Teams: its id is its time in ms
		}
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return isoMS(got.Get("createdDateTime")), nil
}

// historyParts is an old message as the archive keeps it: its text (files named, with their Teams link), then its
// photos saved into the archive's media folder.
func (t *Teams) historyParts(account string, msg py.Obj) ([]any, error) {
	text, _, err := t.textOf(account, msg)
	if err != nil {
		return nil, err
	}
	text += cardsOf(msg)
	if py.Truthy(msg.Get("subject")) {
		text = py.Strip(py.Str(msg.Get("subject")) + "\n" + text)
	}
	for _, a := range py.List(msg.Get("attachments")) {
		if att, ok := a.(py.Obj); ok && py.Str(att.Get("contentType")) == "reference" && att.Get("contentType") != nil && py.Truthy(att.Get("contentUrl")) {
			name := py.Or(att.Get("name"))
			if name == "" {
				name = "subor"
			}
			text = py.Strip(text + "\n[Súbor: " + name + "] " + py.Str(att.Get("contentUrl")))
		}
	}
	var parts []any
	if text != "" {
		parts = append(parts, py.Obj{{K: "kind", V: "m.text"}, {K: "body", V: text}})
	}
	lost := py.Obj{{K: "kind", V: "m.text"}, {K: "body", V: "[Fotka – otvor ju v Teams]"}}
	for n, src := range hostedRe.FindAll(py.Or(py.Dict(msg.Get("body")).Get("content"))) {
		src = py.Unescape(src)
		if !strings.HasPrefix(src, t.b.cfg.Graph+"/") {
			continue // only Graph gets Karchi's token
		}
		data, kind, err := t.graphRaw(account, src, 120)
		if err != nil {
			var ge *GraphError
			var th *Throttled
			if errors.As(err, &ge) || errors.As(err, &th) {
				parts = append(parts, lost)
				continue
			}
			return nil, err
		}
		kind, _, _ = strings.Cut(kind, ";")
		if kind == "" {
			kind = "image/png"
		}
		if len(data) > archiveMediaMx {
			parts = append(parts, lost)
			continue
		}
		sum := sha256.Sum256(data)
		ext := py.GuessExtension(kind)
		if ext == "" {
			ext = ".png"
		}
		name := "teams/" + hex.EncodeToString(sum[:]) + ext
		path := filepath.Join(t.b.cfg.ArchiveMedia, name)
		if _, err := os.Stat(path); err != nil {
			if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
				return nil, err
			}
			tmp := filepath.Join(filepath.Dir(path), filepath.Base(path)+"."+randHex(16)+".tmp")
			if err := os.WriteFile(tmp, data, 0o666); err != nil {
				return nil, err
			}
			if err := os.Rename(tmp, path); err != nil {
				return nil, err
			}
		}
		parts = append(parts, py.Obj{{K: "kind", V: "m.image"}, {K: "body", V: "obrazok-" + strconv.Itoa(n+1)}, {K: "file", V: name}, {K: "mime", V: kind}})
	}
	if parts == nil {
		parts = []any{}
	}
	return parts, nil
}
