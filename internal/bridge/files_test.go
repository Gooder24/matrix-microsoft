package bridge

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// A new mail's files are written with where they are, a mail kept by the files' names only gets them by the backfill,
// each once; the archive reads a file by that address with its own token.
func TestMailFiles(t *testing.T) {
	b, f := setup(t)
	b.cfg.ArchiveTokenFile = filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(b.cfg.ArchiveTokenFile, []byte("arch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.accounts.Put("outlook", "o", creds("o", consumers, "r"), access{"x", now() + 3600})
	db, err := b.openArchive()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE chats (id TEXT PRIMARY KEY, network TEXT, title TEXT, room TEXT, source TEXT NOT NULL);" +
		"CREATE TABLE messages (id TEXT PRIMARY KEY, chat TEXT NOT NULL, ts INTEGER NOT NULL, sender TEXT NOT NULL, me INTEGER NOT NULL, body TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	prefix := "outlook:" + short("o@school.test", 20) + ":"
	old := prefix + short("AAMk-old", 32)
	if _, err := db.Exec("INSERT INTO messages VALUES (?, 'c', 1, 's', 0, 'x [Príloha: mapa 1.png]')", old); err != nil {
		t.Fatal(err)
	}
	asked := map[string]int{}
	f.set(func() {
		f.graph = func(w http.ResponseWriter, r *http.Request, path string, body []byte) {
			asked[path]++
			filter := r.URL.Query().Get("$filter")
			switch {
			case path == "/me/messages" && filter == "hasAttachments eq true" && r.URL.Query().Get("skip") == "":
				reply(w, 200, map[string]any{"value": []any{map[string]any{"id": "AAMk-new"}, map[string]any{"id": "AAMk-never-kept"}},
					"@odata.nextLink": b.cfg.Graph + "/me/messages?skip=1&$filter=hasAttachments%20eq%20true"})
			case path == "/me/messages" && filter == "hasAttachments eq true":
				reply(w, 200, map[string]any{"value": []any{map[string]any{"id": "AAMk-old"}}})
			case path == "/me/messages":
				reply(w, 200, map[string]any{"value": []any{map[string]any{"id": "AAMk-new", "conversationId": "k", "subject": "Plán", "hasAttachments": true,
					"receivedDateTime": "2026-12-20T10:00:00Z", "body": map[string]any{"contentType": "text", "content": "v prílohe"}}}})
			case strings.HasSuffix(path, "/attachments"):
				reply(w, 200, map[string]any{"value": []any{
					map[string]any{"@odata.type": "#microsoft.graph.fileAttachment", "id": "f/1=", "name": "mapa 1.png", "size": 12, "contentType": "image/png"},
					map[string]any{"@odata.type": "#microsoft.graph.fileAttachment", "id": "logo", "name": "logo.png", "size": 1, "contentType": "image/png", "isInline": true},
					map[string]any{"@odata.type": "#microsoft.graph.referenceAttachment", "id": "ref", "name": "zdielane.docx"},
					map[string]any{"@odata.type": "#microsoft.graph.fileAttachment", "id": "f2", "name": "plan.pdf", "size": 9, "contentType": "application/octet-stream"}}})
			case r.URL.EscapedPath() == "/v1.0/me/messages/AAMk-new/attachments/f%2F1%3D/$value", path == "/me/messages/AAMk-new/attachments/f%2F1%3D/$value":
				_, _ = w.Write([]byte("PNG bytes"))
			default:
				reply(w, 404, map[string]any{"error": map[string]any{"code": "ErrorItemNotFound"}})
			}
		}
	})
	c := b.accounts.Get("outlook", "o")
	if _, err := b.importBatch("o", c, db); err != nil {
		t.Fatal(err)
	}
	rows := func(id string) string {
		out := []string{}
		r, err := db.Query("SELECT position, kind, mime, bytes, original_uri FROM message_media WHERE message = ? AND path IS NULL ORDER BY position", id)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		for r.Next() {
			var pos, size int
			var kind, mime, uri string
			if err := r.Scan(&pos, &kind, &mime, &size, &uri); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprint(pos, " ", kind, " ", mime, " ", size, " ", uri))
		}
		return strings.Join(out, "\n")
	}
	want := func(id string) string {
		return "0 image image/png 12 outlook-attachment/o/" + id + "/f%2F1%3D/mapa%201.png\n1 file application/pdf 9 outlook-attachment/o/" + id + "/f2/plan.pdf"
	}
	fresh := prefix + short("AAMk-new", 32)
	if got := rows(fresh); got != want("AAMk-new") {
		t.Fatalf("a new mail's files:\n%s", got)
	}
	var body string
	_ = db.QueryRow("SELECT body FROM messages WHERE id = ?", fresh).Scan(&body)
	if !strings.HasSuffix(body, "\n[Príloha: mapa 1.png]\n[Príloha: zdielane.docx]\n[Príloha: plan.pdf]") {
		t.Fatalf("the text names the files: %q", body)
	}
	for i, wantMore := range []bool{true, false, false} {
		more, err := b.backfillFiles("o", c, db)
		if err != nil || more != wantMore {
			t.Fatalf("backfill step %d: %v %v", i, more, err)
		}
	}
	if got := rows(old); got != want("AAMk-old") {
		t.Fatalf("an old mail's files:\n%s", got)
	}
	if asked["/me/messages/AAMk-new/attachments"] != 1 || asked["/me/messages/AAMk-never-kept/attachments"] != 0 || asked["/me/messages"] != 3 {
		t.Fatalf("asked more than needed: %v", asked)
	}

	get := func(token, uri string) (int, string) {
		r := httptest.NewRequest("GET", "/attachment?uri="+py.Quote(uri), nil)
		r.RequestURI = "/attachment?uri=" + py.Quote(uri)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		b.handle(w, r)
		data, _ := io.ReadAll(w.Result().Body)
		return w.Code, string(data)
	}
	uri := strings.Fields(want("AAMk-new"))[4]
	if code, data := get("arch", uri); code != 200 || data != "PNG bytes" {
		t.Fatalf("the file: %d %q", code, data)
	}
	if code, _ := get("other", uri); code != 401 {
		t.Fatalf("without the archive's token: %d", code)
	}
	if code, _ := get("arch", strings.Replace(uri, "AAMk-new", "AAMk-gone", 1)); code != 404 {
		t.Fatalf("a mail that is gone: %d", code)
	}
	if code, _ := get("arch", "https://example.org/x"); code != 400 {
		t.Fatalf("another address: %d", code)
	}
}
