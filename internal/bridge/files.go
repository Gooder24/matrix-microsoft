package bridge

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// A mail's files: the archive keeps where each is, not the file itself. Weft asks for one when Karchi opens it
// (GET /attachment, the archive's bridge token) and the archive keeps it then. Mail imported before this has only the
// files' names in its text: backfillFiles goes through it once.

const (
	filesPage   = 25                   // mails of one step of the backfill, each one request
	fileScheme  = "outlook-attachment" // a file's address in the archive: scheme/login/mail id/file id/name, each escaped
	filesSelect = "id,name,size,contentType,isInline"
)

type mailFile struct {
	id, name, mime string
	size           int64
}

func (f mailFile) kind() string {
	for _, k := range []string{"image", "video", "audio"} {
		if strings.HasPrefix(f.mime, k+"/") {
			return k
		}
	}
	return "file"
}

// mailFiles lists a mail's files: every name its text says, and those Outlook can give (not a link to a cloud file).
func (b *Bridge) mailFiles(key, id string) (names []string, files []mailFile, err error) {
	found, err := b.accounts.GraphObj("outlook", key, "GET", "/me/messages/"+q(id)+"/attachments?$select="+filesSelect, call{headers: immutable})
	if err != nil {
		return nil, nil, err
	}
	for _, a := range py.List(found.Get("value")) {
		a := py.Dict(a)
		if !py.Truthy(a.Get("name")) || py.Truthy(a.Get("isInline")) {
			continue
		}
		name := py.Str(a.Get("name"))
		names = append(names, name)
		kind := py.Or(a.Get("@odata.type"))
		if !py.Truthy(a.Get("id")) || strings.HasSuffix(kind, "referenceAttachment") {
			continue
		}
		mime := py.Lower(py.Strip(strings.Split(py.Or(a.Get("contentType")), ";")[0]))
		if strings.HasSuffix(kind, "itemAttachment") { // a mail or a meeting inside the mail comes as its source
			name, mime = name+".eml", "message/rfc822"
		} else if mime == "" || mime == "application/octet-stream" {
			if mime = py.GuessType(name); mime == "" {
				mime = "application/octet-stream"
			}
		}
		size, _ := a.Get("size").(int64)
		files = append(files, mailFile{py.Str(a.Get("id")), name, mime, size})
	}
	return names, files, nil
}

// keepFiles writes where a kept mail's files are.
func keepFiles(tx *sql.Tx, key, graphID, message string, files []mailFile) error {
	for i, f := range files {
		uri := strings.Join([]string{fileScheme, py.Quote(key), py.Quote(graphID), py.Quote(f.id), py.Quote(f.name)}, "/")
		if _, err := tx.Exec("INSERT OR IGNORE INTO message_media (message, position, kind, mime, bytes, original_uri) VALUES (?,?,?,?,?,?)",
			message, i, f.kind(), f.mime, f.size, uri); err != nil {
			return err
		}
	}
	return nil
}

// backfillFiles writes where the files of mail imported by names only are, a page of mails a pass, newest first; true
// while some remain. Mail that is no longer in the mailbox keeps the names alone.
func (b *Bridge) backfillFiles(key string, creds py.Obj, db *sql.DB) (bool, error) {
	var next string
	var done int
	err := db.QueryRow("SELECT next, done FROM outlook_files WHERE account = ?", key).Scan(&next, &done)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if done != 0 {
		return false, nil
	}
	save := func(next string, done int) error {
		_, err := db.Exec("INSERT INTO outlook_files VALUES (?, ?, ?) ON CONFLICT(account) DO UPDATE SET next = excluded.next, done = excluded.done", key, next, done)
		return err
	}
	url := next
	if url == "" {
		url = "/me/messages?$select=id&$top=" + py.Str(int64(filesPage)) + "&$filter=" + q("hasAttachments eq true")
	}
	page, err := b.accounts.GraphObj("outlook", key, "GET", url, call{headers: immutable})
	if err != nil {
		var ge *GraphError
		if next != "" && errors.As(err, &ge) { // the page's address expired: from the start, over what is done
			if err := save("", 0); err != nil {
				return false, err
			}
		}
		return false, err
	}
	prefix := "outlook:" + short(py.Lower(py.Str(creds.Get("email"))), 20) + ":"
	for _, m := range py.List(page.Get("value")) {
		id := py.Or(py.Dict(m).Get("id"))
		message := prefix + short(id, 32)
		var kept, known bool
		if err := db.QueryRow("SELECT EXISTS (SELECT 1 FROM messages WHERE id = ?), EXISTS (SELECT 1 FROM message_media WHERE message = ?)", message, message).Scan(&kept, &known); err != nil {
			return false, err
		}
		if id == "" || !kept || known {
			continue
		}
		_, files, err := b.mailFiles(key, id)
		var ge *GraphError
		if errors.As(err, &ge) {
			continue // moved or deleted meanwhile
		} else if err != nil {
			return false, err
		}
		tx, err := db.Begin()
		if err != nil {
			return false, err
		}
		if err = keepFiles(tx, key, id, message, files); err != nil {
			_ = tx.Rollback()
			return false, err
		}
		if err = tx.Commit(); err != nil {
			return false, err
		}
	}
	if next = py.Or(page.Get("@odata.nextLink")); next == "" {
		return false, save("", 1)
	}
	return true, save(next, 0)
}

// attachment gives the archive one mail's file by the address keepFiles wrote.
func (b *Bridge) attachment(w http.ResponseWriter, args map[string]string) error {
	parts := strings.Split(args["uri"], "/")
	if len(parts) != 5 || parts[0] != fileScheme {
		return invalid("Not a mail's file")
	}
	key, id, file := py.Unquote(parts[1]), py.Unquote(parts[2]), py.Unquote(parts[3])
	if b.accounts.Get("outlook", key) == nil {
		return apiErr(404, "M_NOT_FOUND", "This Outlook account is signed out")
	}
	_, data, _, err := b.accounts.Graph("outlook", key, "GET", "/me/messages/"+q(id)+"/attachments/"+q(file)+"/$value",
		call{headers: immutable, timeout: 90, raw: true})
	var ge *GraphError
	if errors.As(err, &ge) && ge.Status == 404 {
		return apiErr(404, "M_NOT_FOUND", "The mail is no longer in the mailbox")
	} else if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", py.Str(int64(len(data))))
	_, _ = w.Write(data)
	return nil
}
