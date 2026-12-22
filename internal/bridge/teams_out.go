package bridge

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// ---------------------------------------------------------------- Matrix → Teams

// take is an event the homeserver pushed: Karchi's own, in one of this bridge's rooms, not written by the bridge.
func (t *Teams) take(event py.Obj) {
	content := event.Get("content")
	if s, _ := event.Get("sender").(string); s != t.b.cfg.Admin || event.Get("sender") == nil {
		return
	}
	switch c := content.(type) {
	case py.Obj:
		if c.Has(mark) {
			return
		}
	case string:
		if strings.Contains(c, mark) {
			return
		}
	}
	if _, _, ok := t.chatOfRoom(py.Or(event.Get("room_id"))); !ok {
		return
	}
	switch py.Str(event.Get("type")) {
	case "m.room.message", "m.reaction", "m.room.redaction":
		if _, ok := event.Get("type").(string); !ok {
			return
		}
		t.outMu.Lock()
		t.outbox = append(t.outbox, event)
		t.outMu.Unlock()
		wake(t.wake)
	}
}

func (t *Teams) nextOut() (py.Obj, bool) {
	t.outMu.Lock()
	defer t.outMu.Unlock()
	if len(t.outbox) == 0 {
		return nil, false
	}
	e := t.outbox[0]
	t.outbox = t.outbox[1:]
	return e, true
}

// pyRepr is repr() of an exception: its kind and its message as one quoted argument.
func pyRepr(err error) string {
	text := err.Error()
	var p *PyError
	if errors.As(err, &p) {
		text = p.Text
	}
	return kindOf(err) + "(" + py.Str([]any{text})[1:len(py.Str([]any{text}))-1] + ")"
}

func (t *Teams) sendOutbox() error {
	for {
		event, ok := t.nextOut()
		if !ok {
			return nil
		}
		room := py.Str(event.Get("room_id"))
		account, chat, _ := t.chatOfRoom(room)
		id := py.Str(event.Get("event_id"))
		err := func() error {
			if len(t.b.accounts.Get("teams", account)) == 0 {
				return apiErr(401, "SK.KARCHI.BAD_CREDENTIALS", "not logged in: Teams účet je odhlásený")
			}
			switch py.Str(event.Get("type")) {
			case "m.reaction":
				return t.sendReaction(account, chat, room, event)
			case "m.room.redaction":
				return t.sendRedaction(account, chat, room, event)
			}
			rel := py.Dict(py.Dict(event.Get("content")).Get("m.relates_to"))
			if py.Str(rel.Get("rel_type")) == "m.replace" && rel.Get("rel_type") != nil {
				return t.sendEdit(account, chat, room, event)
			}
			return t.sendMessage(account, chat, room, event)
		}()
		if err == nil {
			continue
		}
		var ae *ApiError
		var th *Throttled
		var ge *GraphError
		var reason string
		switch {
		case errors.As(err, &ae):
			reason = ae.Message
			if needsKarchi[ae.Errcode] || ae.Errcode == "SK.KARCHI.NO_LOGIN" {
				reason = "not logged in, relogin"
			}
		case errors.As(err, &th):
			reason = "timed out: Teams teraz neprijíma, skús to o chvíľu"
		case errors.As(err, &ge):
			t.b.log("teams: send", ge.Status, ge.Code)
			reason = fmt.Sprintf("Teams správu odmietol (%d %s)", ge.Status, ge.Code)
		default:
			t.b.log("teams: send", pyRepr(err))
			reason = "Teams správu neprijal"
		}
		if err := t.failed(room, id, reason); err != nil {
			return err
		}
	}
}

func (t *Teams) msgOf(room, event string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var msg string
	if t.db.QueryRow("SELECT msg FROM parts WHERE room = ? AND event = ?", room, event).Scan(&msg) == nil {
		return msg
	}
	if t.db.QueryRow("SELECT msg FROM messages WHERE room = ? AND event = ?", room, event).Scan(&msg) == nil {
		return msg
	}
	return ""
}

// uploadDrive puts a file into Karchi's OneDrive (Microsoft Teams Chat Files, as Teams does), readable by the chat's
// people.
func (t *Teams) uploadDrive(account, chat, name string, data []byte) (py.Obj, error) {
	item, err := t.putFile(account, "/me/drive/root:/"+q("Microsoft Teams Chat Files")+"/"+q(name), data)
	if err != nil {
		return nil, err
	}
	members, err := t.membersOf(account, chat)
	if err != nil {
		return nil, err
	}
	var people []any
	for _, m := range members {
		if py.Truthy(m.Get("email")) && py.Lower(py.Str(m.Get("userId"))) != t.me(account) {
			people = append(people, py.Obj{{K: "email", V: py.Str(m.Get("email"))}})
		}
	}
	if len(people) > 0 {
		if !item.Has("id") {
			return nil, &PyError{"KeyError", "'id'"}
		}
		if _, err := t.graph(account, "POST", "/me/drive/items/"+q(py.Str(item.Get("id")))+"/invite", call{body: py.Obj{
			{K: "recipients", V: people}, {K: "requireSignIn", V: true}, {K: "sendInvitation", V: false}, {K: "roles", V: []any{"read"}}}}); err != nil {
			return nil, err
		}
	}
	return item, nil
}

// putFile writes a file to a path of a drive, under another name when that one is taken.
func (t *Teams) putFile(account, path string, data []byte) (py.Obj, error) {
	if len(data) <= 4*1024*1024 {
		return t.graph(account, "PUT", path+":/content?@microsoft.graph.conflictBehavior=rename", call{data: data,
			headers: map[string]string{"Content-Type": "application/octet-stream"}, timeout: 180})
	}
	session, err := t.graph(account, "POST", path+":/createUploadSession", call{body: py.Obj{{K: "item", V: py.Obj{{K: "@microsoft.graph.conflictBehavior", V: "rename"}}}}})
	if err != nil {
		return nil, err
	}
	if !session.Has("uploadUrl") {
		return nil, &PyError{"KeyError", "'uploadUrl'"}
	}
	got, err := t.b.uploadInSession(py.Str(session.Get("uploadUrl")), data)
	if err != nil {
		return nil, err
	}
	return py.Dict(got), nil
}

var textTypes = map[string]bool{"m.text": true, "m.notice": true, "m.emote": true}
var fileTypes = map[string]bool{"m.image": true, "m.file": true, "m.video": true, "m.audio": true}

func (t *Teams) sendMessage(account, chat, room string, event py.Obj) error {
	content := py.Dict(event.Get("content"))
	msgtype, _ := content.Get("msgtype").(string)
	text := ""
	if textTypes[msgtype] {
		text = quotedLines.SubStr(py.Or(content.Get("body")), "")
	}
	markup, mentions := t.markup(content, text)
	team, channelID, channel := channelOf(chat)
	var attachments, hosted []any
	if fileTypes[msgtype] {
		name := py.Or(content.Get("filename"))
		if name == "" {
			name = py.Or(content.Get("body"))
		}
		if name == "" {
			name = "subor"
		}
		kind := py.Or(py.Dict(content.Get("info")).Get("mimetype"))
		if kind == "" {
			kind = py.GuessType(name)
		}
		if kind == "" {
			kind = "application/octet-stream"
		}
		data, err := t.b.homeserverFile(py.Or(content.Get("url")), nil, fileMax, "súbor je väčší ako 25 MB")
		if err != nil {
			return err
		}
		caption := ""
		if py.Truthy(content.Get("filename")) && !pyEqual(content.Get("body"), content.Get("filename")) {
			caption = py.Or(content.Get("body"))
		}
		markup = strings.ReplaceAll(py.Escape(caption, true), "\n", "<br>")
		if msgtype == "m.image" && len(data) < smallAttach {
			hosted = append(hosted, py.Obj{{K: "@microsoft.graph.temporaryId", V: "1"}, {K: "contentBytes", V: base64.StdEncoding.EncodeToString(data)}, {K: "contentType", V: kind}})
			markup += `<img src="../hostedContents/1/$value" alt="obrázok">`
		} else {
			upload := t.uploadDrive
			if channel {
				upload = t.uploadToChannel
			}
			item, err := upload(account, chat, name, data)
			if err != nil {
				return err
			}
			guid := t.uuid()
			if m := guidRe.Search(py.Or(item.Get("eTag"))); m != nil {
				guid = m.G(0)
			}
			guid = py.Lower(guid)
			itemName := item.Get("name")
			if !py.Truthy(itemName) {
				itemName = name
			}
			attachments = append(attachments, py.Obj{{K: "id", V: guid}, {K: "contentType", V: "reference"}, {K: "contentUrl", V: item.Get("webUrl")}, {K: "name", V: itemName}})
			markup += `<attachment id="` + guid + `"></attachment>`
		}
	} else if !textTypes[msgtype] || py.Strip(text) == "" {
		return nil
	}
	answers := py.Dict(py.Dict(content.Get("m.relates_to")).Get("m.in_reply_to")).Get("event_id")
	quoted := ""
	if py.Truthy(answers) {
		quoted = t.msgOf(room, py.Str(answers))
	}
	inner := py.Obj{{K: "contentType", V: "html"}, {K: "content", V: markup}}
	body := py.Obj{{K: "body", V: inner}}
	if len(mentions) > 0 {
		body = append(body, py.KV{K: "mentions", V: mentions})
	}
	if len(attachments) > 0 || len(hosted) > 0 {
		if attachments == nil {
			attachments = []any{}
		}
		body = append(body, py.KV{K: "attachments", V: attachments})
	}
	if len(hosted) > 0 {
		body = append(body, py.KV{K: "hostedContents", V: hosted})
	}
	to, root := "/chats/"+q(chat)+"/messages", ""
	if channel {
		to = channelPath(team, channelID) + "/messages"
		if quoted != "" { // under the post, which is what is answered there
			root, quoted = t.rootOf(room, quoted), ""
			to += "/" + q(root) + "/replies"
		}
	}
	if quoted != "" {
		original, err := t.graph(account, "GET", "/chats/"+q(chat)+"/messages/"+q(quoted), call{})
		if err != nil {
			return err
		}
		preview := py.Runes(teamsText(py.Or(py.Dict(original.Get("body")).Get("content"))), 200)
		ref := py.Obj{{K: "id", V: quoted}, {K: "contentType", V: "messageReference"}, {K: "content", V: string(py.Marshal(py.Obj{
			{K: "messageId", V: quoted}, {K: "messagePreview", V: preview}, {K: "messageSender", V: original.Get("from")}}))}}
		body = body.Set("attachments", append(append([]any{}, py.List(body.Get("attachments"))...), ref))
		inner = inner.Set("content", `<attachment id="`+quoted+`"></attachment>`+markup)
		body = body.Set("body", inner)
	}
	sent, err := t.graph(account, "POST", to, call{body: body})
	if err != nil {
		return err
	}
	if !sent.Has("id") {
		return &PyError{"KeyError", "'id'"}
	}
	if err := t.noteRoot(room, py.Str(sent.Get("id")), root); err != nil {
		return err
	}
	id := py.Str(event.Get("event_id"))
	t.mu.Lock()
	_, err = t.db.Exec("INSERT OR REPLACE INTO messages VALUES (?, ?, ?, ?, 0)", room, py.Str(sent.Get("id")), id, py.Or(sent.Get("lastEditedDateTime")))
	if err == nil {
		_, err = t.db.Exec("INSERT OR IGNORE INTO parts VALUES (?, ?, ?)", id, room, py.Str(sent.Get("id")))
	}
	t.mu.Unlock()
	if err != nil {
		return err
	}
	return t.sent(room, id)
}

// pyEqual is == of two decoded JSON values.
func pyEqual(a, b any) bool { return string(py.Marshal(a)) == string(py.Marshal(b)) }

// markup is what Karchi wrote as Teams HTML; his @mentions of people in Teams become Teams mentions.
func (t *Teams) markup(content py.Obj, text string) (string, []any) {
	formatted, isStr := content.Get("formatted_body").(string)
	if f, _ := content.Get("format").(string); f == "org.matrix.custom.html" && isStr && strings.Contains(formatted, "matrix.to") {
		ghosts := map[string]string{}
		for _, oid := range ghostOid.FindAll(py.Unquote(formatted)) {
			ghosts["@teams_"+oid+":"+t.b.cfg.ServerName] = oid
		}
		return mentionMarkup(formatted, ghosts)
	}
	return strings.ReplaceAll(py.Escape(text, true), "\n", "<br>"), nil
}

func (t *Teams) sendEdit(account, chat, room string, event py.Obj) error {
	content := py.Dict(event.Get("content"))
	target := t.msgOf(room, py.Or(py.Dict(content.Get("m.relates_to")).Get("event_id")))
	if target == "" {
		return apiErr(404, "SK.KARCHI.UNKNOWN", "Teams túto správu nepozná")
	}
	if _, _, channel := channelOf(chat); channel {
		return apiErr(403, "SK.KARCHI.UNKNOWN", inTeamsOnly)
	}
	newContent := py.Dict(content.Get("m.new_content"))
	markup, mentions := t.markup(newContent, py.Or(newContent.Get("body")))
	body := py.Obj{{K: "body", V: py.Obj{{K: "contentType", V: "html"}, {K: "content", V: markup}}}}
	if len(mentions) > 0 {
		body = append(body, py.KV{K: "mentions", V: mentions})
	}
	if _, err := t.graph(account, "PATCH", "/chats/"+q(chat)+"/messages/"+q(target), call{body: body}); err != nil {
		return err
	}
	current, err := t.graph(account, "GET", "/chats/"+q(chat)+"/messages/"+q(target), call{})
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_, err = t.db.Exec("UPDATE messages SET edited = ? WHERE room = ? AND msg = ?", py.Or(current.Get("lastEditedDateTime")), room, target)
	return err
}

func (t *Teams) sendReaction(account, chat, room string, event py.Obj) error {
	rel := py.Dict(py.Dict(event.Get("content")).Get("m.relates_to"))
	target := t.msgOf(room, py.Or(rel.Get("event_id")))
	key := py.Or(rel.Get("key"))
	if target == "" || key == "" {
		return apiErr(404, "SK.KARCHI.UNKNOWN", "Teams túto správu nepozná")
	}
	if _, err := t.graph(account, "POST", t.messageURL(room, chat, target)+"/setReaction", call{body: py.Obj{{K: "reactionType", V: teamsReaction(key)}}}); err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_, err := t.db.Exec("INSERT OR REPLACE INTO reactions VALUES (?, ?, ?, ?, ?)", room, target, t.me(account), reactionKey(key), py.Str(event.Get("event_id")))
	return err
}

func (t *Teams) sendRedaction(account, chat, room string, event py.Obj) error {
	redacts := py.Or(event.Get("redacts"))
	if redacts == "" {
		redacts = py.Or(py.Dict(event.Get("content")).Get("redacts"))
	}
	var msg, kind string
	t.mu.Lock()
	err := t.db.QueryRow("SELECT msg, kind FROM reactions WHERE room = ? AND event = ? AND user = ?", room, redacts, t.me(account)).Scan(&msg, &kind)
	t.mu.Unlock()
	if err == nil {
		if _, err := t.graph(account, "POST", t.messageURL(room, chat, msg)+"/unsetReaction", call{body: py.Obj{{K: "reactionType", V: teamsReaction(kind)}}}); err != nil {
			return err
		}
		t.mu.Lock()
		defer t.mu.Unlock()
		_, err := t.db.Exec("DELETE FROM reactions WHERE room = ? AND event = ?", room, redacts)
		return err
	}
	target := t.msgOf(room, redacts)
	if target == "" {
		return nil // a notice or something Teams never had
	}
	if _, _, channel := channelOf(chat); channel {
		return apiErr(403, "SK.KARCHI.UNKNOWN", inTeamsOnly)
	}
	me := t.me(account)
	if _, err := t.graph(account, "POST", "/users/"+q(me)+"/chats/"+q(chat)+"/messages/"+q(target)+"/softDelete", call{}); err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_, err = t.db.Exec("UPDATE messages SET deleted = 1 WHERE room = ? AND msg = ?", room, target)
	return err
}

// ---------------------------------------------------------------- people, new chats

func (t *Teams) loginFor(loginID string) (string, error) {
	usable := t.b.accounts.Usable("teams")
	if loginID != "" {
		for _, u := range usable {
			if u == loginID {
				return loginID, nil
			}
		}
		return "", apiErr(404, "FI.MAU.NOT_LOGGED_IN", "not logged in: tento Teams účet tu nie je")
	}
	if len(usable) == 0 {
		return "", apiErr(404, "FI.MAU.NOT_LOGGED_IN", "not logged in: Teams nie je pripojený")
	}
	return usable[0], nil
}

func (t *Teams) person(account string, user py.Obj) py.Obj {
	oid := py.Lower(py.Or(user.Get("id")))
	mxid := "@teams_" + oid + ":" + t.b.cfg.ServerName
	dm := ""
	t.mu.Lock()
	rows, err := t.db.Query("SELECT c.room FROM chats c JOIN members m ON m.room = c.room WHERE c.account = ? "+
		"AND c.kind = 'oneOnOne' AND m.mxid = ?", account, mxid)
	if err == nil {
		for rows.Next() {
			_ = rows.Scan(&dm)
		}
		rows.Close()
	}
	t.mu.Unlock()
	ident := user.Get("mail")
	if !py.Truthy(ident) {
		ident = user.Get("userPrincipalName")
	}
	id := oid
	if py.Truthy(ident) {
		id = py.Str(ident)
	}
	out := py.Obj{{K: "id", V: oid}, {K: "name", V: py.Or(user.Get("displayName"))}, {K: "identifiers", V: []any{"teams:" + id}}, {K: "mxid", V: mxid}}
	if dm != "" {
		out = append(out, py.KV{K: "dm_room_mxid", V: dm})
	}
	return out
}

func (t *Teams) search(account, query string) ([]any, error) {
	text := py.Strip(strings.ReplaceAll(query, `"`, ""))
	if len([]rune(text)) < 2 {
		return []any{}, nil
	}
	found, err := t.graph(account, "GET", "/users?$top=20&$select=id,displayName,mail,userPrincipalName&$search="+
		q(`"displayName:`+text+`" OR "mail:`+text+`"`), call{headers: map[string]string{"ConsistencyLevel": "eventual"}})
	if err != nil {
		return nil, err
	}
	out := []any{}
	for _, u := range py.List(found.Get("value")) {
		if o, ok := u.(py.Obj); ok && py.Truthy(o.Get("id")) && py.Lower(py.Str(o.Get("id"))) != t.me(account) {
			out = append(out, t.person(account, o))
		}
	}
	return out, nil
}

func (t *Teams) resolve(account, ident string) (py.Obj, error) {
	user, err := t.graph(account, "GET", "/users/"+q(ident)+"?$select=id,displayName,mail,userPrincipalName", call{})
	var ge *GraphError
	if errors.As(err, &ge) && (ge.Status == 400 || ge.Status == 404) {
		return nil, apiErr(404, "M_NOT_FOUND", "Teams takého človeka nepozná.")
	}
	if err != nil {
		return nil, err
	}
	return t.person(account, user), nil
}

func (t *Teams) createDM(account, ident string) (py.Obj, error) {
	found, err := t.resolve(account, ident)
	if err != nil {
		return nil, err
	}
	if py.Truthy(found.Get("dm_room_mxid")) {
		return py.Obj{{K: "dm_room_mxid", V: found.Get("dm_room_mxid")}}, nil
	}
	bind := func(oid string) py.Obj {
		return py.Obj{{K: "@odata.type", V: "#microsoft.graph.aadUserConversationMember"}, {K: "roles", V: []any{"owner"}},
			{K: "user@odata.bind", V: "https://graph.microsoft.com/v1.0/users('" + oid + "')"}}
	}
	info, err := t.graph(account, "POST", "/chats", call{body: py.Obj{{K: "chatType", V: "oneOnOne"},
		{K: "members", V: []any{bind(t.me(account)), bind(py.Str(found.Get("id")))}}}})
	if err != nil {
		return nil, err
	}
	room, err := t.ensureRoom(account, info)
	if err != nil {
		return nil, err
	}
	return py.Obj{{K: "dm_room_mxid", V: room}}, nil
}

// run polls every usable Teams login and sends what Karchi wrote; the loop never dies.
func (t *Teams) run() {
	last := map[string]float64{}
	bot := false
	for {
		if !bot { // the appservice's own user writes rooms and notices
			_, err := t.b.matrix("POST", "/register", py.Obj{{K: "type", V: "m.login.application_service"}, {K: "username", V: "teamsbot"}}, "")
			var me *MatrixError
			switch {
			case err == nil:
				bot = true
			case errors.As(err, &me):
				bot = me.Errcode == "M_USER_IN_USE"
			}
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.b.log("teams: loop", fmt.Sprint(r))
				}
			}()
			if err := t.round(last); err != nil { // the next round tries again
				t.b.log("teams: loop", pyRepr(err))
			}
		}()
		timer := time.NewTimer(time.Duration(t.b.cfg.PollSeconds) * time.Second)
		select {
		case <-t.wake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

func (t *Teams) round(last map[string]float64) error {
	if err := t.sendOutbox(); err != nil {
		return err
	}
	for _, account := range t.b.accounts.Usable("teams") {
		if now()-last[account] < float64(t.b.cfg.PollSeconds) {
			continue
		}
		last[account] = now()
		if err := t.poll(account); err != nil {
			var th *Throttled
			var ae *ApiError
			var ge *GraphError
			var me *MatrixError
			switch {
			case errors.As(err, &th):
				last[account] = now() + th.Seconds
			case errors.As(err, &ae), errors.As(err, &ge), errors.As(err, &me):
				status, code := errAttrs(err)
				t.b.log("teams: poll", kindOf(err), status, code)
			default:
				return err
			}
		}
		if err := t.sendOutbox(); err != nil { // what Karchi wrote while a long poll ran goes out before the next one
			return err
		}
	}
	return t.lookAtChannels()
}
