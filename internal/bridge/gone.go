package bridge

import (
	"database/sql"
	"errors"
	"time"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// Mail Karchi deleted in Outlook itself (moved to Deleted Items, or Junk) stays in the archive, but Weft's lists
// leave it out: the sweep writes its archive id into mail_gone, which the archive's chat list skips (search keeps it).
// A mail that leaves those folders since the last sweep is looked up once: back in the mailbox it leaves mail_gone,
// deleted for good it stays there.

// goneFolders are the folders whose mail is no longer in the mailbox for Weft.
var goneFolders = []string{"deleteditems", "junkemail"}

const (
	goneEvery = 10 * time.Minute
	gonePages = 50 // pages of 1000 ids per folder
	goneLooks = 50 // mails that left the folders looked up in one sweep
)

// goneState is what the sweeps of one login remember between them: when it last ran, and which hashes were then in
// the folders.
type goneState struct {
	at   time.Time
	prev map[string]bool
}

// sweepGone marks the login's mail in Deleted Items and Junk gone, and takes back what came out of them.
func (b *Bridge) sweepGone(key string, creds py.Obj, db *sql.DB, st *goneState) error {
	st.at = time.Now() // a failed sweep waits like a done one
	prefix := "outlook:" + short(py.Lower(py.Str(creds.Get("email"))), 20) + ":"
	now, whole := map[string]bool{}, true
	for _, folder := range goneFolders {
		url := "/me/mailFolders/" + folder + "/messages?$select=id&$top=1000"
		for page := 0; url != "" && page < gonePages; page++ {
			got, err := b.accounts.GraphObj("outlook", key, "GET", url, call{headers: immutable})
			var ge *GraphError
			if errors.As(err, &ge) && ge.Status == 404 {
				url = "" // a mailbox without that folder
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
		if _, err := tx.Exec("INSERT OR IGNORE INTO mail_gone SELECT ?, ? WHERE EXISTS (SELECT 1 FROM messages WHERE id = ?)",
			prefix+hash, stamp, prefix+hash); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if !whole {
		return nil // a mail past the pages read may still be there: nothing is taken back this time
	}
	looks := 0
	for hash := range st.prev {
		if now[hash] || looks == goneLooks {
			continue
		}
		looks++
		var ts int64
		err := db.QueryRow("SELECT m.ts FROM mail_gone g JOIN messages m ON m.id = g.id WHERE g.id = ?", prefix+hash).Scan(&ts)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		id, err := b.findMail(key, hash, ts)
		if err != nil {
			return err
		}
		if id != "" { // back in the mailbox (findMail reads every folder, and it is in neither of these now)
			if _, err := db.Exec("DELETE FROM mail_gone WHERE id = ?", prefix+hash); err != nil {
				return err
			}
		}
	}
	st.prev = now
	return nil
}
