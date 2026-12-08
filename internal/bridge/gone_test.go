package bridge

import (
	"net/http"
	"sort"
	"testing"
)

// Mail in Deleted Items or Junk is gone for Weft's lists (every page of the folder); one that came back to the mailbox
// leaves mail_gone, one deleted for good stays; a folder read only in part takes nothing back.
func TestSweepGone(t *testing.T) {
	b, f := setup(t)
	b.accounts.Put("outlook", "o", creds("o", consumers, "r"), access{"x", now() + 3600})
	db, err := b.openArchive()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS messages (id TEXT PRIMARY KEY, chat TEXT NOT NULL, ts INTEGER NOT NULL, sender TEXT NOT NULL, me INTEGER NOT NULL, body TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	prefix := "outlook:" + short("o@school.test", 20) + ":"
	for _, id := range []string{"AAMk-a", "AAMk-b", "AAMk-c", "AAMk-kept"} {
		if _, err := db.Exec("INSERT INTO messages VALUES (?, 'c', 1796000000000, 's', 0, 'b')", prefix+short(id, 32)); err != nil {
			t.Fatal(err)
		}
	}
	deleted := [][]string{{"AAMk-a", "AAMk-other"}, {"AAMk-b"}} // two pages; AAMk-other was never archived
	junk := []string{"AAMk-c"}
	inbox := []string{"AAMk-kept"}
	cut := false // the second page of Deleted Items never comes
	page := func(ids []string) []any {
		out := []any{}
		for _, id := range ids {
			out = append(out, map[string]any{"id": id})
		}
		return out
	}
	f.set(func() {
		f.graph = func(w http.ResponseWriter, r *http.Request, path string, body []byte) {
			switch {
			case path == "/me/mailFolders/deleteditems/messages" && r.URL.Query().Get("skip") == "":
				next := b.cfg.Graph + "/me/mailFolders/deleteditems/messages?skip=1"
				if len(deleted) < 2 {
					reply(w, 200, map[string]any{"value": page(deleted[0])})
					return
				}
				reply(w, 200, map[string]any{"value": page(deleted[0]), "@odata.nextLink": next})
			case path == "/me/mailFolders/deleteditems/messages":
				if cut {
					reply(w, 400, map[string]any{"error": map[string]any{"code": "x"}})
					return
				}
				reply(w, 200, map[string]any{"value": page(deleted[1])})
			case path == "/me/mailFolders/junkemail/messages":
				reply(w, 200, map[string]any{"value": page(junk)})
			case path == "/me/messages": // findMail: every folder
				reply(w, 200, map[string]any{"value": page(append(append([]string{}, inbox...), junk...))})
			default:
				reply(w, 404, map[string]any{})
			}
		}
	})
	gone := func() []string {
		rows, err := db.Query("SELECT id FROM mail_gone")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id string
			_ = rows.Scan(&id)
			for _, x := range []string{"AAMk-a", "AAMk-b", "AAMk-c", "AAMk-kept"} {
				if id == prefix+short(x, 32) {
					id = x
				}
			}
			out = append(out, id)
		}
		sort.Strings(out)
		return out
	}
	st := &goneState{}
	c := creds("o", consumers, "r")
	if err := b.sweepGone("o", c, db, st); err != nil {
		t.Fatal(err)
	}
	if g := gone(); len(g) != 3 || g[0] != "AAMk-a" || g[1] != "AAMk-b" || g[2] != "AAMk-c" {
		t.Fatalf("after the first sweep %v", g)
	}
	// AAMk-a went back to the inbox, AAMk-b was deleted for good (Deleted Items emptied of it): only AAMk-a comes back.
	deleted = [][]string{{}}
	inbox = append(inbox, "AAMk-a")
	if err := b.sweepGone("o", c, db, st); err != nil {
		t.Fatal(err)
	}
	if g := gone(); len(g) != 2 || g[0] != "AAMk-b" || g[1] != "AAMk-c" {
		t.Fatalf("after the second sweep %v", g)
	}
	// A sweep that reads Deleted Items only in part (its second page fails) takes nothing back.
	deleted = [][]string{{"AAMk-a"}, {"AAMk-b"}}
	if err := b.sweepGone("o", c, db, st); err != nil {
		t.Fatal(err)
	}
	cut = true
	junk = nil
	if err := b.sweepGone("o", c, db, st); err == nil {
		t.Fatal("a failed page went unnoticed")
	}
	if g := gone(); len(g) != 3 {
		t.Fatalf("a partial sweep changed %v", g)
	}
}
