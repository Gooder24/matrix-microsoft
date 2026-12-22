package bridge

import (
	"database/sql"
	"errors"
	"time"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// Mail Karchi deleted in Outlook itself (in Deleted Items or Junk, or deleted for good: Shift+Delete and an emptied
// Deleted Items keep it in Recoverable Items for a while) stays in the archive, but Weft's lists leave it out: the
// sweep writes its archive id into mail_gone, which the archive's chat list skips (search keeps it). outlook_gone
// remembers what the sweep marked, so a mail that is in none of those folders any more is looked up once, also
// after a restart: back in the mailbox it leaves both tables, not found anywhere it stays gone (purged).

// goneFolders are the folders whose mail is no longer in the mailbox for Weft.
var goneFolders = []string{"deleteditems", "junkemail", "recoverableitemsdeletions"}

const (
	goneEvery = 10 * time.Minute
	gonePages = 50 // pages of 1000 ids per folder
	goneLooks = 50 // mails that left the folders looked up in one sweep; the rest wait for the next
)

// sweepGone marks the login's mail in those folders gone, and takes back what came out of them into the mailbox.
func (b *Bridge) sweepGone(key string, creds py.Obj, db *sql.DB) error {
	prefix := "outlook:" + short(py.Lower(py.Str(creds.Get("email"))), 20) + ":"
	now, whole := map[string]bool{}, true
	for _, folder := range goneFolders {
		url := "/me/mailFolders/" + folder + "/messages?$select=id&$top=1000"
		for page := 0; url != "" && page < gonePages; page++ {
			got, err := b.accounts.GraphObj("outlook", key, "GET", url, call{headers: immutable})
			var ge *GraphError
			if errors.As(err, &ge) && (ge.Status == 404 || ge.Status == 403) {
				b.log("outlook gone: no folder", folder, ge.Status) // a mailbox without it, or one Graph does not show
				url = ""
				break
			}
			if err != nil {
				return err
			}
			for _, m := range py.List(got.Get("value")) {
				if id := py.Str(py.Dict(m).Get("id")); id != "" {
					now[short(id, 32)] = true
				}
			}
			url = py.Or(got.Get("@odata.nextLink"))
		}
		whole = whole && url == ""
	}
	stamp := nowMS()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	for hash := range now {
		id := prefix + hash
		_, err := tx.Exec("INSERT OR IGNORE INTO mail_gone SELECT ?, ? WHERE EXISTS (SELECT 1 FROM messages WHERE id = ?)", id, stamp, id)
		if err == nil {
			_, err = tx.Exec("INSERT INTO outlook_gone SELECT ?, 0 WHERE EXISTS (SELECT 1 FROM messages WHERE id = ?) "+
				"ON CONFLICT(id) DO UPDATE SET purged = 0", id, id)
		}
		if err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if !whole {
		return nil // a mail past the pages read may still be there: nothing is looked up this time
	}
	// What the sweep marked and is in none of the folders now: back in the mailbox, or deleted for good.
	rows, err := db.Query("SELECT g.id, m.ts FROM outlook_gone g JOIN messages m ON m.id = g.id WHERE g.purged = 0 AND g.id > ? AND g.id < ?",
		prefix, prefix+"~")
	if err != nil {
		return err
	}
	type left struct {
		id string
		ts int64
	}
	var out []left
	for rows.Next() {
		var l left
		if err := rows.Scan(&l.id, &l.ts); err != nil {
			rows.Close()
			return err
		}
		if !now[l.id[len(prefix):]] {
			out = append(out, l)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for i, l := range out {
		if i == goneLooks {
			break
		}
		id, err := b.findMail(key, l.id[len(prefix):], l.ts)
		if err != nil {
			return err
		}
		if id != "" { // findMail reads every folder, and it is in none of the gone ones now: back in the mailbox
			_, err := db.Exec("DELETE FROM mail_gone WHERE id = ?", l.id)
			if err == nil {
				_, err = db.Exec("DELETE FROM outlook_gone WHERE id = ?", l.id)
			}
			if err != nil {
				return err
			}
		} else if _, err := db.Exec("UPDATE outlook_gone SET purged = 1 WHERE id = ?", l.id); err != nil {
			return err
		}
	}
	return nil
}
