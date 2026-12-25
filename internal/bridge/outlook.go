package bridge

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

const tooLarge = "Prílohy sú spolu väčšie ako 20 MB, Outlook ich neprijme."

var address = py.MustCompile(`[^@\s<>,;]+@[^@\s<>,;]+\.[^@\s<>,;]+`, "")

func q(s string) string { return py.Quote(s) }

// short is sha256(text) in hex, cut to n characters.
func short(text string, n int) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])[:n]
}

// recipients reads "a@b, Name <c@d>; …" as Graph's recipients.
func recipients(raw any) ([]any, error) {
	if !py.Truthy(raw) {
		return []any{}, nil
	}
	s, ok := raw.(string)
	if !ok {
		return nil, invalid("Adresy napíš ako text.")
	}
	out := []any{}
	for _, a := range py.GetAddresses(strings.ReplaceAll(s, ";", ",")) {
		if address.FullMatch(a.Addr) == nil {
			shown := a.Name
			if shown == "" {
				shown = a.Addr
			}
			return nil, invalid("„" + py.Strip(shown) + "“ nie je e-mailová adresa.")
		}
		email := py.Obj{{K: "address", V: a.Addr}}
		if a.Name != "" {
			email = append(email, py.KV{K: "name", V: a.Name})
		}
		out = append(out, py.Obj{{K: "emailAddress", V: email}})
	}
	return out, nil
}

// uploadInSession sends a file into an upload session (mail attachment or OneDrive file): chunks of 320 KiB
// multiples, without the token.
func (b *Bridge) uploadInSession(url string, data []byte) (any, error) {
	const chunk = 10 * 320 * 1024
	var answer any = py.Obj{}
	for start := 0; start < max(len(data), 1); start += chunk {
		part := data[start:min(start+chunk, len(data))]
		var err error
		answer, _, _, err = b.graphRaw("", "PUT", url, nil, part, map[string]string{
			"Content-Length": strconv.Itoa(len(part)), "Content-Range": fmt.Sprintf("bytes %d-%d/%d", start, start+len(part)-1, len(data)),
			"Content-Type": "application/octet-stream"}, 120, false)
		if err != nil {
			return nil, err
		}
	}
	return answer, nil
}

var (
	threadID      = py.MustCompile(`(?:archive:)?outlook:([0-9a-f]{20}):([0-9a-f]{24})`, "")
	subjectPrefix = py.MustCompile(`^\s*((re|aw|odp|fwd?|tr)\s*:\s*)+`, "i")
	quoteChars    = py.MustCompile(`["\\]`, "")
)

// replyTarget is the Graph id of the newest mail (not a draft) of the account's conversation that Weft's archive id
// names (archive:outlook:<account hash>:<conversation hash>, as mailRow makes it). The archive keeps only hashes, so
// the conversation is found by a search for its subject's words.
func (b *Bridge) replyTarget(key string, thread any, subject string) (string, error) {
	t, _ := thread.(string)
	m := threadID.FullMatch(t)
	if m == nil {
		return "", invalid("Vlákno, na ktoré mail odpovedá, nemá platné id.")
	}
	creds := b.accounts.Get("outlook", key)
	if m.G(1) != short(py.Lower(py.Or(py.Get(creds, "email"))), 20) {
		return "", invalid("Toto vlákno patrí inému Outlook účtu: odpovedz z toho, na ktorý prišlo.")
	}
	words := py.Strip(quoteChars.SubStr(subjectPrefix.SubStr(subject, ""), " "))
	if words == "" {
		return "", apiErr(404, "SK.KARCHI.NOT_FOUND", "Vlákno bez predmetu Outlook nenájde. Napíš nový mail.")
	}
	found, err := b.accounts.GraphObj("outlook", key, "GET", "/me/messages?$search="+q(`"`+words+`"`)+
		"&$select=id,conversationId,receivedDateTime,isDraft&$top=100", call{})
	var ge *GraphError
	var th *Throttled
	switch {
	case errors.As(err, &ge):
		return "", apiErr(502, "SK.KARCHI.UNREACHABLE", "Outlook vlákno nenašiel, mail neodišiel. Skús to o chvíľu.")
	case errors.As(err, &th):
		return "", apiErr(504, "SK.KARCHI.UNREACHABLE", "Outlook teraz neprijíma, mail neodišiel. Skús to o chvíľu.")
	case err != nil:
		return "", err
	}
	var best py.Obj
	for _, item := range py.List(found.Get("value")) {
		x := py.Dict(item)
		if py.Truthy(x.Get("isDraft")) || short(py.Or(x.Get("conversationId")), 24) != m.G(2) {
			continue
		}
		if best == nil || py.Or(x.Get("receivedDateTime")) > py.Or(best.Get("receivedDateTime")) {
			best = x
		}
	}
	if best == nil {
		return "", apiErr(404, "SK.KARCHI.NOT_FOUND", "Outlook toto vlákno už nemá (zmazané?). Napíš nový mail.")
	}
	return py.Str(best.Get("id")), nil
}

type blob struct {
	name, kind string
	data       []byte
}

func attachment(f blob) py.Obj {
	return py.Obj{{K: "@odata.type", V: "#microsoft.graph.fileAttachment"}, {K: "name", V: f.name},
		{K: "contentType", V: f.kind}, {K: "contentBytes", V: base64.StdEncoding.EncodeToString(f.data)}}
}

func idOf(v py.Obj, err error) (string, error) {
	if err != nil {
		return "", err
	}
	if !v.Has("id") {
		return "", &PyError{"KeyError", "'id'"}
	}
	return py.Str(v.Get("id")), nil
}

// sendMail sends Weft's new mail or answer through Graph as the Outlook login key.
func (b *Bridge) sendMail(key string, body py.Obj, token string) error {
	to, err := recipients(body.Get("to"))
	if err != nil {
		return err
	}
	cc, err := recipients(body.Get("cc"))
	if err != nil {
		return err
	}
	if len(to) == 0 {
		return invalid("Napíš, komu mail ide.")
	}
	subject, _ := body.Get("subject").(string)
	text, _ := body.Get("text").(string)
	var files []py.Obj
	for _, f := range py.List(body.Get("files")) {
		if o, ok := f.(py.Obj); ok {
			files = append(files, o)
		}
	}
	if py.Strip(text) == "" && len(files) == 0 {
		return invalid("Mail je prázdny.")
	}
	var blobs []blob
	total := 0
	for _, f := range files {
		name := firstOr(f.Get("name"), "subor")
		data, err := b.homeserverFile(firstOr(f.Get("url")), &token, mailFilesMax, tooLarge)
		if err != nil {
			return err
		}
		total += len(data)
		if total > mailFilesMax {
			return apiErr(413, "SK.KARCHI.TOO_LARGE", tooLarge)
		}
		kind := firstOr(f.Get("mimetype"))
		if kind == "" {
			kind = py.GuessType(name)
		}
		if kind == "" {
			kind = "application/octet-stream"
		}
		blobs = append(blobs, blob{name, kind, data})
	}
	message := py.Obj{{K: "subject", V: py.Strip(subject)}, {K: "body", V: py.Obj{{K: "contentType", V: "Text"}, {K: "content", V: text}}},
		{K: "toRecipients", V: to}, {K: "ccRecipients", V: cc}}
	answers := ""
	if py.Truthy(body.Get("reply")) {
		if answers, err = b.replyTarget(key, body.Get("reply"), subject); err != nil {
			return err
		}
	}
	graph := func(method, url string, payload any) (py.Obj, error) {
		return b.accounts.GraphObj("outlook", key, method, url, call{body: payload})
	}
	err = func() error {
		if total < smallAttach && answers == "" {
			atts := []any{}
			for _, f := range blobs {
				atts = append(atts, attachment(f))
			}
			message = append(message, py.KV{K: "attachments", V: atts})
			_, err := graph("POST", "/me/sendMail", py.Obj{{K: "message", V: message}, {K: "saveToSentItems", V: true}})
			return err
		}
		// Bigger files go into a draft, each in its own upload session; the draft is sent last. An answer is a draft
		// Outlook makes in its conversation (createReply: In-Reply-To, References), with Weft's text, people and subject.
		var draft string
		if answers != "" {
			draft, err = idOf(graph("POST", "/me/messages/"+q(answers)+"/createReply", py.Obj{}))
		} else {
			draft, err = idOf(graph("POST", "/me/messages", message))
		}
		if err != nil {
			return err
		}
		err := func() error {
			if answers != "" {
				if _, err := graph("PATCH", "/me/messages/"+q(draft), message); err != nil {
					return err
				}
			}
			for _, f := range blobs {
				if len(f.data) < smallAttach {
					if _, err := graph("POST", "/me/messages/"+q(draft)+"/attachments", attachment(f)); err != nil {
						return err
					}
					continue
				}
				session, err := graph("POST", "/me/messages/"+q(draft)+"/attachments/createUploadSession",
					py.Obj{{K: "AttachmentItem", V: py.Obj{{K: "attachmentType", V: "file"}, {K: "name", V: f.name},
						{K: "size", V: int64(len(f.data))}, {K: "contentType", V: f.kind}}}})
				if err != nil {
					return err
				}
				if !session.Has("uploadUrl") {
					return &PyError{"KeyError", "'uploadUrl'"}
				}
				if _, err := b.uploadInSession(py.Str(session.Get("uploadUrl")), f.data); err != nil {
					return err
				}
			}
			_, err := graph("POST", "/me/messages/"+q(draft)+"/send", nil)
			return err
		}()
		if err != nil {
			_, _ = graph("DELETE", "/me/messages/"+q(draft), nil) // no half-made draft left in Drafts
		}
		return err
	}()
	return sendError(err)
}

// sendError says in Slovak why Graph did not send a mail.
func sendError(err error) error {
	var ge *GraphError
	var th *Throttled
	switch {
	case errors.As(err, &ge):
		switch {
		case ge.Code == "ErrorInvalidRecipients" || ge.Code == "ErrorInvalidRecipientsInRecipients":
			return invalid("Outlook odmietol adresy príjemcov.")
		case ge.Status == 403:
			return apiErr(403, "SK.KARCHI.REFUSED", "Outlook tomuto účtu posielanie nedovolí.")
		case ge.Status == 413 || ge.Code == "ErrorMessageSizeExceeded" || ge.Code == "RequestEntityTooLarge":
			return apiErr(413, "SK.KARCHI.TOO_LARGE", tooLarge)
		}
		return apiErr(400, "SK.KARCHI.REFUSED", "Outlook mail odmietol: "+py.Runes(ge.Message, 200))
	case errors.As(err, &th):
		return apiErr(504, "SK.KARCHI.UNREACHABLE", "Outlook teraz neprijíma, mail neodišiel. Skús to o chvíľu.")
	}
	return err
}

// ---------------------------------------------------------------- Outlook: the archive

const mailSelect = "id,conversationId,subject,from,receivedDateTime,body,hasAttachments,isDraft"

var (
	hiddenParts = py.MustCompile(`<(script|style|head)\b.*?</\1>`, "is")
	brTag       = py.MustCompile(`<br\s*/?>`, "i")
	blockEnd    = py.MustCompile(`</(p|div|li|tr|h\d|blockquote)>`, "i")
	liTag       = py.MustCompile(`<li\b[^>]*>`, "i")
	anyTag      = py.MustCompile(`<[^>]+>`, "")
	lineEndSp   = py.MustCompile(`[ \t]+\n`, "")
	manyLines   = py.MustCompile(`\n{3,}`, "")
)

func htmlText(markup string) string {
	s := hiddenParts.SubStr(markup, "")
	s = brTag.SubStr(s, "\n")
	s = blockEnd.SubStr(s, "\n")
	s = liTag.SubStr(s, "• ")
	s = anyTag.SubStr(s, "")
	s = strings.ReplaceAll(py.Unescape(s), " ", " ")
	s = lineEndSp.SubStr(s, "\n")
	return py.Strip(manyLines.SubStr(s, "\n\n"))
}

type mailRec struct {
	chat, title, id string
	ts              int64
	sender          string
	me              int
	body            string
}

// mailRow is one Outlook message as Gmail's are kept.
func mailRow(account string, msg py.Obj, names []string) mailRec {
	prefix := "outlook:" + short(py.Lower(account), 20) + ":"
	subject := firstOr(msg.Get("subject"), "(bez predmetu)")
	sender := py.Dict(py.Dict(msg.Get("from")).Get("emailAddress"))
	addr := py.Or(sender.Get("address"))
	var who string
	switch {
	case py.Truthy(sender.Get("name")) && addr != "":
		who = py.Str(sender.Get("name")) + " <" + addr + ">"
	case addr != "":
		who = addr
	default:
		who = firstOr(sender.Get("name"), "Outlook")
	}
	body := py.Dict(msg.Get("body"))
	text := py.Or(body.Get("content"))
	if py.Lower(py.Or(body.Get("contentType"))) == "html" {
		text = htmlText(text)
	}
	var att strings.Builder
	for _, n := range names {
		att.WriteString("\n[Príloha: " + n + "]")
	}
	ts := isoMS(msg.Get("receivedDateTime"))
	if ts == 0 {
		ts = nowMS()
	}
	me := 0
	if py.Lower(addr) == py.Lower(account) {
		me = 1
	}
	return mailRec{prefix + short(firstOr(msg.Get("conversationId"), msg.Get("id")), 24), account + " · " + subject,
		prefix + short(py.Str(msg.Get("id")), 32), ts, who, me, subject + "\n\n" + text + att.String()}
}

// the forms Python 3.13's fromisoformat reads that a time of Graph can have (ASCII digits, any one separator)
var isoStamp = py.MustCompile(`([0-9]{4})-([0-9]{2})-([0-9]{2})(?:.([0-9]{2})(?::?([0-9]{2})(?::?([0-9]{2})(?:[.,]([0-9]+))?)?)?)?(?:(Z)|([+-])([0-9]{2}):?([0-9]{2})?)?`, "")

// isoMS is Graph's 2026-11-18T10:20:30.123Z as milliseconds; 0 when there is none.
func isoMS(v any) int64 {
	if !py.Truthy(v) {
		return 0
	}
	s, _ := v.(string)
	m := isoStamp.FullMatch(s)
	if m == nil {
		return 0
	}
	n := func(i int) int {
		d, _ := py.Int(m.G(i))
		return int(d)
	}
	frac := m.G(7)
	for len(frac) < 6 {
		frac += "0"
	}
	micro := 0
	for _, r := range frac[:6] {
		micro = micro*10 + py.Decimal(r)
	}
	loc := time.Local
	switch {
	case m.G(8) != "":
		loc = time.UTC
	case m.G(9) != "":
		off := (n(10)*60 + n(11)) * 60
		if m.G(9) == "-" {
			off = -off
		}
		loc = time.FixedZone("", off)
	}
	if n(2) < 1 || n(2) > 12 || n(3) < 1 || n(3) > 31 || n(4) > 23 || n(5) > 59 || n(6) > 59 {
		return 0
	}
	t := time.Date(n(1), time.Month(n(2)), n(3), n(4), n(5), n(6), micro*1000, loc)
	if t.Day() != n(3) {
		return 0 // no such day
	}
	return int64(float64(t.UnixMicro()) / 1e6 * 1000)
}

// iso is milliseconds as Graph's time.
func iso(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z") }

func nullable(n sql.NullInt64) any {
	if n.Valid {
		return n.Int64
	}
	return nil
}

// importBatch reads new mail since the last pass, then one page of older history (newest first); true while history
// remains.
func (b *Bridge) importBatch(key string, creds py.Obj, db *sql.DB) (bool, error) {
	account := py.Str(creds.Get("email"))
	var oldestN, newestN sql.NullInt64
	var done int64
	err := db.QueryRow("SELECT oldest, newest, done FROM outlook_import WHERE account = ?", key).Scan(&oldestN, &newestN, &done)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	head := map[string]string{"Prefer": `outlook.body-content-type="text", IdType="ImmutableId"`}
	base := "/me/messages?$select=" + mailSelect + "&$orderby=" + q("receivedDateTime desc") + "&$top="
	graph := func(url string) (py.Obj, error) {
		return b.accounts.GraphObj("outlook", key, "GET", url, call{headers: head})
	}

	keep := func(items []py.Obj) (int64, []int64, error) {
		var fresh int64
		var stamps []int64
		for _, msg := range items {
			var names []string
			var files []mailFile
			if py.Truthy(msg.Get("hasAttachments")) {
				var err error
				var ge *GraphError
				if names, files, err = b.mailFiles(key, py.Str(msg.Get("id"))); err != nil && !errors.As(err, &ge) {
					return 0, nil, err
				}
			}
			r := mailRow(account, msg, names)
			tx, err := db.Begin()
			if err != nil {
				return 0, nil, err
			}
			if _, err = tx.Exec("INSERT INTO chats VALUES (?, 'outlook', ?, ?, 'outlook') ON CONFLICT(id) DO NOTHING", r.chat, r.title, "archive:"+r.chat); err == nil {
				var res sql.Result
				if res, err = tx.Exec("INSERT OR IGNORE INTO messages VALUES (?,?,?,?,?,?)", r.id, r.chat, r.ts, r.sender, r.me, r.body); err == nil {
					n, _ := res.RowsAffected()
					fresh += n
					if n > 0 {
						err = keepFiles(tx, key, py.Str(msg.Get("id")), r.id, files)
					}
				}
			}
			if err != nil {
				_ = tx.Rollback()
				return 0, nil, err
			}
			if err = tx.Commit(); err != nil {
				return 0, nil, err
			}
			stamps = append(stamps, r.ts)
		}
		return fresh, stamps, nil
	}
	mail := func(page py.Obj) []py.Obj {
		var out []py.Obj
		for _, m := range py.List(page.Get("value")) {
			if o, ok := m.(py.Obj); ok && py.Truthy(o.Get("id")) && !py.Truthy(o.Get("isDraft")) {
				out = append(out, o)
			}
		}
		return out
	}
	if newestN.Valid {
		newest := newestN.Int64
		url := base + "50&$filter=" + q("receivedDateTime gt "+iso(newest))
		for range 20 {
			page, err := graph(url)
			if err != nil {
				return false, err
			}
			_, stamps, err := keep(mail(page))
			if err != nil {
				return false, err
			}
			for _, s := range stamps {
				newest = max(newest, s)
			}
			if _, err := db.Exec("UPDATE outlook_import SET newest = ? WHERE account = ?", newest, key); err != nil {
				return false, err
			}
			newestN = sql.NullInt64{Int64: newest, Valid: true}
			url = py.Or(page.Get("@odata.nextLink"))
			if url == "" {
				break
			}
		}
	}
	if done != 0 {
		return false, nil
	}
	url := base + "100"
	if oldestN.Valid && oldestN.Int64 != 0 {
		url += "&$filter=" + q("receivedDateTime le "+iso(oldestN.Int64))
	}
	page, err := graph(url)
	if err != nil {
		return false, err
	}
	items := mail(page)
	fresh, stamps, err := keep(items)
	if err != nil {
		return false, err
	}
	if len(stamps) > 0 {
		lo, hi := stamps[0], stamps[0]
		for _, s := range stamps {
			lo, hi = min(lo, s), max(hi, s)
		}
		if oldestN.Valid && oldestN.Int64 != 0 {
			lo = min(lo, oldestN.Int64)
		}
		if newestN.Valid && newestN.Int64 != 0 {
			hi = max(hi, newestN.Int64)
		}
		oldestN, newestN = sql.NullInt64{Int64: lo, Valid: true}, sql.NullInt64{Int64: hi, Valid: true}
	}
	if len(items) > 0 && fresh == 0 && len(py.List(page.Get("value"))) >= 100 {
		oldestN.Int64-- // a full page of mail at the very same time already kept: step past it
	}
	finished := !py.Truthy(page.Get("@odata.nextLink"))
	newest := any(nowMS())
	if newestN.Valid {
		newest = newestN.Int64
	}
	fin := 0
	if finished {
		fin = 1
	}
	_, err = db.Exec("INSERT INTO outlook_import VALUES (?, ?, ?, ?) ON CONFLICT(account) DO UPDATE SET oldest = excluded.oldest, "+
		"newest = max(coalesce(outlook_import.newest, 0), coalesce(excluded.newest, 0)), done = excluded.done",
		key, nullable(oldestN), newest, fin)
	return !finished, err
}

func (b *Bridge) openArchive() (*sql.DB, error) {
	db, err := sql.Open("sqlite3", "file:"+b.cfg.ArchiveDB+"?_busy_timeout=60000")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS outlook_import (account TEXT PRIMARY KEY, oldest INTEGER, newest INTEGER, done INTEGER NOT NULL DEFAULT 0);" +
		"CREATE TABLE IF NOT EXISTS outlook_files (account TEXT PRIMARY KEY, next TEXT NOT NULL, done INTEGER NOT NULL);" +
		// the archive's own table (weft server/archive/db.ts)
		"CREATE TABLE IF NOT EXISTS message_media (message TEXT NOT NULL, position INTEGER NOT NULL, path TEXT, kind TEXT NOT NULL, mime TEXT NOT NULL, bytes INTEGER, " +
		"original_uri TEXT NOT NULL, w INTEGER, h INTEGER, duration INTEGER, thumb TEXT, PRIMARY KEY (message, position));" +
		"CREATE TABLE IF NOT EXISTS mail_gone (id TEXT PRIMARY KEY, at INTEGER NOT NULL);" +
		"CREATE TABLE IF NOT EXISTS outlook_gone (id TEXT PRIMARY KEY, purged INTEGER NOT NULL DEFAULT 0);" +
		// what the first sweeps marked before outlook_gone kept it
		"INSERT OR IGNORE INTO outlook_gone SELECT id, 0 FROM mail_gone WHERE id LIKE 'outlook:%'"); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// mailLoop brings every usable Outlook login's mail into the archive: every MAIL_SECONDS, every 5 s while history
// remains.
func (b *Bridge) mailLoop() {
	var db *sql.DB
	swept := map[string]time.Time{} // when each login's mail was last swept for gone mail
	for {
		pending := false
		func() {
			if db == nil {
				var err error
				if db, err = b.openArchive(); err != nil {
					b.log("outlook import: archive", err)
					db = nil
					return
				}
			}
			for _, key := range b.accounts.Usable("outlook") {
				creds := b.accounts.Get("outlook", key)
				if creds == nil {
					continue
				}
				more, err := b.importBatch(key, creds, db)
				pending = more || pending
				if err == nil && !more {
					more, err = b.backfillFiles(key, creds, db)
					pending = more || pending
				}
				if err == nil && time.Since(swept[key]) >= goneEvery {
					swept[key] = time.Now() // a failed sweep waits like a done one
					err = b.sweepGone(key, creds, db)
				}
				var ae *ApiError
				var ge *GraphError
				var th *Throttled
				switch {
				case err == nil:
				case errors.As(err, &ae):
					b.log("outlook import:", "ApiError", ae.Status, "")
				case errors.As(err, &ge):
					b.log("outlook import:", "GraphError", ge.Status, ge.Code)
				case errors.As(err, &th):
					b.log("outlook import:", "Throttled", "", "")
				case isSQLite(err):
					b.log("outlook import: archive", err)
					db.Close()
					db = nil
					return
				default:
					// Python's mail thread died on anything else; this one says it and goes on
					b.log("outlook import:", kindOf(err))
				}
			}
		}()
		wait := time.Duration(b.cfg.MailSeconds) * time.Second
		if pending {
			wait = 5 * time.Second
		}
		select {
		case <-b.mailWake:
		case <-time.After(wait):
		}
	}
}

// consentReport says what each login of this product may do and what still waits for consent, with the admin's link.
func (b *Bridge) consentReport(product string) py.Obj {
	logins := []any{}
	tenant := ""
	for _, login := range b.accounts.View(product) {
		key := py.Str(login.Get("id"))
		tid := b.accounts.TenantOf(product, key)
		if tenant == "" && tid != consumers {
			tenant = tid
		}
		personal := tid == consumers
		var wanted []string
		if personal {
			wanted = b.allowed(append(append([]string{}, products[product].scopes...), products[product].extra...))
		} else {
			client := b.msClient()
			if client == nil {
				client = py.Obj{}
			}
			wanted = b.allowed(append(b.allUserScopes(product, client), adminOnly...))
		}
		var names []string
		for _, s := range unique(wanted) {
			if strings.HasPrefix(s, g) {
				names = append(names, s[strings.LastIndex(s, "/")+1:])
			}
		}
		have, err := b.accounts.Consented(product, key)
		var ae *ApiError
		if errors.As(err, &ae) {
			logins = append(logins, py.Obj{{K: "id", V: key}, {K: "name", V: login.Get("name")}, {K: "error", V: ae.Message}})
			continue
		} else if err != nil {
			panic(err)
		}
		granted := []string{}
		for s := range have {
			granted = append(granted, s)
		}
		sort.Strings(granted)
		missing := []any{}
		for _, s := range names {
			if have[s] {
				continue
			}
			what, ok := features[s]
			if !ok {
				what = s
			}
			feature := "base"
			for _, c := range choices {
				if contains(c.scopes, s) {
					feature = c.id
					break
				}
			}
			missing = append(missing, py.Obj{{K: "scope", V: s}, {K: "what", V: what}, {K: "admin", V: contains(adminOnly, g+s)},
				{K: "feature", V: feature}})
		}
		grantedList := make([]any, len(granted))
		for i, s := range granted {
			grantedList[i] = s
		}
		logins = append(logins, py.Obj{{K: "id", V: key}, {K: "name", V: login.Get("name")}, {K: "granted", V: grantedList},
			{K: "missing", V: missing}})
	}
	return py.Obj{{K: "logins", V: logins}, {K: "admin_url", V: b.adminConsentURL(tenant)}, {K: "choices", V: b.choicesView()}}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- Teams: meetings

const needsCalendar = "Teams kalendár Weft ešte nesmie. Pripoj Teams znova (Nastavenia → Účty → Teams) a povoľ aj kalendár, " +
	"alebo ak to tvoja firma nedovolí, "

var utcTime = py.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(:\d{2})?Z`, "")

// createMeeting puts a meeting into the Teams account's calendar: {"subject", "start", "end" (UTC, …Z), "attendees"
// ("a@b, c@d"), "online" (a Teams link, default true)}. Exchange sends the invitations itself.
func (b *Bridge) createMeeting(key string, body py.Obj) (py.Obj, error) {
	subject := ""
	if s, ok := body.Get("subject").(string); ok {
		subject = py.Strip(s)
	}
	start, okStart := body.Get("start").(string)
	end, okEnd := body.Get("end").(string)
	if subject == "" {
		return nil, invalid("Stretnutie potrebuje názov.")
	}
	if !(okStart && utcTime.FullMatch(start) != nil && okEnd && utcTime.FullMatch(end) != nil) {
		return nil, invalid("Začiatok a koniec píš v UTC, napríklad 2026-01-31T14:40:00Z.")
	}
	if end <= start {
		return nil, invalid("Koniec je pred začiatkom.")
	}
	people, err := recipients(body.Get("attendees"))
	if err != nil {
		return nil, err
	}
	attendees := []any{}
	for _, a := range people {
		attendees = append(attendees, append(a.(py.Obj), py.KV{K: "type", V: "required"}))
	}
	if !b.featureOn("calendar") {
		return nil, apiErr(403, "SK.KARCHI.FEATURE_OFF", "Kalendár a stretnutia máš vo Wefte vypnuté. Zapni ich v Nastavenia → "+
			"Účty → Teams → Čo smie Weft.")
	}
	access, err := b.accounts.ScopedToken("teams", key, []string{g + "Calendars.ReadWrite"})
	var ae *ApiError
	if errors.As(err, &ae) && (ae.Errcode == "SK.KARCHI.DENIED" || ae.Errcode == "SK.KARCHI.BAD_CREDENTIALS") {
		return nil, apiErr(403, "SK.KARCHI.NEEDS_SIGNIN", needsCalendar+b.needsAdmin(b.accounts.TenantOf("teams", key)))
	} else if err != nil {
		return nil, err
	}
	online := body.Get("online") != false
	event := py.Obj{{K: "subject", V: subject}, {K: "start", V: py.Obj{{K: "dateTime", V: start[:len(start)-1]}, {K: "timeZone", V: "UTC"}}},
		{K: "end", V: py.Obj{{K: "dateTime", V: end[:len(end)-1]}, {K: "timeZone", V: "UTC"}}}, {K: "attendees", V: attendees}}
	if online {
		event = append(event, py.KV{K: "isOnlineMeeting", V: true}, py.KV{K: "onlineMeetingProvider", V: "teamsForBusiness"})
	}
	v, _, _, err := b.graphRaw(access, "POST", "/me/events", event, nil, nil, 0, false)
	var ge *GraphError
	var th *Throttled
	switch {
	case errors.As(err, &ge):
		if ge.Status == 401 || ge.Status == 403 {
			return nil, apiErr(403, "SK.KARCHI.NEEDS_SIGNIN", needsCalendar+b.needsAdmin(b.accounts.TenantOf("teams", key)))
		}
		return nil, apiErr(400, "SK.KARCHI.REFUSED", "Teams stretnutie odmietol: "+py.Runes(ge.Message, 200))
	case errors.As(err, &th):
		return nil, apiErr(504, "SK.KARCHI.UNREACHABLE", "Microsoft teraz neprijíma, stretnutie nevzniklo. Skús to o chvíľu.")
	case err != nil:
		return nil, err
	}
	made := py.Dict(v)
	b.log("created a teams meeting")
	addrs := []any{}
	for _, a := range attendees {
		addrs = append(addrs, py.Get(a, "emailAddress", "address"))
	}
	return py.Obj{{K: "id", V: made.Get("id")}, {K: "webLink", V: made.Get("webLink")},
		{K: "joinUrl", V: py.Get(py.Dict(made.Get("onlineMeeting")), "joinUrl")}, {K: "start", V: start}, {K: "end", V: end},
		{K: "attendees", V: addrs}}, nil
}
