package bridge

// Races and edges of logins, Outlook sending and Teams' „videné“, against one fake server for Microsoft's token
// endpoint, Graph and the homeserver (Weft's overenie/microsoft/races.py, which patched the Python bridge's functions).

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

type fake struct {
	mu     sync.Mutex
	token  func(w http.ResponseWriter, form url.Values) // Microsoft's token endpoint
	graph  func(w http.ResponseWriter, r *http.Request, path string, body []byte)
	matrix func(w http.ResponseWriter, r *http.Request, path string) // the homeserver's client API and media
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	token, graph, matrix := f.token, f.graph, f.matrix
	f.mu.Unlock()
	switch p := r.URL.EscapedPath(); {
	case strings.HasSuffix(p, "/oauth2/v2.0/token") && token != nil:
		form, _ := url.ParseQuery(string(body))
		token(w, form)
	case strings.HasPrefix(p, "/v1.0/") && graph != nil:
		graph(w, r, strings.TrimPrefix(p, "/v1.0"), body)
	case strings.HasPrefix(p, "/_matrix/") && matrix != nil:
		matrix(w, r, p)
	case strings.HasPrefix(p, "/upload/"): // an upload session's own address
		reply(w, 201, map[string]any{})
	default:
		reply(w, 404, map[string]string{"errcode": "M_NOT_FOUND", "error": p})
	}
}

func (f *fake) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func setup(t *testing.T) (*Bridge, *fake) {
	t.Helper()
	f := &fake{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	reg := filepath.Join(dir, "reg.yaml")
	if err := os.WriteFile(reg, []byte("as_token: a\nhs_token: h\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state")
	cfg := &Config{Homeserver: srv.URL, Admin: "@karchi:weft.test", ServerName: "weft.test", StateDir: state,
		ArchiveDB: filepath.Join(dir, "a.db"), Graph: srv.URL + "/v1.0", Login: srv.URL, Registration: reg, DoublePuppet: reg,
		ReadGap: 5, ReadPace: 1, PollSeconds: 20, MailSeconds: 30, CheckSeconds: 1800, RetrySeconds: 120, FirstDays: 14,
		AdoptRetry: 3600, HistoryGap: 0}
	b, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.teams.db.Close() })
	return b, f
}

func creds(oid, tid, refresh string) py.Obj {
	return py.Obj{{K: "email", V: oid + "@school.test"}, {K: "oid", V: oid}, {K: "tid", V: tid}, {K: "refresh_token", V: refresh}}
}

// ---------------------------------------------------------------- a refresh racing a new sign-in or a sign-out

func TestRefreshRaces(t *testing.T) {
	b, f := setup(t)
	a := b.accounts
	p := pk{"teams", "k"}
	login := func(refresh string) {
		a.Put("teams", "k", creds("k", "t", refresh), access{"at-old", 0}) // expired: the next Token refreshes
	}
	revoked := func(w http.ResponseWriter) { reply(w, 400, map[string]string{"error": "invalid_grant"}) }
	fresh := func(w http.ResponseWriter) {
		reply(w, 200, map[string]any{"access_token": "at-stale", "refresh_token": "rt-stale", "expires_in": 3600})
	}
	// racing: Token's refresh waits at Microsoft until during() happened, then gets answer.
	racing := func(during func(), answer func(http.ResponseWriter)) (string, error) {
		inside, goOn := make(chan struct{}), make(chan struct{})
		f.set(func() {
			f.token = func(w http.ResponseWriter, _ url.Values) {
				close(inside)
				<-goOn
				answer(w)
			}
		})
		type out struct {
			tok string
			err error
		}
		done := make(chan out)
		go func() {
			tok, err := a.Token("teams", "k", false)
			done <- out{tok, err}
		}()
		<-inside
		during()
		close(goOn)
		o := <-done
		return o.tok, o.err
	}
	code := func(err error) string {
		if ae, ok := err.(*ApiError); ok {
			return ae.Errcode
		}
		return fmt.Sprint(err)
	}

	login("rt-1")
	time.Sleep(2 * time.Millisecond) // a sign-in is told apart by its time
	tok, err := racing(func() { a.Put("teams", "k", creds("k", "t", "rt-2"), access{"at-new", now() + 3600}) }, fresh)
	if err != nil || tok != "at-new" || a.access[p].token != "at-new" || py.Str(a.Get("teams", "k").Get("refresh_token")) != "rt-2" {
		t.Errorf("a refresh that ends after a new sign-in keeps the new sign-in: %q %v %v", tok, err, a.Get("teams", "k"))
	}

	login("rt-3")
	time.Sleep(2 * time.Millisecond)
	_, err = racing(func() { a.Put("teams", "k", creds("k", "t", "rt-4"), access{"at-4", now() + 3600}) }, revoked)
	if code(err) != "SK.KARCHI.BAD_CREDENTIALS" || a.state[p].event != "CONNECTED" {
		t.Errorf("a refused refresh of a replaced sign-in leaves the new one connected: %v %v", err, a.state[p])
	}

	login("rt-5")
	_, err = racing(func() { a.Remove("teams", "k") }, fresh)
	if _, has := a.access[p]; code(err) != "SK.KARCHI.NO_LOGIN" || has || a.Get("teams", "k") != nil {
		t.Errorf("a refresh that ends after sign-out gives no token and stores nothing: %v", err)
	}

	login("rt-5b")
	_, err = racing(func() { a.Remove("teams", "k") }, revoked)
	if _, has := a.access[p]; code(err) != "SK.KARCHI.NO_LOGIN" || has {
		t.Errorf("a refused refresh that ends after sign-out says the login is gone: %v", err)
	}

	login("rt-6")
	_, _ = racing(func() {}, revoked)
	if a.state[p].event != "BAD_CREDENTIALS" {
		t.Errorf("a refused refresh of the current sign-in asks for a new one: %v", a.state[p])
	}
}

// A login keeps the app it was made with: its refresh goes to that app even when microsoft-client.json changed since.
func TestRefreshKeepsItsApp(t *testing.T) {
	b, f := setup(t)
	var asked []string
	f.set(func() {
		f.token = func(w http.ResponseWriter, form url.Values) {
			asked = append(asked, form.Get("client_id"))
			reply(w, 200, map[string]any{"access_token": "at-x", "expires_in": 3600})
		}
	})
	if err := os.WriteFile(filepath.Join(b.cfg.StateDir, "microsoft-client.json"), []byte(`{"client_id": "11111111-own"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := append(creds("c", "t", "rt"), py.KV{K: "client", V: "14d82eec-204b-4c2f-b7e8-296a70dab67e"})
	b.accounts.Put("teams", "c", c, access{"old", 0})
	if _, err := b.accounts.Token("teams", "c", false); err != nil || len(asked) != 1 || asked[0] != "14d82eec-204b-4c2f-b7e8-296a70dab67e" {
		t.Errorf("a refresh goes to the app the login was made with: %v %v", asked, err)
	}
	if err := os.Remove(filepath.Join(b.cfg.StateDir, "microsoft-client.json")); err != nil {
		t.Fatal(err)
	}
	if string(py.Marshal(b.msClient())) != string(py.Marshal(defaultClient())) {
		t.Errorf("no client file: Microsoft Graph Command Line Tools, got %s", py.Marshal(b.msClient()))
	}
}

// ---------------------------------------------------------------- Outlook: inline under 3 MiB, else upload sessions

func TestMailAttachmentSizes(t *testing.T) {
	b, f := setup(t)
	b.accounts.Put("outlook", "o", creds("o", consumers, "r"), access{"x", now() + 3600})
	var calls []string
	files := map[string]int{}
	f.set(func() {
		f.graph = func(w http.ResponseWriter, r *http.Request, path string, _ []byte) {
			calls = append(calls, r.Method+" "+path[strings.LastIndex(path, "/")+1:])
			reply(w, 200, map[string]any{"id": "d1", "uploadUrl": b.cfg.Graph[:len(b.cfg.Graph)-len("/v1.0")] + "/upload/s"})
		}
		f.matrix = func(w http.ResponseWriter, r *http.Request, path string) {
			n, ok := files[path[strings.LastIndex(path, "/")+1:]]
			if !ok {
				reply(w, 404, map[string]string{"errcode": "M_NOT_FOUND"})
				return
			}
			_, _ = w.Write([]byte(strings.Repeat("a", n)))
		}
	})
	mail := func(sizes ...int) []string {
		calls = nil
		clear(files)
		var list []any
		for i, n := range sizes {
			files[fmt.Sprint(i)] = n
			list = append(list, py.Obj{{K: "url", V: fmt.Sprintf("mxc://x/%d", i)}, {K: "name", V: fmt.Sprintf("%d.bin", i)}})
		}
		err := b.sendMail("o", py.Obj{{K: "to", V: "ema@outlook.test"}, {K: "text", V: "t"}, {K: "files", V: list}}, "tok")
		if err != nil {
			t.Errorf("sending %v: %v", sizes, err)
		}
		return calls
	}
	const mib = 1024 * 1024
	// the upload session itself is outside Graph (no token), so it is not among the calls
	for _, c := range []struct {
		name  string
		sizes []int
		want  string
	}{
		{"just under 3 MiB in all: one sendMail", []int{3*mib - 1}, "POST sendMail"},
		{"exactly 3 MiB: an upload session", []int{3 * mib}, "POST messages|POST createUploadSession|POST send"},
		{"3 MiB next to a small file: the big one in a session, the small one inline", []int{3 * mib, 10},
			"POST messages|POST createUploadSession|POST attachments|POST send"},
	} {
		if got := strings.Join(mail(c.sizes...), "|"); got != c.want {
			t.Errorf("%s: %s", c.name, got)
		}
	}
}

// ---------------------------------------------------------------- Teams: every quiet chat of each account

func TestPollGoesRoundEachAccount(t *testing.T) {
	b, f := setup(t)
	tm := b.teams
	var seen []string
	f.set(func() {
		f.graph = func(w http.ResponseWriter, r *http.Request, path string, _ []byte) {
			if strings.HasPrefix(path, "/chats/") {
				chat, _ := url.PathUnescape(strings.Split(path, "/")[2])
				seen = append(seen, chat)
			}
			reply(w, 200, map[string]any{"value": []any{}})
		}
	})
	for _, account := range []string{"A", "B"} {
		b.accounts.Put("teams", account, creds(account, "t", "r"), access{"at", now() + 3600})
		for _, k := range []string{"since:", "polled:", "adopted:"} {
			if err := tm.kvSet(k+account, "1"); err != nil {
				t.Fatal(err)
			}
		}
		for n := range 2 {
			if _, err := tm.db.Exec("INSERT INTO chats (account, chat, room, preview) VALUES (?, ?, ?, 1)", account, fmt.Sprintf("%s/q%d", account, n), fmt.Sprintf("!%s%d", account, n)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for range 4 {
		for _, account := range []string{"A", "B"} {
			if err := tm.poll(account); err != nil {
				t.Fatal(err)
			}
		}
	}
	got := map[string]bool{}
	for _, c := range seen {
		got[c] = true
	}
	if len(got) != 4 || !got["A/q0"] || !got["A/q1"] || !got["B/q0"] || !got["B/q1"] {
		t.Errorf("two accounts: every quiet chat of each is looked at again: %v", seen)
	}
}

// ---------------------------------------------------------------- teams.db of the first version

const firstSchema = `CREATE TABLE chats (account TEXT NOT NULL, chat TEXT NOT NULL, room TEXT NOT NULL UNIQUE, kind TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL DEFAULT '', cursor TEXT NOT NULL DEFAULT '', preview INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (account, chat));
    CREATE TABLE messages (account TEXT NOT NULL, msg TEXT NOT NULL, room TEXT NOT NULL, event TEXT NOT NULL, edited TEXT NOT NULL DEFAULT '',
        deleted INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (account, msg));
    CREATE INDEX messages_event ON messages (event);
    CREATE TABLE parts (event TEXT PRIMARY KEY, account TEXT NOT NULL, msg TEXT NOT NULL);
    CREATE TABLE reactions (account TEXT NOT NULL, msg TEXT NOT NULL, user TEXT NOT NULL, kind TEXT NOT NULL, event TEXT NOT NULL, PRIMARY KEY (account, msg, user, kind));
    INSERT INTO messages VALUES ('A', 'm1', '!r1', '$e1', '', 0);
    INSERT INTO parts VALUES ('$e1', 'A', 'm1'); INSERT INTO parts VALUES ('$e1f', 'A', 'm1');
    INSERT INTO reactions VALUES ('A', 'm1', 'u', '👍', '$re');`

const wantCarried = `[[["!r1","m1","$e1"]],[["$e1","!r1","m1"],["$e1f","!r1","m1"]],[["!r1","m1","👍"]],[]]`

func firstDB(t *testing.T, then string) string {
	dir := t.TempDir()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "teams.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, st := range strings.Split(firstSchema+then, ";") {
		if strings.TrimSpace(st) != "" {
			if _, err := db.Exec(st); err != nil {
				t.Fatal(st, err)
			}
		}
	}
	return dir
}

func rows(t *testing.T, db *sql.DB, q string) [][]string {
	r, err := db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cols, _ := r.Columns()
	out := [][]string{}
	for r.Next() {
		vals := make([]string, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := r.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		out = append(out, vals)
	}
	return out
}

func carried(t *testing.T, db *sql.DB) string {
	parts := rows(t, db, "SELECT event, room, msg FROM parts")
	sort.Slice(parts, func(i, j int) bool { return parts[i][0] < parts[j][0] })
	all := [][][]string{rows(t, db, "SELECT room, msg, event FROM messages"), parts,
		rows(t, db, "SELECT room, msg, kind FROM reactions"), rows(t, db, "SELECT name FROM sqlite_master WHERE name LIKE 'old_%'")}
	raw, _ := json.Marshal(all)
	return string(raw)
}

func TestFirstTeamsDB(t *testing.T) {
	db, err := chatDB(firstDB(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if got := carried(t, db); got != wantCarried {
		t.Errorf("an old teams.db keeps its messages, parts and reactions per room: %s", got)
	}
	db.Close()

	dir := firstDB(t, "")
	schema := teamsSchema
	teamsSchema = schema + ";CREATE TABLE messages_broken (x" // fails halfway through the migration
	_, err = chatDB(dir)
	teamsSchema = schema
	raw, _ := sql.Open("sqlite3", filepath.Join(dir, "teams.db"))
	cols := rows(t, raw, "SELECT name FROM pragma_table_info('messages') WHERE name = 'account'")
	old := rows(t, raw, "SELECT name FROM sqlite_master WHERE name LIKE 'old_%'")
	raw.Close()
	db, err2 := chatDB(dir)
	if err2 != nil {
		t.Fatal(err2)
	}
	if got := carried(t, db); err == nil || len(cols) != 1 || len(old) != 0 || got != wantCarried {
		t.Errorf("a migration that stops halfway leaves the old teams.db as it was, and the next start carries it over: %v %v %v %s", err, cols, old, got)
	}
	db.Close()

	db, err = chatDB(firstDB(t, ";ALTER TABLE messages RENAME TO old_messages; DROP INDEX IF EXISTS messages_event"))
	if err != nil {
		t.Fatal("a teams.db the previous version left half renamed starts:", err)
	}
	if got := carried(t, db); got != wantCarried {
		t.Errorf("…and is carried over: %s", got)
	}
	db.Close()
}

// ---------------------------------------------------------------- Teams „videné“

// readWorld fakes the homeserver's events (their times) and Graph's newest messages of a chat and its mark.
type readWorld struct {
	mu        sync.Mutex
	ts        map[string]int64 // event -> origin_server_ts; missing: Matrix says 404
	recent    []any            // Teams' newest messages
	posts     []string         // marks Graph got (their JSON)
	throw     int              // that many Graph POSTs answer 429 first
	auth      []string         // the access token of each Graph request
	onGet     func()           // runs inside Graph's GET (a message arriving meanwhile)
	onEventTS func(event string)
	brokenTS  bool // the homeserver answers no JSON
}

func other(id string) py.Obj {
	return py.Obj{{K: "id", V: id}, {K: "messageType", V: "message"}, {K: "from", V: py.Obj{{K: "user", V: py.Obj{{K: "id", V: "ema"}}}}}}
}

func own(id string) py.Obj {
	return py.Obj{{K: "id", V: id}, {K: "messageType", V: "message"}, {K: "from", V: py.Obj{{K: "user", V: py.Obj{{K: "id", V: "K"}}}}}}
}

func (rw *readWorld) install(f *fake) {
	f.set(func() {
		f.matrix = func(w http.ResponseWriter, r *http.Request, path string) {
			if !strings.Contains(path, "/event/") {
				reply(w, 200, map[string]string{"event_id": "$fail"})
				return
			}
			ev, _ := url.PathUnescape(path[strings.LastIndex(path, "/")+1:])
			rw.mu.Lock()
			hook, broken := rw.onEventTS, rw.brokenTS
			rw.mu.Unlock()
			if hook != nil {
				hook(ev)
			}
			if broken {
				_, _ = w.Write([]byte("not json"))
				return
			}
			rw.mu.Lock()
			ts, ok := rw.ts[ev]
			rw.mu.Unlock()
			if !ok {
				reply(w, 404, map[string]string{"errcode": "M_NOT_FOUND"})
				return
			}
			reply(w, 200, map[string]any{"origin_server_ts": ts})
		}
		f.graph = func(w http.ResponseWriter, r *http.Request, path string, body []byte) {
			rw.mu.Lock()
			rw.auth = append(rw.auth, r.Header.Get("Authorization"))
			onGet := rw.onGet
			rw.mu.Unlock()
			if r.Method == "GET" {
				if onGet != nil {
					onGet()
				}
				rw.mu.Lock()
				defer rw.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(py.Marshal(py.Obj{{K: "value", V: rw.recent}}))
				return
			}
			rw.mu.Lock()
			defer rw.mu.Unlock()
			if rw.throw > 0 {
				rw.throw--
				w.Header().Set("Retry-After", "30")
				reply(w, 429, map[string]any{"error": map[string]string{"code": "TooManyRequests"}})
				return
			}
			rw.posts = append(rw.posts, string(body))
			reply(w, 200, map[string]any{})
		}
	})
}

func (rw *readWorld) nPosts() int {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	return len(rw.posts)
}

func note(t *testing.T, tm *Teams, room, event, msg string, ts int64, insert bool) {
	t.Helper()
	tm.mu.Lock()
	defer tm.mu.Unlock()
	tx, err := tm.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if insert {
		if _, err := tx.Exec("INSERT INTO messages (room, msg, event) VALUES (?, ?, ?)", room, msg, event); err != nil {
			t.Fatal(err)
		}
	}
	if err := tm.noteIncoming(tx, room, event, msg, ts, false); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func exec(t *testing.T, tm *Teams, q string, args ...any) {
	t.Helper()
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if _, err := tm.db.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

func receiptOf(event string, ts int64) py.Obj {
	return py.Obj{{K: "type", V: "m.receipt"}, {K: "room_id", V: ""}, {K: "content", V: py.Obj{{K: event,
		V: py.Obj{{K: "m.read", V: py.Obj{{K: "@karchi:weft.test", V: py.Obj{{K: "ts", V: ts}}}}}}}}}}
}

func TestSeen(t *testing.T) {
	b, f := setup(t)
	tm := b.teams
	rw := &readWorld{ts: map[string]int64{"$o": 100, "$n": 100, "$own": 200, "$later": 300}}
	rw.install(f)
	b.accounts.Put("teams", "k", creds("k", "t", "rt"), access{"at", now() + 3600})
	const room = "!seen"
	exec(t, tm, "INSERT INTO chats (account, chat, room) VALUES ('k', 'c1', ?)", room)
	exec(t, tm, "INSERT INTO messages (room, msg, event) VALUES (?, 'm1', '$o'), (?, 'm2', '$n'), (?, 'm3', '$own')", room, room, room)
	rw.recent = []any{other("m2"), other("m1")}
	note(t, tm, room, "$o", "m1", 100, false)
	note(t, tm, room, "$n", "m2", 100, false)
	mark := func(room string, targets ...string) (bool, string) {
		t.Helper()
		asked, best, err := tm.markRead(room, targets)
		if err != nil {
			t.Fatal(err)
		}
		return asked, best
	}
	if asked, _ := mark(room, "$o"); asked || rw.nPosts() != 0 {
		t.Error("a receipt on an older message at the same millisecond marks nothing")
	}
	if asked, _ := mark(room, "$n"); !asked || rw.nPosts() != 1 || rw.posts[0] != `{"user": {"id": "k", "tenantId": "t"}}` {
		t.Errorf("one on the newest message marks the chat as Karchi of his tenant: %v", rw.posts)
	}
	rw.ts["$later"] = 300
	note(t, tm, room, "$later", "m4", 300, true)
	rw.recent = []any{own("m3"), other("m9"), other("m4")}
	if asked, best := mark(room, "$later"); !asked || best != "$later" || rw.nPosts() != 1 {
		t.Error("Karchi's own reply at the top hides nothing: an unbrought message of someone else under it keeps the chat unread")
	}
	rw.recent = []any{own("m3"), py.Obj{{K: "id", V: "sys"}, {K: "messageType", V: "systemEventMessage"}}, other("m4")}
	receipt := func(event string, ts int64) {
		r := receiptOf(event, ts)
		r[1].V = room
		tm.receipt(r)
	}
	receipt("$later", 1)
	receipt("$o", 2)
	if got := tm.receipts[room]; len(got) < 2 || got[len(got)-2] != "$later" || got[len(got)-1] != "$o" {
		t.Errorf("an older receipt from another device keeps the newer one: %v", got)
	}
	rw.throw = 1
	clear(tm.dirty)
	tm.readOne(room)
	if !tm.dirty[room] || time.Until(tm.readAt[room]) < 25*time.Second || rw.nPosts() != 1 {
		t.Errorf("Microsoft's 429 keeps the receipt and waits its Retry-After: %v %v", tm.dirty, tm.readAt[room])
	}
	tm.readAt[room] = time.Time{}
	tm.readOne(room)
	if rw.nPosts() != 2 {
		t.Error("…then marks the chat (an own reply and a system message above it are fine)")
	}
	clear(tm.dirty)
	tm.receipts[room] = []string{"$x"}
	rw.ts["$x"] = 400
	note(t, tm, room, "$x", "m5", 400, false)
	tm.wantRead(room) // post() does this after its transaction
	if !tm.dirty[room] {
		t.Error("a receipt that came before the bridge noted its message is looked at again")
	}
	exec(t, tm, "INSERT INTO messages (room, msg, event) VALUES (?, 'm5', '$x')", room)
	var mine []any
	for n := range 50 {
		mine = append(mine, py.Obj{{K: "id", V: fmt.Sprintf("o%d", n)}, {K: "messageType", V: "message"}, {K: "from", V: py.Obj{{K: "user", V: py.Obj{{K: "id", V: "k"}}}}}})
	}
	rw.recent = mine
	n := rw.nPosts()
	if asked, best := mark(room, "$x"); !asked || best != "$x" || rw.nPosts() != n {
		t.Error("only Karchi's own messages in Teams' newest: nothing marked")
	}
	clear(tm.dirty)
	delete(tm.readAt, room)
	tm.receipts[room] = []string{"$x"}
	tm.readOne(room)
	if !tm.readAt[room].After(time.Now()) {
		t.Error("…and the chat waits READ_GAP before Graph is asked again")
	}
	rw.recent = []any{other("m5"), other("m4")}
	if asked, _ := mark(room, "$gone", "$x"); !asked || rw.nPosts() != n+1 {
		t.Error("a receipt on an event Matrix no longer has does not stop a good one")
	}

	// a message of someone else brought while Graph answers the check: the receipt does not reach it
	rw.onGet = func() {
		rw.mu.Lock()
		rw.ts["$z"] = 600
		rw.mu.Unlock()
		note(t, tm, room, "$z", "m7", 600, true)
		rw.mu.Lock()
		rw.recent = []any{other("m7"), other("m6b")}
		rw.mu.Unlock()
	}
	note(t, tm, room, "$w", "m6b", 550, true)
	rw.ts["$w"] = 550
	if asked, best := mark(room, "$w"); !asked || best != "$w" || rw.nPosts() != n+1 {
		t.Error("a message brought while Graph checks the chat keeps it unread")
	}
	rw.onGet = nil
	clear(tm.dirty)
	tm.receipts[room] = []string{"$z"}
	note(t, tm, room, "$old", "m0", 1, false)
	tm.wantRead(room)
	if !tm.dirty[room] {
		t.Error("bringing an older message late looks at the waiting receipt again")
	}
	tm.receipts[room] = []string{"$z"}
	for k := range 6 {
		ev := fmt.Sprintf("$o%d", k)
		tm.receipts[room] = append(tm.receipts[room], ev)
		rw.ts[ev] = int64(10 + k)
	}
	delete(tm.readAt, room)
	rw.recent = []any{other("m7")}
	tm.readOne(room)
	if rw.nPosts() != n+2 || strings.Join(tm.receipts[room], ",") != "$z" {
		t.Errorf("six older receipts after the good one: still marked, and only the furthest kept: %v", tm.receipts[room])
	}

	// a newer message of someone else noted while the check asks Matrix for a time (at any of its looks)
	for _, k := range []int{2, 3} {
		r := fmt.Sprintf("!race%d", k)
		p1, p2 := fmt.Sprintf("$p1%d", k), fmt.Sprintf("$p2%d", k)
		exec(t, tm, "INSERT INTO chats (account, chat, room) VALUES ('k', ?, ?)", fmt.Sprintf("c%d", k), r)
		rw.ts[p1] = 1000
		note(t, tm, r, p1, "p1", 1000, true)
		looks := 0
		rw.onEventTS = func(ev string) {
			if ev != p1 {
				return
			}
			looks++
			rw.mu.Lock()
			_, came := rw.ts[p2]
			rw.mu.Unlock()
			if looks == k && !came {
				rw.mu.Lock()
				rw.ts[p2] = 2000
				rw.mu.Unlock()
				note(t, tm, r, p2, "p2", 2000, true)
			}
		}
		rw.recent = []any{other("p1")} // Teams answered before p2 came
		before := rw.nPosts()
		_, _, _ = tm.markRead(r, []string{p1})
		marked, _ := tm.kvGet("marked:" + r)
		if marked == p2 || (rw.nPosts() > before && marked != p1) {
			t.Errorf("look %d: a message noted while Matrix answers is never marked with an older receipt (%q)", k, marked)
		}
	}
	rw.onEventTS = nil

	// a receipt on a message's text, its file after it at the same ms: the file was not reached
	const parts = "!parts"
	exec(t, tm, "INSERT INTO chats (account, chat, room) VALUES ('k', 'cp', ?)", parts)
	exec(t, tm, "INSERT INTO messages (room, msg, event) VALUES (?, 'q1', '$text')", parts)
	exec(t, tm, "INSERT INTO parts VALUES ('$text', ?, 'q1'), ('$file', ?, 'q1')", parts, parts)
	note(t, tm, parts, "$file", "q1", 3000, false)
	rw.ts["$text"], rw.ts["$file"] = 3000, 3000
	rw.recent = []any{other("q1")}
	before := rw.nPosts()
	if asked, _ := mark(parts, "$text"); asked || rw.nPosts() != before {
		t.Error("a receipt on a message's text marks nothing while its file comes after")
	}

	// the look and the mark go with one access token: no sign-in renewal between them
	tokens := 0
	f.set(func() {
		f.token = func(w http.ResponseWriter, _ url.Values) {
			tokens++
			reply(w, 200, map[string]any{"access_token": fmt.Sprintf("at-%d", tokens), "expires_in": 30}) // never a minute left
		}
	})
	b.accounts.mu.Lock()
	b.accounts.access[pk{"teams", "k"}] = access{"old", 0}
	b.accounts.mu.Unlock()
	rw.auth = nil
	mark(parts, "$file")
	if len(rw.auth) != 2 || rw.auth[0] != rw.auth[1] || rw.auth[0] == "" {
		t.Errorf("the look and the mark use the same access token: %v", rw.auth)
	}

	// the message and its note are one transaction: one rolled back leaves no note behind
	tm.mu.Lock()
	tx, err := tm.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO messages (room, msg, event) VALUES (?, 'q2', '$q2')", parts); err != nil {
		t.Fatal(err)
	}
	if err := tm.noteIncoming(tx, parts, "$q2", "q2", 4000, false); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback()
	tm.mu.Unlock()
	if v, _ := tm.kvGet("incoming:" + parts); strings.Contains(v, "$q2") || tm.msgKnown(parts, "q2") {
		t.Errorf("a message whose write fails leaves no note of it behind: %s", v)
	}

	// a note that fails inside post(): the message's rows go too
	exec(t, tm, "ALTER TABLE kv RENAME TO kv_away")
	msg := py.Obj{{K: "id", V: "q3"}, {K: "createdDateTime", V: "2026-11-18T10:00:00Z"}, {K: "body", V: py.Obj{{K: "contentType", V: "text"}, {K: "content", V: "x"}}},
		{K: "from", V: py.Obj{{K: "user", V: py.Obj{{K: "id", V: "ema"}, {K: "displayName", V: "Ema"}}}}}}
	_, err = tm.post("k", parts, msg, false)
	exec(t, tm, "ALTER TABLE kv_away RENAME TO kv")
	_ = tm.kvSet("unrelated", "1") // any later write commits
	if err == nil || tm.msgKnown(parts, "q3") {
		t.Errorf("a note that fails in post() takes the message's rows back with it: %v", err)
	}

	// Karchi replies from Weft before the poll brings a message written in Teams just before
	const reply = "!reply"
	exec(t, tm, "INSERT INTO chats (account, chat, room) VALUES ('k', 'cr', ?)", reply)
	exec(t, tm, "INSERT INTO messages (room, msg, event) VALUES (?, 's1', '$S'), (?, 'm1', '$M')", reply, reply)
	rw.ts["$S"], rw.ts["$M"] = 5000, 4000
	give := func(ts int64) {
		r := receiptOf("$S", ts)
		r[1].V = reply
		tm.receipt(r)
	}
	give(time.Now().UnixMilli())
	time.Sleep(10 * time.Millisecond) // the clock moves between the receipt and the note
	note(t, tm, reply, "$M", "m1", 4000, false)
	rw.recent = []any{py.Obj{{K: "id", V: "s1"}, {K: "messageType", V: "message"}, {K: "from", V: py.Obj{{K: "user", V: py.Obj{{K: "id", V: "k"}}}}}}, other("m1")}
	before = rw.nPosts()
	if asked, _ := mark(reply, "$S"); asked || rw.nPosts() != before {
		t.Error("a receipt on Karchi's reply given before the message under it arrived marks nothing")
	}
	delete(tm.receiptAt, "$S")
	give(1000)
	if asked, _ := mark(reply, "$S"); asked || rw.nPosts() != before {
		t.Error("a receipt given before the message but delivered after it (a late transaction) marks nothing")
	}
	delete(tm.receiptAt, "$S")
	give(time.Now().UnixMilli() + 1)
	if asked, _ := mark(reply, "$S"); !asked || rw.nPosts() != before+1 {
		t.Error("…one given after it arrived marks the chat")
	}

	// an error that is no refusal leaves the chat free for the next receipt
	rw.brokenTS = true
	tm.busy[room] = true
	tm.receipts[room] = []string{"$x"}
	tm.readOne(room)
	if tm.busy[room] {
		t.Error("an unexpected error leaves the chat free")
	}
	rw.brokenTS = false
}

// Two chats with something to tell: their checks start READ_PACE apart (Graph's limits are per user and tenant).
func TestReadPace(t *testing.T) {
	b, f := setup(t)
	b.cfg.ReadPace = 0.3
	tm := b.teams
	b.accounts.Put("teams", "k", creds("k", "t", "rt"), access{"at", now() + 3600})
	var mu sync.Mutex
	starts := map[string]time.Time{}
	f.set(func() {
		f.matrix = func(w http.ResponseWriter, r *http.Request, path string) {
			room, _ := url.PathUnescape(strings.Split(path, "/")[5])
			mu.Lock()
			if _, ok := starts[room]; !ok {
				starts[room] = time.Now()
			}
			mu.Unlock()
			reply(w, 404, map[string]string{"errcode": "M_NOT_FOUND"})
		}
	})
	for _, r := range []string{"!race2", "!race3"} {
		exec(t, tm, "INSERT INTO chats (account, chat, room) VALUES ('k', ?, ?)", r[1:], r)
	}
	go tm.readLoop()
	tm.readMu.Lock()
	tm.dirty["!race2"], tm.dirty["!race3"] = true, true
	tm.receipts["!race2"], tm.receipts["!race3"] = []string{"$a"}, []string{"$b"}
	tm.readMu.Unlock()
	wake(tm.readKick)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(starts)
		mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	a, c := starts["!race2"], starts["!race3"]
	if len(starts) != 2 || c.Sub(a).Abs() < 290*time.Millisecond {
		t.Errorf("two chats' checks start READ_PACE apart: %v", starts)
	}
}
