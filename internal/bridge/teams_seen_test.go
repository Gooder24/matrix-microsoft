package bridge

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// What Karchi read in Teams itself becomes his receipt, exactly up to that message, from the chat list alone.
func TestReadThere(t *testing.T) {
	b, f := setup(t)
	tm := b.teams
	const ms = int64(1_790_000_000_000)
	iso := func(at int64) string { return time.UnixMilli(at).UTC().Format("2006-01-02T15:04:05.000Z") }
	var mu sync.Mutex
	var receipts, asked []string
	read, down := "", false // Teams' viewpoint; the homeserver refuses
	f.set(func() {
		f.matrix = func(w http.ResponseWriter, r *http.Request, path string) {
			mu.Lock()
			defer mu.Unlock()
			if i := strings.Index(path, "/receipt/m.read/"); i >= 0 {
				if down {
					reply(w, 500, map[string]string{"errcode": "M_UNKNOWN"})
					return
				}
				ev, _ := url.PathUnescape(path[i+len("/receipt/m.read/"):])
				receipts = append(receipts, r.URL.Query().Get("user_id")+" "+ev)
			}
			reply(w, 200, map[string]any{"event_id": "$x"})
		}
		f.graph = func(w http.ResponseWriter, r *http.Request, path string, _ []byte) {
			mu.Lock()
			defer mu.Unlock()
			asked = append(asked, r.Method+" "+path)
			if path != "/me/chats" {
				reply(w, 200, map[string]any{"value": []any{}})
				return
			}
			chat := map[string]any{"id": "c1", "chatType": "oneOnOne", "lastMessagePreview": map[string]any{"createdDateTime": iso(ms + 3000)}}
			if read != "" {
				chat["viewpoint"] = map[string]any{"isHidden": false, "lastMessageReadDateTime": read}
			}
			reply(w, 200, map[string]any{"value": []any{chat, map[string]any{"id": "unknown", "viewpoint": map[string]any{"lastMessageReadDateTime": iso(ms)}}}})
		}
	})
	b.accounts.Put("teams", "k", creds("k", "t", "r"), access{"at", now() + 3600})
	for _, k := range []string{"since:", "polled:", "adopted:"} {
		if err := tm.kvSet(k+"k", fmt.Sprint(ms+10_000)); err != nil {
			t.Fatal(err)
		}
	}
	exec(t, tm, "INSERT INTO chats (account, chat, room, preview) VALUES ('k', 'c1', '!r', ?)", ms+3000)
	id := func(n int64) string { return fmt.Sprint(ms + n*1000) }
	exec(t, tm, "INSERT INTO messages (room, msg, event) VALUES ('!r', ?, '$1'), ('!r', ?, '$2'), ('!r', ?, '$3'), ('!r', 'odd', '$odd'), ('!other', ?, '$no')", id(1), id(2), id(3), id(2))
	exec(t, tm, "INSERT INTO parts VALUES ('$1', '!r', ?), ('$2', '!r', ?), ('$2file', '!r', ?), ('$3', '!r', ?)", id(1), id(2), id(2), id(3))
	note(t, tm, "!r", "$3", id(3), ms+3000, false)
	poll := func(what, viewpoint, want string) {
		t.Helper()
		mu.Lock()
		read, receipts, asked = viewpoint, nil, nil
		mu.Unlock()
		if err := tm.poll("k"); err != nil {
			t.Fatal(what, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if got := strings.Join(receipts, ","); got != want {
			t.Errorf("%s: receipts %q, want %q", what, got, want)
		}
		lists := 0
		for _, a := range asked {
			if a == "GET /me/chats" {
				lists++
			}
			if strings.HasPrefix(a, "POST") {
				t.Errorf("%s: told Teams something: %s", what, a)
			}
		}
		if lists != 1 {
			t.Errorf("%s: the chat list is asked once a poll: %v", what, asked)
		}
	}
	const me = "@karchi:weft.test "
	poll("no viewpoint", "", "")
	poll("never read", "0001-01-01T00:00:00Z", "")
	poll("read before anything bridged", iso(ms), "")
	poll("read up to the second", iso(ms+2000), me+"$2file")
	if m, _ := tm.kvGet("marked:!r"); m != "" {
		t.Errorf("a newer message is still unread in Teams: marked %q", m)
	}
	poll("the same again", iso(ms+2000), "")
	mu.Lock()
	down = true
	mu.Unlock()
	poll("the homeserver is down", iso(ms+3500), "")
	mu.Lock()
	down = false
	mu.Unlock()
	poll("…and tried again", iso(ms+3500), me+"$3")
	if m, _ := tm.kvGet("marked:!r"); m != "$3" {
		t.Errorf("Teams knows the chat is read: marked %q", m)
	}
	// That receipt comes back from the homeserver: it is not told to Teams.
	asked = nil
	tm.receipts["!r"] = []string{"$3"}
	if told, _, err := tm.markRead("!r", []string{"$3"}); told || err != nil || len(asked) != 0 {
		t.Errorf("the bridge's own receipt went to Teams: %v %v %v", told, err, asked)
	}
	// A message that came late (bridged after the read of it was seen) is read by the next poll.
	exec(t, tm, "INSERT INTO messages (room, msg, event) VALUES ('!r', ?, '$late')", fmt.Sprint(ms+3400))
	poll("a late message he had read", iso(ms+3500), me+"$late")
}
