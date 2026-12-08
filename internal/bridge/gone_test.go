package bridge

import (
	"fmt"
	"net/http"
	"sort"
	"testing"
)

// Mail in Deleted Items, Junk or Recoverable Items is gone for Weft's lists (every page of a folder); one that came
// back to the mailbox leaves mail_gone, also when the bridge restarted meanwhile and when more than one sweep's
// lookups left at once; one deleted for good stays and is looked up only once; a folder read only in part takes
// nothing back.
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
	many := []string{}
	for i := range goneLooks + 10 {
		many = append(many, fmt.Sprintf("AAMk-n%02d", i))
	}
	for _, id := range append([]string{"AAMk-a", "AAMk-b", "AAMk-c", "AAMk-d", "AAMk-kept"}, many...) {
		if _, err := db.Exec("INSERT INTO messages VALUES (?, 'c', 1796000000000, 's', 0, 'b')", prefix+short(id, 32)); err != nil {
			t.Fatal(err)
		}
	}
	deleted := [][]string{{"AAMk-a", "AAMk-other"}, {"AAMk-b"}} // two pages; AAMk-other was never archived
	junk := []string{"AAMk-c"}
	recoverable := []string{"AAMk-d"} // Shift+Delete
	inbox := []string{"AAMk-kept"}
	cut := false // the second page of Deleted Items fails
	finds := 0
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
				if len(deleted) < 2 {
					reply(w, 200, map[string]any{"value": page(deleted[0])})
					return
				}
				reply(w, 200, map[string]any{"value": page(deleted[0]), "@odata.nextLink": b.cfg.Graph + "/me/mailFolders/deleteditems/messages?skip=1"})
			case path == "/me/mailFolders/deleteditems/messages":
				if cut {
					reply(w, 400, map[string]any{"error": map[string]any{"code": "x"}})
					return
				}
				reply(w, 200, map[string]any{"value": page(deleted[1])})
			case path == "/me/mailFolders/junkemail/messages":
				reply(w, 200, map[string]any{"value": page(junk)})
			case path == "/me/mailFolders/recoverableitemsdeletions/messages":
				reply(w, 200, map[string]any{"value": page(recoverable)})
			case path == "/me/messages": // findMail: every folder of the mailbox (Recoverable Items is not one)
				finds++
				reply(w, 200, map[string]any{"value": page(append(append(append([]string{}, inbox...), junk...), deleted[0]...))})
			default:
				reply(w, 404, map[string]any{})
			}
		}
	})
	names := map[string]string{}
	for _, x := range append([]string{"AAMk-a", "AAMk-b", "AAMk-c", "AAMk-d", "AAMk-kept"}, many...) {
		names[prefix+short(x, 32)] = x
	}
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
			out = append(out, names[id])
		}
		sort.Strings(out)
		return out
	}
	c := creds("o", consumers, "r")
	sweep := func() {
		t.Helper()
		if err := b.sweepGone("o", c, db); err != nil {
			t.Fatal(err)
		}
	}
	sweep()
	if g := fmt.Sprint(gone()); g != "[AAMk-a AAMk-b AAMk-c AAMk-d]" || finds != 0 {
		t.Fatalf("after the first sweep %v, %d lookups", g, finds)
	}
	// Nothing is kept in memory (a restart forgets nothing): AAMk-a back in the inbox comes back, AAMk-b emptied from Deleted Items
	// and no longer anywhere stays gone and is looked up only this once.
	deleted = [][]string{{}}
	inbox = append(inbox, "AAMk-a")
	sweep()
	if g := fmt.Sprint(gone()); g != "[AAMk-b AAMk-c AAMk-d]" || finds != 2 {
		t.Fatalf("after the second sweep %v, %d lookups", g, finds)
	}
	sweep()
	if finds != 2 {
		t.Fatalf("a mail deleted for good was looked up again: %d", finds)
	}
	// More mails leave the folders at once than one sweep looks up: the rest come back in the next one.
	deleted = [][]string{many}
	sweep()
	deleted = [][]string{{}}
	inbox = append(inbox, many...)
	finds = 0
	sweep()
	if len(gone()) != 3+10 || finds != goneLooks {
		t.Fatalf("one sweep: %d gone, %d lookups", len(gone()), finds)
	}
	sweep()
	if g := fmt.Sprint(gone()); g != "[AAMk-b AAMk-c AAMk-d]" {
		t.Fatalf("the next sweep left %v", g)
	}
	// A sweep that cannot read Deleted Items whole changes nothing and takes nothing back.
	deleted = [][]string{{"AAMk-kept"}, {"AAMk-c"}}
	cut = true
	junk = nil
	if err := b.sweepGone("o", c, db); err == nil {
		t.Fatal("a failed page went unnoticed")
	}
	if g := fmt.Sprint(gone()); g != "[AAMk-b AAMk-c AAMk-d]" {
		t.Fatalf("a partial sweep changed %v", g)
	}
}
