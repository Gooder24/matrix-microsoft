package bridge

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

const (
	me  = "00000000-0000-0000-0000-000000000001"
	eva = "00000000-0000-0000-0000-000000000002"
)

// channelWorld is a team with one channel, and a homeserver that keeps what the bridge sends.
type channelWorld struct {
	mu     sync.Mutex
	posts  []map[string]any
	rooms  int
	events []string // the events its messages became
	other  []string // invites, joins, leaves, receipts
	calls  []string // what Graph was asked to change, with the body
	n      int
}

func at(minute int) string { return fmt.Sprintf("2026-12-22T10:%02d:00Z", minute) }

func written(id, who, text string, minute int, more map[string]any) map[string]any {
	m := map[string]any{"id": id, "messageType": "message", "createdDateTime": at(minute), "lastModifiedDateTime": at(minute),
		"from": map[string]any{"user": map[string]any{"id": who, "displayName": "Eva"}}, "body": map[string]any{"contentType": "text", "content": text}}
	for k, v := range more {
		m[k] = v
	}
	return m
}

func (c *channelWorld) install(f *fake) {
	const channel = "/teams/T1/channels/19%3Ac%40thread.tacv2"
	f.set(func() {
		f.token = func(w http.ResponseWriter, form url.Values) {
			reply(w, 200, map[string]any{"access_token": map[bool]string{true: "channels", false: "x"}[strings.Contains(form.Get("scope"), "ChannelMessage.Read.All")], "expires_in": 3600})
		}
		f.graph = func(w http.ResponseWriter, r *http.Request, path string, body []byte) {
			c.mu.Lock()
			defer c.mu.Unlock()
			path = strings.Replace(path, "19:c@thread", "19%3Ac%40thread", 1) // as Graph's own next page writes it
			if teams := strings.HasPrefix(path, "/teams/") || path == "/me/joinedTeams"; teams != (r.Header.Get("Authorization") == "Bearer channels") {
				reply(w, 401, map[string]any{})
				return
			}
			if r.Method != "GET" {
				c.calls = append(c.calls, r.Method+" "+path+" "+string(body))
			}
			switch {
			case path == "/me/joinedTeams":
				reply(w, 200, map[string]any{"value": []any{map[string]any{"id": "T1", "displayName": "Projekt"}}})
			case path == "/teams/T1":
				reply(w, 200, map[string]any{"id": "T1", "displayName": "Projekt"})
			case path == "/teams/T1/channels":
				reply(w, 200, map[string]any{"value": []any{map[string]any{"id": "19:c@thread.tacv2", "displayName": "General"}}})
			case path == channel:
				reply(w, 200, map[string]any{"displayName": "General"})
			case path == channel+"/filesFolder":
				reply(w, 200, map[string]any{"id": "F", "parentReference": map[string]any{"driveId": "D"}})
			case strings.HasPrefix(path, "/drives/D/items/F"):
				reply(w, 201, map[string]any{"id": "I", "name": "plan.pdf", "webUrl": "https://files.test/plan.pdf", "eTag": `"{11111111-2222-3333-4444-555555555555},1"`})
			case path == channel+"/messages" && r.Method == "GET":
				page := map[string]any{"value": c.posts}
				if r.URL.Query().Get("$skiptoken") != "" {
					page["value"] = []any{written("5", eva, "dávno", 0, nil)}
				} else {
					page["@odata.nextLink"] = "http://" + r.Host + "/v1.0/teams/T1/channels/19:c@thread.tacv2/messages?$skiptoken=2"
				}
				reply(w, 200, page)
			case r.Method == "POST" && strings.HasPrefix(path, channel+"/messages"):
				c.n++
				reply(w, 201, map[string]any{"id": fmt.Sprintf("9%02d", c.n)})
			default:
				reply(w, 404, map[string]any{})
			}
		}
		f.matrix = func(w http.ResponseWriter, r *http.Request, path string) {
			c.mu.Lock()
			defer c.mu.Unlock()
			switch {
			case strings.HasSuffix(path, "/createRoom"):
				c.rooms++
				reply(w, 200, map[string]any{"room_id": fmt.Sprintf("!c%d:weft.test", c.rooms)})
			case strings.Contains(path, "/send/m.room.message/"):
				c.n++
				c.events = append(c.events, fmt.Sprintf("$%d", c.n))
				reply(w, 200, map[string]any{"event_id": fmt.Sprintf("$%d", c.n)})
			case strings.Contains(path, "/media/"):
				_, _ = w.Write([]byte("%PDF"))
			default:
				p, _ := url.PathUnescape(path[strings.Index(path, "v3/")+3:])
				c.other = append(c.other, r.Method+" "+p)
				reply(w, 200, map[string]any{"event_id": "$x"})
			}
		}
	})
}

func TestChannels(t *testing.T) {
	b, f := setup(t)
	b.cfg.ChannelSeconds = 300
	c := &channelWorld{}
	c.install(f)
	b.accounts.Put("teams", "t", creds(me, "tenant", "r"), access{"x", now() + 3600})
	tm := b.teams
	c.posts = []map[string]any{written("20", eva, "Termín je piatok", 5, map[string]any{"subject": "Plán", "replies": []any{written("21", me, "Beriem", 6, map[string]any{"replyToId": "20"})}})}
	op := func(kv ...py.KV) (py.Obj, error) {
		return tm.channelOp(append(py.Obj{{K: "login", V: "t"}, {K: "team", V: "T1"}, {K: "channel", V: "19:c@thread.tacv2"}}, kv...))
	}
	on := py.KV{K: "op", V: "on"}
	listed := func() string {
		out, err := tm.channels()
		if err != nil {
			t.Fatal(err)
		}
		return string(py.Marshal(out))
	}
	if got := listed(); !strings.Contains(got, `"name": "General", "on": false`) || !strings.Contains(got, `"name": "Projekt"`) {
		t.Fatal(got)
	}
	made, err := op(on)
	if err != nil {
		t.Fatal(err)
	}
	room := py.Or(made.Get("room"))
	if !strings.Contains(listed(), `"on": true, "room": "`+room) {
		t.Fatal(listed())
	}
	look := func() {
		if err := tm.lookAtChannels(); err != nil {
			t.Fatal(err)
		}
	}
	look()
	event := func(msg string) string {
		var ev string
		_ = tm.db.QueryRow("SELECT event FROM messages WHERE room = ? AND msg = ?", room, msg).Scan(&ev)
		return ev
	}
	if event("20") == "" || event("21") == "" || tm.rootOf(room, "21") != "20" || !strings.Contains(strings.Join(c.other, "\n"), "/receipt/m.read/"+event("21")) {
		t.Fatalf("the first page, read: %v %v", c.events, c.other)
	}
	// nothing is asked again before its time; Weft opening the channel asks at once, but not every moment
	had := len(c.events)
	c.posts = append([]map[string]any{written("30", eva, "Nové", 20, nil)}, c.posts...)
	look()
	if len(c.events) != had {
		t.Fatal("read before its time")
	}
	if _, err := tm.channelOp(py.Obj{{K: "op", V: "look"}, {K: "room", V: room}}); err != nil {
		t.Fatal(err)
	}
	look()
	if len(c.events) != had {
		t.Fatal("two looks within seconds")
	}
	again := func() {
		tm.lookedAt = map[string]time.Time{}
		look()
	}
	again()
	if event("30") == "" || len(c.events) != had+1 {
		t.Fatalf("only the new post comes: %v", c.events)
	}
	// a new reply to a post older than the room brings that post too
	c.posts = append([]map[string]any{written("7", eva, "Stará téma", 1, map[string]any{"replies": []any{written("31", eva, "Ožilo to", 25, map[string]any{"replyToId": "7"})}})}, c.posts...)
	again()
	if event("7") == "" || event("31") == "" || len(c.events) != had+3 {
		t.Fatalf("an old post with a new reply: %v", c.events)
	}

	// what Karchi writes: a new post, an answer under its post (also to a reply), a reaction, a file for the channel
	write := func(kind string, content py.Obj) {
		tm.take(py.Obj{{K: "type", V: kind}, {K: "sender", V: b.cfg.Admin}, {K: "room_id", V: room}, {K: "event_id", V: fmt.Sprintf("$own%d", len(c.calls))}, {K: "content", V: content}})
		if err := tm.sendOutbox(); err != nil {
			t.Fatal(err)
		}
	}
	text := func(body string, more ...py.KV) py.Obj {
		return append(py.Obj{{K: "msgtype", V: "m.text"}, {K: "body", V: body}}, more...)
	}
	answer := func(ev string) py.KV {
		return py.KV{K: "m.relates_to", V: py.Obj{{K: "m.in_reply_to", V: py.Obj{{K: "event_id", V: ev}}}}}
	}
	last := func() string { return c.calls[len(c.calls)-1] }
	const path = "/teams/T1/channels/19%3Ac%40thread.tacv2/messages"
	write("m.room.message", text("Ahoj"))
	if !strings.HasPrefix(last(), "POST "+path+" ") {
		t.Fatal(last())
	}
	write("m.room.message", text("Súhlas", answer(event("21"))))
	if !strings.HasPrefix(last(), "POST "+path+"/20/replies ") || strings.Contains(last(), "messageReference") {
		t.Fatal(last())
	}
	write("m.reaction", py.Obj{{K: "m.relates_to", V: py.Obj{{K: "rel_type", V: "m.annotation"}, {K: "event_id", V: event("21")}, {K: "key", V: "👍"}}}})
	if got := c.calls[len(c.calls)-1]; !strings.HasPrefix(got, "POST "+path+"/20/replies/21/setReaction ") {
		t.Fatal(got)
	}
	write("m.room.message", py.Obj{{K: "msgtype", V: "m.file"}, {K: "body", V: "plan.pdf"}, {K: "url", V: "mxc://weft.test/f"}, {K: "info", V: py.Obj{{K: "mimetype", V: "application/pdf"}}}})
	if joined := strings.Join(c.calls, "\n"); !strings.Contains(joined, "PUT /drives/D/items/F") || !strings.Contains(last(), "https://files.test/plan.pdf") || strings.Contains(joined, "/invite") {
		t.Fatal(joined)
	}
	// Weft's consent covers no change of a channel's message: it says so and asks Microsoft nothing
	n := len(c.calls)
	write("m.room.message", text("* Oprava", py.KV{K: "m.relates_to", V: py.Obj{{K: "rel_type", V: "m.replace"}, {K: "event_id", V: event("21")}}}))
	tm.receipt(py.Obj{{K: "type", V: "m.receipt"}, {K: "room_id", V: room}, {K: "content", V: py.Obj{{K: event("30"), V: py.Obj{{K: "m.read", V: py.Obj{{K: b.cfg.Admin, V: py.Obj{}}}}}}}}})
	if len(c.calls) != n || len(tm.receipts) != 0 {
		t.Fatalf("%v %v", c.calls[n:], tm.receipts)
	}

	// the chats' own rounds never take a channel for a chat
	var every int
	_ = tm.db.QueryRow("SELECT count(*) FROM chats WHERE kind NOT LIKE 'channel%'").Scan(&every)
	if every != 0 {
		t.Fatal("the channel counts as a chat")
	}

	// the archive gets what the room did not, by Graph's own pages of this channel only
	old, err := tm.history(map[string]string{"room": room})
	if err != nil || len(py.List(old.Get("messages"))) != 0 || old.Get("has_more") != true {
		t.Fatal(old, err)
	}
	old, err = tm.history(map[string]string{"room": room, "cursor": py.Or(old.Get("cursor"))})
	if err != nil || len(py.List(old.Get("messages"))) != 1 || !strings.Contains(string(py.Marshal(old)), `"id": "5"`) {
		t.Fatal(old, err)
	}
	if _, err := tm.history(map[string]string{"room": room, "cursor": b.cfg.Graph + "/teams/T2/channels/x/messages"}); err == nil {
		t.Fatal("another channel's page")
	}

	// off: Karchi leaves and it is read no more; on again is the same room
	if _, err := op(py.KV{K: "op", V: "off"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(listed(), `"on": true`) || !strings.Contains(strings.Join(c.other, "\n"), "POST rooms/"+room+"/leave") {
		t.Fatal(listed(), c.other)
	}
	had = len(c.events)
	c.posts = append([]map[string]any{written("40", eva, "Kým bol preč", 40, nil)}, c.posts...)
	again()
	if len(c.events) != had {
		t.Fatal("a channel turned off was read")
	}
	if back, err := op(on); err != nil || py.Or(back.Get("room")) != room {
		t.Fatal(back, err)
	}
	again()
	if event("40") == "" || !strings.Contains(strings.Join(c.other, "\n"), "POST rooms/"+room+"/invite") {
		t.Fatal(c.other)
	}

	if err := b.setFeatures(py.Obj{{K: "changes", V: py.Obj{{K: "channels", V: false}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := tm.channels(); err == nil || !strings.Contains(err.Error(), "vypnuté") {
		t.Fatal(err)
	}
	n = len(c.calls)
	write("m.room.message", text("Preč"))
	if len(c.calls) != n {
		t.Fatal("a message went into a channel turned off in Settings")
	}
}
