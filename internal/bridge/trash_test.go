package bridge

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// A connector's mail goes to Deleted Items: the one of that second whose id has the archive's hash, nothing else.
func TestTrash(t *testing.T) {
	b, f := setup(t)
	b.accounts.Put("outlook", "o", creds("o", consumers, "r"), access{"x", now() + 3600})
	db, err := sql.Open("sqlite3", "file:"+b.cfg.ArchiveDB)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	prefix := "outlook:" + short("o@school.test", 20) + ":"
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS messages (id TEXT PRIMARY KEY, chat TEXT NOT NULL, ts INTEGER NOT NULL, sender TEXT NOT NULL, me INTEGER NOT NULL, body TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	ts := int64(1796000000000)
	for _, id := range []string{"AAMk-order", "AAMk-other"} {
		if _, err := db.Exec("INSERT INTO messages VALUES (?, 'c', ?, 's', 0, 'b')", prefix+short(id, 32), ts); err != nil {
			t.Fatal(err)
		}
	}
	var moves, filters []string
	f.set(func() {
		f.graph = func(w http.ResponseWriter, r *http.Request, path string, body []byte) {
			switch {
			case r.Method == "GET" && path == "/me/messages":
				filters = append(filters, r.URL.Query().Get("$filter"))
				reply(w, 200, map[string]any{"value": []any{map[string]any{"id": "AAMk-other"}, map[string]any{"id": "AAMk-order"}}})
			case r.Method == "POST" && strings.HasSuffix(path, "/move"):
				moves = append(moves, path+" "+string(body))
				reply(w, 201, map[string]any{"id": "moved"})
			default:
				reply(w, 404, map[string]any{})
			}
		}
	})
	out, err := b.trash(py.Obj{{K: "ids", V: []any{prefix + short("AAMk-order", 32), prefix + short("AAMk-gone", 32)}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(py.List(out.Get("trashed"))) != 1 || len(py.List(out.Get("missing"))) != 1 {
		t.Fatalf("answer %v", out)
	}
	if len(moves) != 1 || !strings.Contains(moves[0], "/me/messages/AAMk-order/move") || !strings.Contains(moves[0], `"deleteditems"`) {
		t.Fatalf("moves %v", moves)
	}
	if len(filters) != 1 || filters[0] != "receivedDateTime ge 2026-11-30T00:53:19.000Z and receivedDateTime le 2026-11-30T00:53:21.000Z" {
		t.Fatalf("filters %v", filters)
	}
	if _, err := b.trash(py.Obj{{K: "ids", V: []any{"outlook:x:1"}}}); err == nil {
		t.Fatal("a malformed id was taken")
	}
}

// How a mail's sender offers unsubscribing: read from Graph's headers of that one message, nothing moved or sent.
func TestUnsubscribeHeaders(t *testing.T) {
	b, f := setup(t)
	b.accounts.Put("outlook", "o", creds("o", consumers, "r"), access{"x", now() + 3600})
	db, err := sql.Open("sqlite3", "file:"+b.cfg.ArchiveDB)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	prefix := "outlook:" + short("o@school.test", 20) + ":"
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS messages (id TEXT PRIMARY KEY, chat TEXT NOT NULL, ts INTEGER NOT NULL, sender TEXT NOT NULL, me INTEGER NOT NULL, body TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO messages VALUES (?, 'c', 1796000000000, 's', 0, 'b')", prefix+short("AAMk-news", 32)); err != nil {
		t.Fatal(err)
	}
	var calls []string
	f.set(func() {
		f.graph = func(w http.ResponseWriter, r *http.Request, path string, body []byte) {
			calls = append(calls, r.Method+" "+path)
			switch {
			case r.Method == "GET" && path == "/me/messages":
				reply(w, 200, map[string]any{"value": []any{map[string]any{"id": "AAMk-news"}}})
			case r.Method == "GET" && path == "/me/messages/AAMk-news" && r.URL.Query().Get("$select") == "internetMessageHeaders":
				reply(w, 200, map[string]any{"internetMessageHeaders": []any{
					map[string]any{"name": "Subject", "value": "x"},
					map[string]any{"name": "List-Unsubscribe", "value": "<mailto:u@news.example?subject=stop>, <https://news.example/u?a=1>"},
					map[string]any{"name": "List-Unsubscribe-Post", "value": "List-Unsubscribe=One-Click"},
				}})
			default:
				reply(w, 404, map[string]any{})
			}
		}
	})
	out, err := b.unsubscribeHeaders(py.Obj{{K: "id", V: prefix + short("AAMk-news", 32)}})
	if err != nil {
		t.Fatal(err)
	}
	if py.Str(out.Get("login")) != "o" || py.Str(out.Get("unsubscribe")) != "<mailto:u@news.example?subject=stop>, <https://news.example/u?a=1>" || py.Str(out.Get("post")) != "List-Unsubscribe=One-Click" {
		t.Fatalf("answer %v", out)
	}
	for _, c := range calls {
		if !strings.HasPrefix(c, "GET ") {
			t.Fatalf("reading headers changed something: %v", calls)
		}
	}
	if _, err := b.unsubscribeHeaders(py.Obj{{K: "id", V: prefix + short("AAMk-gone", 32)}}); err == nil {
		t.Fatal("a mail the archive lacks answered")
	}
	if _, err := b.unsubscribeHeaders(py.Obj{{K: "id", V: "outlook:x:1"}}); err == nil {
		t.Fatal("a malformed id was taken")
	}
}

// A mail sent on: Graph's own forward of that one message, to the addresses asked for; what is gone or no address never
// reaches Graph, and an answer that never came says the mail may have gone.
func TestForward(t *testing.T) {
	b, f := setup(t)
	b.accounts.Put("outlook", "o", creds("o", consumers, "r"), access{"x", now() + 3600})
	db, err := sql.Open("sqlite3", "file:"+b.cfg.ArchiveDB)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	prefix := "outlook:" + short("o@school.test", 20) + ":"
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS messages (id TEXT PRIMARY KEY, chat TEXT NOT NULL, ts INTEGER NOT NULL, sender TEXT NOT NULL, me INTEGER NOT NULL, body TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO messages VALUES (?, 'c', 1796000000000, 's', 0, 'b')", prefix+short("AAMk-bill", 32)); err != nil {
		t.Fatal(err)
	}
	var posts []string
	mode := ""
	f.set(func() {
		f.graph = func(w http.ResponseWriter, r *http.Request, path string, body []byte) {
			switch {
			case r.Method == "GET" && path == "/me/messages":
				reply(w, 200, map[string]any{"value": []any{map[string]any{"id": "AAMk-bill"}}})
			case r.Method == "POST":
				posts = append(posts, path+" "+string(body))
				switch mode {
				case "refuse":
					reply(w, 403, map[string]any{"error": map[string]any{"code": "ErrorAccessDenied", "message": "no"}})
				case "cut":
					panic(http.ErrAbortHandler)
				default:
					w.WriteHeader(202)
				}
			default:
				reply(w, 404, map[string]any{})
			}
		}
	})
	id := prefix + short("AAMk-bill", 32)
	ask := func(id, to string) string {
		_, err := b.forward(py.Obj{{K: "id", V: id}, {K: "to", V: to}})
		var ae *ApiError
		if errors.As(err, &ae) {
			return ae.Errcode
		} else if err != nil {
			t.Fatal(err)
		}
		return ""
	}
	if got := ask(id, "Mama <mama@example.com>, otec@example.com"); got != "" {
		t.Fatal(got)
	}
	if len(posts) != 1 || !strings.HasPrefix(posts[0], "/me/messages/AAMk-bill/forward ") || !strings.Contains(posts[0], "mama@example.com") || !strings.Contains(posts[0], "otec@example.com") {
		t.Fatalf("posts %v", posts)
	}
	for _, bad := range [][2]string{{prefix + short("AAMk-gone", 32), "a@b.sk"}, {"outlook:x:1", "a@b.sk"}, {id, "mama"}, {id, ""}} {
		if ask(bad[0], bad[1]) == "" {
			t.Fatalf("%v was taken", bad)
		}
	}
	if len(posts) != 1 {
		t.Fatalf("a refused ask reached Graph: %v", posts)
	}
	mode = "refuse"
	if got := ask(id, "a@b.sk"); got != "SK.KARCHI.REFUSED" {
		t.Fatal(got)
	}
	mode = "cut"
	posts = nil
	if got := ask(id, "a@b.sk"); got != "SK.KARCHI.MAYBE_SENT" {
		t.Fatal(got)
	}
	if len(posts) != 1 {
		t.Fatalf("one mail was asked for %d times", len(posts))
	}
}
