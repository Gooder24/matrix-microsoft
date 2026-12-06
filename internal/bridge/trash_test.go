package bridge

import (
	"database/sql"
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
