package bridge

import (
	"database/sql"
	"errors"
	"regexp"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

var trashID = regexp.MustCompile(`^outlook:[0-9a-f]{20}:[0-9a-f]{32}$`)

// trash moves Outlook mails, named by their archive ids (outlook:<account>:<sha256 of Graph's id>), to Deleted Items,
// as Outlook's own Delete does (never deleted for good). Weft's connectors ask for it once a mail is in one of their
// chats (an order, a parcel). The archive keeps only a hash of the message's id, so the bridge asks Graph for the
// account's mail of the second the archive dated it and moves the one whose id has that hash. An id of no stored
// account, not in the archive, or no longer in the mailbox comes back as missing.
func (b *Bridge) trash(body py.Obj) (py.Obj, error) {
	list, ok := body.Get("ids").([]any)
	if !ok || len(list) > 500 {
		return nil, apiErr(400, "SK.KARCHI.INVALID_INPUT", "")
	}
	accounts := map[string]string{} // archive prefix → login key
	for _, key := range b.accounts.Usable("outlook") {
		if c := b.accounts.Get("outlook", key); c != nil {
			accounts["outlook:"+short(py.Lower(py.Str(c.Get("email"))), 20)+":"] = key
		}
	}
	db, err := sql.Open("sqlite3", "file:"+b.cfg.ArchiveDB+"?mode=ro&_busy_timeout=10000")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	trashed, missing := []any{}, []any{}
	for _, x := range list {
		id, _ := x.(string)
		if !trashID.MatchString(id) {
			return nil, apiErr(400, "SK.KARCHI.INVALID_INPUT", "")
		}
		key, ok := accounts[id[:len("outlook:")+21]]
		var ts int64
		if ok {
			err := db.QueryRow("SELECT ts FROM messages WHERE id = ?", id).Scan(&ts)
			if errors.Is(err, sql.ErrNoRows) {
				ok = false
			} else if err != nil {
				return nil, err
			}
		}
		if !ok {
			missing = append(missing, id)
			continue
		}
		moved, err := b.trashOne(key, id[len(id)-32:], ts)
		if err != nil {
			return nil, err
		}
		if moved {
			trashed = append(trashed, id)
		} else {
			missing = append(missing, id)
		}
	}
	return py.Obj{{K: "trashed", V: trashed}, {K: "missing", V: missing}}, nil
}

// trashOne finds the message received at ts (ms) whose id hashes to hash and moves it to Deleted Items.
func (b *Bridge) trashOne(key, hash string, ts int64) (bool, error) {
	head := map[string]string{"Prefer": `IdType="ImmutableId"`} // the ids the import hashed
	from, to := iso(ts/1000*1000-1000), iso(ts/1000*1000+1000)
	url := "/me/messages?$select=id&$top=50&$filter=" + q("receivedDateTime ge "+from+" and receivedDateTime le "+to)
	page, err := b.accounts.GraphObj("outlook", key, "GET", url, call{headers: head})
	if err != nil {
		return false, err
	}
	for _, m := range py.List(page.Get("value")) {
		id := py.Str(py.Dict(m).Get("id"))
		if id == "" || short(id, 32) != hash {
			continue
		}
		_, err := b.accounts.GraphObj("outlook", key, "POST", "/me/messages/"+q(id)+"/move",
			call{headers: head, body: py.Obj{{K: "destinationId", V: "deleteditems"}}})
		if err != nil {
			return false, err
		}
		b.log("outlook: a mail went to Deleted Items at a connector's request")
		return true, nil
	}
	return false, nil
}
