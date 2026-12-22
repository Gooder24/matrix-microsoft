package bridge

import (
	"database/sql"
	"errors"
	"regexp"
	"strings"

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
	id, err := b.findMail(key, hash, ts)
	if err != nil || id == "" {
		return false, err
	}
	_, err = b.accounts.GraphObj("outlook", key, "POST", "/me/messages/"+q(id)+"/move",
		call{headers: immutable, body: py.Obj{{K: "destinationId", V: "deleteditems"}}})
	if err != nil {
		return false, err
	}
	b.log("outlook: a mail went to Deleted Items at a connector's request")
	return true, nil
}

var immutable = map[string]string{"Prefer": `IdType="ImmutableId"`} // the ids the import hashed

// findMail is Graph's id of the message received at ts (ms) whose id hashes to hash, "" when the mailbox has none.
func (b *Bridge) findMail(key, hash string, ts int64) (string, error) {
	from, to := iso(ts/1000*1000-1000), iso(ts/1000*1000+1000)
	url := "/me/messages?$select=id&$top=50&$filter=" + q("receivedDateTime ge "+from+" and receivedDateTime le "+to)
	page, err := b.accounts.GraphObj("outlook", key, "GET", url, call{headers: immutable})
	if err != nil {
		return "", err
	}
	for _, m := range py.List(page.Get("value")) {
		if id := py.Str(py.Dict(m).Get("id")); id != "" && short(id, 32) == hash {
			return id, nil
		}
	}
	return "", nil
}

// unsubscribeHeaders reads how the sender of one mail (its archive id) offers unsubscribing, without changing the
// mailbox: {"login", "unsubscribe", "post"} from its List-Unsubscribe and List-Unsubscribe-Post. Weft's connector host
// does the unsubscribing itself (a one-click POST, or a mail through /send/<login>).
func (b *Bridge) unsubscribeHeaders(body py.Obj) (py.Obj, error) {
	id, _ := body.Get("id").(string)
	if !trashID.MatchString(id) {
		return nil, apiErr(400, "SK.KARCHI.INVALID_INPUT", "")
	}
	key, graphID, err := b.mailOf(id)
	if err != nil {
		return nil, err
	}
	msg, err := b.accounts.GraphObj("outlook", key, "GET", "/me/messages/"+q(graphID)+"?$select=internetMessageHeaders", call{headers: immutable})
	if err != nil {
		return nil, err
	}
	var list, post []string
	for _, h := range py.List(msg.Get("internetMessageHeaders")) {
		d := py.Dict(h)
		switch strings.ToLower(py.Str(d.Get("name"))) {
		case "list-unsubscribe":
			list = append(list, py.Str(d.Get("value")))
		case "list-unsubscribe-post":
			post = append(post, py.Str(d.Get("value")))
		}
	}
	return py.Obj{{K: "login", V: key}, {K: "unsubscribe", V: strings.Join(list, ", ")}, {K: "post", V: strings.Join(post, ", ")}}, nil
}

// mailOf is the login and Graph's id of the mail an archive id (checked against trashID) names; a 404 when the account
// or the mail is gone.
func (b *Bridge) mailOf(id string) (key, graphID string, err error) {
	gone := apiErr(404, "SK.KARCHI.NOT_FOUND", "Outlook tento mail už nemá.")
	for _, k := range b.accounts.Usable("outlook") {
		if c := b.accounts.Get("outlook", k); c != nil && "outlook:"+short(py.Lower(py.Str(c.Get("email"))), 20)+":" == id[:len("outlook:")+21] {
			key = k
		}
	}
	if key == "" {
		return "", "", apiErr(404, "SK.KARCHI.NO_LOGIN", "Tento účet tu už nie je.")
	}
	db, err := sql.Open("sqlite3", "file:"+b.cfg.ArchiveDB+"?mode=ro&_busy_timeout=10000")
	if err != nil {
		return "", "", err
	}
	defer db.Close()
	var ts int64
	if err := db.QueryRow("SELECT ts FROM messages WHERE id = ?", id).Scan(&ts); errors.Is(err, sql.ErrNoRows) {
		return "", "", gone
	} else if err != nil {
		return "", "", err
	}
	graphID, err = b.findMail(key, id[len(id)-32:], ts)
	if err == nil && graphID == "" {
		err = gone
	}
	return key, graphID, err
}

// forward sends one mail, named by its archive id, on to other addresses from the account it came to, as Outlook's own
// Forward does (its text, pictures and files whole). Weft's automatic forwarding (its connector host) asks for it.
func (b *Bridge) forward(body py.Obj) (py.Obj, error) {
	id, _ := body.Get("id").(string)
	if !trashID.MatchString(id) {
		return nil, apiErr(400, "SK.KARCHI.INVALID_INPUT", "")
	}
	to, err := recipients(body.Get("to"))
	if err != nil {
		return nil, err
	}
	if len(to) == 0 {
		return nil, invalid("Napíš, komu mail ide.")
	}
	key, graphID, err := b.mailOf(id)
	if err != nil {
		return nil, err
	}
	_, err = b.accounts.GraphObj("outlook", key, "POST", "/me/messages/"+q(graphID)+"/forward",
		call{headers: immutable, body: py.Obj{{K: "comment", V: ""}, {K: "toRecipients", V: to}}})
	var ae *ApiError
	var ge *GraphError
	var th *Throttled
	switch {
	case err == nil:
		return py.Obj{}, nil
	case errors.As(err, &ae) && ae.Errcode != "SK.KARCHI.UNREACHABLE", errors.As(err, &ge), errors.As(err, &th):
		return nil, sendError(err)
	}
	b.log("outlook: a forward got no answer: " + kindOf(err)) // it may have gone, so nobody may send it again
	return nil, apiErr(504, "SK.KARCHI.MAYBE_SENT", "Outlook neodpovedal, nevedno, či mail odišiel.")
}
