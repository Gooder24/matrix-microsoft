package bridge

import (
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// Channels of teams as rooms, only those Karchi turned on:
//
//	GET  …/channels   {"accounts": [{"login", "name", "teams": [{"id", "name", "channels": [{"id", "name", "on", "room"}]}]}]}
//	POST …/channels   {"op": "on" | "off", "login", "team", "channel"}, {"op": "look", "room"}: read it now (Weft
//	                  opened it)
//
// A room's chat is "channel:<team>/<channel>". A channel is posts with replies: a reply shows as an answer to its post,
// an answer to anything of a post goes under that post, and any other message is a new post. Weft's consent does not
// let it change or delete what was written there, nor say it was read. Graph sorts posts by their last activity, so a
// look reads the first page; a channel is looked at every CHANNEL_SECONDS and when it is opened.

const (
	channelMark   = "channel:"
	channelFirst  = 10 // posts (with their replies) a new room starts with
	channelPage   = 20
	channelPages  = 5
	channelLookAt = 20 // seconds between two looks Weft asks for
	inTeamsOnly   = "v kanáli sa to dá len v Teams"
)

// channelOf splits a room's chat into its team and channel.
func channelOf(chat string) (team, channel string, ok bool) {
	rest, ok := strings.CutPrefix(chat, channelMark)
	if !ok {
		return "", "", false
	}
	return strings.Cut(rest, "/")
}

func channelPath(team, channel string) string {
	return "/teams/" + q(team) + "/channels/" + q(channel)
}

// ofChannels: teams, their channels and the pictures in their messages need the channels' own token.
func (b *Bridge) ofChannels(url string) bool {
	url = strings.TrimPrefix(url, b.cfg.Graph)
	return strings.HasPrefix(url, "/teams/") || strings.HasPrefix(url, "/me/joinedTeams")
}

// channelGraph is Accounts.Graph with the channels' token; a token Microsoft no longer takes is renewed once.
func (t *Teams) channelGraph(account, method, url string, c call) (any, []byte, string, error) {
	if err := t.b.partOn("channels"); err != nil {
		return nil, nil, "", err
	}
	for try := 0; ; try++ {
		token, err := t.b.scoped("teams", account, "channels")
		if err != nil {
			return nil, nil, "", err
		}
		v, raw, kind, err := t.b.graphRaw(token, method, url, c.body, c.data, c.headers, c.timeout, c.raw)
		var ge *GraphError
		if errors.As(err, &ge) && ge.Status == 401 {
			refused := t.b.partRefused("teams", account, "channels", err)
			if try == 0 {
				continue
			}
			err = refused
		}
		return v, raw, kind, err
	}
}

// messageURL is a message in Graph: of a chat, or a channel's post or reply.
func (t *Teams) messageURL(room, chat, msg string) string {
	team, channel, ok := channelOf(chat)
	if !ok {
		return "/chats/" + q(chat) + "/messages/" + q(msg)
	}
	url := channelPath(team, channel) + "/messages/"
	if root := t.rootOf(room, msg); root != msg {
		return url + q(root) + "/replies/" + q(msg)
	}
	return url + q(msg)
}

// rootOf is the post a channel's message is under: itself when it is one.
func (t *Teams) rootOf(room, msg string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	root := msg
	_ = t.db.QueryRow("SELECT root FROM roots WHERE room = ? AND msg = ?", room, msg).Scan(&root)
	return root
}

func (t *Teams) noteRoot(room, msg, root string) error {
	if root == "" || root == msg {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_, err := t.db.Exec("INSERT OR IGNORE INTO roots VALUES (?, ?, ?)", room, msg, root)
	return err
}

// ---------------------------------------------------------------- which channels

func (t *Teams) channels() (py.Obj, error) {
	if err := t.b.partOn("channels"); err != nil {
		return nil, err
	}
	keys := t.b.accounts.Usable("teams")
	out := make([]any, len(keys))
	var wg sync.WaitGroup
	for i, key := range keys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			entry := py.Obj{{K: "login", V: key}, {K: "name", V: py.Or(t.b.accounts.Get("teams", key).Get("email"))}}
			teams, err := t.teamsOf(key)
			if err != nil {
				code, text := graphFailure(t.b.partRefused("teams", key, "channels", err))
				entry = append(entry, py.KV{K: "errcode", V: code}, py.KV{K: "error", V: text})
				teams = []any{}
			}
			out[i] = append(entry, py.KV{K: "teams", V: teams})
		}()
	}
	wg.Wait()
	return py.Obj{{K: "accounts", V: out}}, nil
}

func (t *Teams) teamsOf(account string) ([]any, error) {
	got, err := t.graph(account, "GET", "/me/joinedTeams?$select=id,displayName", call{timeout: 20})
	if err != nil {
		return nil, err
	}
	list := py.List(got.Get("value"))
	out := make([]any, len(list))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for i, team := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			id := py.Or(py.Get(team, "id"))
			entry := py.Obj{{K: "id", V: id}, {K: "name", V: py.Or(py.Get(team, "displayName"))}}
			found := []any{}
			v, err := t.graph(account, "GET", "/teams/"+q(id)+"/channels?$select=id,displayName", call{timeout: 20})
			if err != nil {
				_, text := graphFailure(err)
				entry = append(entry, py.KV{K: "error", V: text})
			}
			for _, c := range py.List(v.Get("value")) {
				channel := py.Or(py.Get(c, "id"))
				room, kind := t.channelRoom(account, id, channel)
				if kind != "channel" {
					room = ""
				}
				found = append(found, py.Obj{{K: "id", V: channel}, {K: "name", V: py.Or(py.Get(c, "displayName"))}, {K: "on", V: room != ""}, {K: "room", V: room}})
			}
			out[i] = append(entry, py.KV{K: "channels", V: found})
		}()
	}
	wg.Wait()
	return out, nil
}

func (t *Teams) channelRoom(account, team, channel string) (room, kind string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	_ = t.db.QueryRow("SELECT room, kind FROM chats WHERE account = ? AND chat = ?", account, channelMark+team+"/"+channel).Scan(&room, &kind)
	return
}

func (t *Teams) channelOp(body py.Obj) (py.Obj, error) {
	if err := t.b.partOn("channels"); err != nil {
		return nil, err
	}
	op := py.Or(body.Get("op"))
	if op == "look" {
		account, chat, _ := t.chatOfRoom(py.Or(body.Get("room")))
		if _, _, ok := channelOf(chat); !ok {
			return nil, apiErr(404, "M_NOT_FOUND", "To nie je kanál.")
		}
		t.lookMu.Lock()
		if k := account + "\n" + chat; time.Since(t.lookedAt[k]) > channelLookAt*time.Second {
			delete(t.lookedAt, k)
		}
		t.lookMu.Unlock()
		wake(t.wake)
		return py.Obj{}, nil
	}
	team, channel := py.Or(body.Get("team")), py.Or(body.Get("channel"))
	if team == "" || channel == "" || strings.Contains(team, "/") || op != "on" && op != "off" {
		return nil, invalid("Chýba kanál.")
	}
	account, err := t.loginFor(py.Or(body.Get("login")))
	if err != nil {
		return nil, err
	}
	t.roomsMu.Lock()
	defer t.roomsMu.Unlock()
	room, kind := t.channelRoom(account, team, channel)
	if op == "off" {
		if room != "" && kind == "channel" {
			if _, err := t.b.matrix("POST", "/rooms/"+q(room)+"/leave", py.Obj{}, t.b.cfg.Admin); err != nil && !isMatrix(err, "M_FORBIDDEN") {
				return nil, err
			}
			if err := t.setChannel(room, "channel-off"); err != nil {
				return nil, err
			}
		}
		return py.Obj{}, nil
	}
	switch {
	case room == "":
		if room, err = t.makeChannel(account, team, channel); err != nil {
			return nil, err
		}
	case kind != "channel":
		if _, err := t.b.matrix("POST", "/rooms/"+q(room)+"/invite", py.Obj{{K: "user_id", V: t.b.cfg.Admin}}, t.b.bot); err != nil && !isMatrix(err, "M_FORBIDDEN") {
			return nil, err
		}
		if err := t.join(room, t.b.cfg.Admin); err != nil {
			return nil, err
		}
		if err := t.setChannel(room, "channel"); err != nil {
			return nil, err
		}
	}
	t.lookMu.Lock()
	delete(t.lookedAt, account+"\n"+channelMark+team+"/"+channel)
	t.lookMu.Unlock()
	wake(t.wake)
	return py.Obj{{K: "room", V: room}}, nil
}

func (t *Teams) setChannel(room, kind string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if kind != "channel" { // Karchi left; the next time he is invited again
		if _, err := t.db.Exec("DELETE FROM members WHERE room = ? AND mxid = ?", room, t.b.cfg.Admin); err != nil {
			return err
		}
	}
	_, err := t.db.Exec("UPDATE chats SET kind = ? WHERE room = ?", kind, room)
	return err
}

// makeChannel makes a channel's room; its people come in as they write.
func (t *Teams) makeChannel(account, team, channel string) (string, error) {
	name := func(url string) (string, error) {
		got, err := t.graph(account, "GET", url+"?$select=id,displayName", call{timeout: 20})
		var ge *GraphError
		if errors.As(err, &ge) && (ge.Status == 403 || ge.Status == 404) {
			return "", apiErr(404, "M_NOT_FOUND", "Tento kanál tvoj účet nevidí.")
		}
		return py.Or(got.Get("displayName")), err
	}
	where, err := name("/teams/" + q(team))
	if err != nil {
		return "", err
	}
	what, err := name(channelPath(team, channel))
	if err != nil {
		return "", err
	}
	title, chat := "#"+what+" · "+where, channelMark+team+"/"+channel
	state := []any{py.Obj{{K: "type", V: "m.bridge"}, {K: "state_key", V: "teams://" + short(account+chat, 20)}, {K: "content", V: t.bridgeState(chat, title)}}}
	made, err := t.b.matrix("POST", "/createRoom", py.Obj{{K: "preset", V: "private_chat"}, {K: "invite", V: []any{t.b.cfg.Admin}}, {K: "is_direct", V: false},
		{K: "name", V: title}, {K: "initial_state", V: state}, {K: "creation_content", V: py.Obj{{K: "m.federate", V: false}}}}, t.b.bot)
	if err != nil {
		return "", err
	}
	room := py.Str(made.Get("room_id"))
	t.mu.Lock()
	_, err = t.db.Exec("INSERT INTO chats (account, chat, room, kind, name) VALUES (?, ?, ?, 'channel', ?)", account, chat, room, title)
	if err == nil {
		_, err = t.db.Exec("INSERT OR IGNORE INTO members VALUES (?, ?)", room, t.b.bot)
	}
	t.mu.Unlock()
	if err != nil {
		return "", err
	}
	return room, t.join(room, t.b.cfg.Admin)
}

// ---------------------------------------------------------------- reading them

type openChannel struct {
	account, chat, room string
	cursor              int64
}

// lookAtChannels reads the channels whose time has come, one after another; one that fails holds up no other.
func (t *Teams) lookAtChannels() error {
	if t.b.partOn("channels") != nil {
		return nil
	}
	usable := map[string]bool{}
	for _, u := range t.b.accounts.Usable("teams") {
		usable[u] = true
	}
	var due []openChannel
	t.mu.Lock()
	rows, err := t.db.Query("SELECT account, chat, room, cursor FROM chats WHERE kind = 'channel' ORDER BY room")
	if err == nil {
		for rows.Next() {
			var c openChannel
			var cursor string
			if rows.Scan(&c.account, &c.chat, &c.room, &cursor) == nil && usable[c.account] {
				c.cursor, _ = pyInt(cursor)
				due = append(due, c)
			}
		}
		rows.Close()
	}
	t.mu.Unlock()
	if err != nil {
		return err
	}
	for _, c := range due {
		k := c.account + "\n" + c.chat
		t.lookMu.Lock()
		at, looked := t.lookedAt[k]
		wait := looked && time.Since(at) < time.Duration(t.b.cfg.ChannelSeconds)*time.Second
		if !wait {
			t.lookedAt[k] = time.Now()
		}
		t.lookMu.Unlock()
		if wait {
			continue
		}
		if err := t.syncChannel(c); err != nil {
			var th *Throttled
			if errors.As(err, &th) { // Microsoft wants a rest: every channel waits its whole time again
				t.lookMu.Lock()
				for _, o := range due {
					t.lookedAt[o.account+"\n"+o.chat] = time.Now()
				}
				t.lookMu.Unlock()
				return nil
			}
			status, code := errAttrs(err)
			t.b.log("teams: channel", kindOf(err), status, code)
		}
	}
	return nil
}

// channelMessages are a page's posts and their replies, and when the page's quietest post last moved.
func channelMessages(page py.Obj) ([]py.Obj, int64) {
	var out []py.Obj
	quietest := int64(0)
	for _, p := range py.List(page.Get("value")) {
		post, ok := p.(py.Obj)
		if !ok {
			continue
		}
		moved := changedAt(post)
		out = append(out, post)
		for _, r := range py.List(post.Get("replies")) {
			if reply, ok := r.(py.Obj); ok {
				if !py.Truthy(reply.Get("replyToId")) {
					reply = reply.Set("replyToId", post.Get("id"))
				}
				out = append(out, reply)
				moved = max(moved, changedAt(reply))
			}
		}
		if quietest == 0 || moved < quietest {
			quietest = moved
		}
	}
	return out, quietest
}

func changedAt(m py.Obj) int64 {
	return max(isoMS(m.Get("lastModifiedDateTime")), isoMS(m.Get("createdDateTime")))
}

func (t *Teams) syncChannel(c openChannel) error {
	team, channel, _ := channelOf(c.chat)
	first := c.cursor == 0
	size, pages := channelPage, channelPages
	if first {
		size, pages = channelFirst, 1
	}
	url := channelPath(team, channel) + "/messages?$top=" + strconv.Itoa(size) + "&$expand=replies"
	var found []py.Obj
	for range pages {
		page, err := t.graph(c.account, "GET", url, call{})
		if err != nil {
			return err
		}
		messages, quietest := channelMessages(page)
		found = append(found, messages...)
		url = py.Or(page.Get("@odata.nextLink"))
		if url == "" || !strings.HasPrefix(url, t.b.cfg.Graph+"/") || quietest <= c.cursor {
			break
		}
	}
	sort.SliceStable(found, func(i, j int) bool {
		return isoMS(found[i].Get("createdDateTime")) < isoMS(found[j].Get("createdDateTime"))
	})
	settleBefore := int64(0) // what a room starts with is history; later everything is new
	if first {
		settleBefore = nowMS() + 60_000
	}
	settled, cursor := "", c.cursor
	posts := map[string]py.Obj{}
	for _, m := range found {
		if !py.Truthy(m.Get("replyToId")) {
			posts[py.Or(m.Get("id"))] = m
		}
	}
	for _, m := range found {
		if changedAt(m) <= c.cursor {
			continue
		}
		// An old post the room never had comes with the first new reply to it, as read.
		if root := posts[py.Or(m.Get("replyToId"))]; root != nil && !t.msgKnown(c.room, py.Str(root.Get("id"))) {
			if _, err := t.apply(c.account, c.room, root, nowMS()+60_000); err != nil {
				return err
			}
		}
		if err := t.noteRoot(c.room, py.Or(m.Get("id")), py.Or(m.Get("replyToId"))); err != nil {
			return err
		}
		ev, err := t.apply(c.account, c.room, m, settleBefore)
		if err != nil {
			return err
		}
		if ev != "" {
			settled = ev
		}
		cursor = max(cursor, changedAt(m))
	}
	if first && cursor == 0 { // an empty channel: its first post is news
		cursor = nowMS()
	}
	t.mu.Lock()
	_, err := t.db.Exec("UPDATE chats SET cursor = ? WHERE room = ?", strconv.FormatInt(cursor, 10), c.room)
	t.mu.Unlock()
	if err != nil || settled == "" {
		return err
	}
	_, err = t.b.matrix("POST", "/rooms/"+q(c.room)+"/receipt/m.read/"+q(settled), py.Obj{}, t.b.cfg.Admin)
	return err
}

// channelHistoryURL is one page of posts for the archive, which gets what the room did not.
func (t *Teams) channelHistoryURL(chat, cursor string) (string, error) {
	team, channel, _ := channelOf(chat)
	if cursor == "" {
		return channelPath(team, channel) + "/messages?$top=" + strconv.Itoa(channelPage) + "&$expand=replies", nil
	}
	path := urlPath(t.b.cfg.Graph) + "/teams/" + team + "/channels/" + channel + "/messages"
	if !strings.HasPrefix(cursor, t.b.cfg.Graph+"/") || py.Unquote(urlPath(cursor)) != path {
		return "", apiErr(400, "M_INVALID_PARAM", "cursor is not this channel's page")
	}
	return cursor, nil
}

// uploadToChannel puts a file into the channel's own folder, where everyone of the channel can open it.
func (t *Teams) uploadToChannel(account, chat, name string, data []byte) (py.Obj, error) {
	team, channel, _ := channelOf(chat)
	folder, err := t.graph(account, "GET", channelPath(team, channel)+"/filesFolder", call{timeout: 30})
	if err != nil {
		return nil, err
	}
	drive, id := py.Or(py.Get(folder.Get("parentReference"), "driveId")), py.Or(folder.Get("id"))
	if drive == "" || id == "" {
		return nil, apiErr(502, "SK.KARCHI.REFUSED", "kanál nemá priečinok na súbory")
	}
	return t.putFile(account, "/drives/"+q(drive)+"/items/"+q(id)+":/"+q(name), data)
}
