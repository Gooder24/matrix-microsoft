package bridge

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// The HTTP API on 127.0.0.1:$PORT, the Python bridge's:
//
//	/_matrix/app/v1/…                               the appservice (hs_token): Teams rooms' events and receipts
//	GET  /history?room=&cursor=&before_id=&before_ts= older Teams messages for the archive (its bridge token)
//	/<outlook|teams>/_matrix/provision/v3/…         Weft's provisioning, for the server's admin only (route);
//	                                                outlook/…/trash {"ids": [archive ids]} moves mails to Deleted Items
//	                                                outlook/…/forward {"id": archive id, "to": addresses} sends that
//	                                                mail on whole, from the account it came to
//	                                                outlook/…/unsubscribe/headers {"id": archive id}: its sender's
//	                                                List-Unsubscribe(-Post), read only, and the login to send from
//	                                                …/calendar: Outlook and Teams' calendar, read and changed (calendar.go)
//	                                                …/schedule, …/people (planning.go), …/tasks (tasks.go), …/presence
//	                                                (presence.go), …/channels (channels.go)
//	GET  /attachment?uri=                           one file of an Outlook mail for the archive (its bridge token; files.go)
//	GET  /busy?from=&to=                            when Karchi's own calendars are taken, for the booking links (the
//	                                                archive's bridge token; planning.go)

var provision = py.MustCompile(`^/(outlook|teams)/_matrix/provision/v3(/.*)?$`, "")

// Serve starts the logins' checker, Teams and the Outlook import, then answers the API until the listener fails.
func (b *Bridge) Serve() error {
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(b.cfg.Port)))
	if err != nil {
		return err
	}
	go b.accounts.Run()
	go b.teams.run()
	go b.teams.readLoop()
	go b.mailLoop()
	addr := ln.Addr().(*net.TCPAddr)
	b.log(fmt.Sprintf("microsoft bridge on %s:%d", addr.IP, addr.Port))
	srv := &http.Server{Handler: http.HandlerFunc(b.handle), ReadHeaderTimeout: 30 * time.Second}
	return srv.Serve(ln)
}

func (b *Bridge) reply(w http.ResponseWriter, code int, body any) {
	data := py.Marshal(body)
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(code)
	_, _ = w.Write(data)
}

func errBody(errcode, message string) py.Obj {
	return py.Obj{{K: "errcode", V: errcode}, {K: "error", V: message}}
}

func bearer(r *http.Request) string {
	return py.Strip(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
}

// readBody is the request's JSON object, at most 64 MB; nil when it is no object (an empty body is {}).
func readBody(r *http.Request) py.Obj {
	n := int64(0)
	if cl := r.Header.Get("Content-Length"); cl != "" {
		v, ok := py.Int(cl)
		if !ok {
			return nil
		}
		n = min(max(v, 0), 64*maxBody)
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, n))
	if err != nil {
		return nil
	}
	if len(raw) == 0 {
		return py.Obj{}
	}
	v, err := loads(raw)
	if err != nil {
		return nil
	}
	o, _ := v.(py.Obj)
	return o
}

// handle splits the raw request target as urllib.parse.urlsplit did: the path is still escaped.
func (b *Bridge) handle(w http.ResponseWriter, r *http.Request) {
	method := r.Method
	if method != http.MethodGet && method != http.MethodPost && method != http.MethodPut {
		w.WriteHeader(http.StatusNotImplemented)
		return
	}
	target, _, _ := strings.Cut(r.RequestURI, "#")
	path, query, _ := strings.Cut(target, "?")
	if strings.HasPrefix(path, "/_matrix/app/") {
		b.appservice(w, r, path)
		return
	}
	if path == "/history" && method == http.MethodGet {
		b.local(w, r, query, b.teams.history)
		return
	}
	if path == "/attachment" && method == http.MethodGet {
		b.local(w, r, query, func(args map[string]string) (py.Obj, error) { return nil, b.attachment(w, args) })
		return
	}
	if path == "/busy" && method == http.MethodGet {
		b.local(w, r, query, b.busy)
		return
	}
	m := provision.Match(path)
	if m == nil {
		b.reply(w, 404, errBody("M_NOT_FOUND", ""))
		return
	}
	token := bearer(r)
	if token == "" || b.whoami(token) != b.cfg.Admin {
		b.reply(w, 403, errBody("M_FORBIDDEN", "Only the server admin can use this bridge"))
		return
	}
	body := py.Obj{}
	if method == http.MethodPost {
		if body = readBody(r); body == nil {
			b.reply(w, 400, errBody("M_BAD_JSON", ""))
			return
		}
	}
	var parts []string
	for _, p := range strings.Split(strings.Trim(m.G(2), "/"), "/") {
		parts = append(parts, py.Unquote(p))
	}
	out, err := b.route(m.G(1), method, parts, body, py.ParseQS(query), token)
	if err != nil {
		var (
			ae *ApiError
			ge *GraphError
			th *Throttled
			me *MatrixError
		)
		switch {
		case errors.As(err, &ae):
			b.reply(w, ae.Status, errBody(ae.Errcode, ae.Message))
		case errors.As(err, &ge):
			b.reply(w, 502, errBody("SK.KARCHI.REFUSED", fmt.Sprintf("Microsoft odmietol (%d %s).", ge.Status, ge.Code)))
		case errors.As(err, &th):
			b.reply(w, 429, errBody("M_LIMIT_EXCEEDED", "Microsoft teraz obmedzuje požiadavky."))
		case errors.As(err, &me):
			b.log("api: matrix", me)
			b.reply(w, 502, errBody("SK.KARCHI.UNREACHABLE", "Homeserver neodpovedal."))
		default:
			// Python's handler died here and closed the connection without an answer; this one says so
			b.log("api: request failed:", kindOf(err))
			b.reply(w, 500, errBody("M_UNKNOWN", ""))
		}
		return
	}
	b.reply(w, 200, out)
}

// whoami is the Matrix user a client token belongs to, "" when the homeserver does not say.
func (b *Bridge) whoami(token string) string {
	resp, err := fetch("GET", b.cfg.Homeserver+"/_matrix/client/v3/account/whoami", nil,
		map[string]string{"Authorization": "Bearer " + token}, 5*time.Second)
	if err != nil || !resp.ok() {
		return ""
	}
	v, err := loads(resp.body)
	if err != nil {
		return ""
	}
	s, _ := py.Get(v, "user_id").(string)
	return s
}

// seenTxns are the newest 500 appservice transactions, each applied once.
type seenTxns struct {
	mu  sync.Mutex
	ids []string
}

func (s *seenTxns) add(txn string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range s.ids {
		if id == txn {
			return false
		}
	}
	s.ids = append(s.ids, txn)
	if len(s.ids) > 500 {
		s.ids = append([]string(nil), s.ids[len(s.ids)-500:]...)
	}
	return true
}

func (b *Bridge) appservice(w http.ResponseWriter, r *http.Request, path string) {
	if bearer(r) != b.hsTok {
		b.reply(w, 403, errBody("M_FORBIDDEN", ""))
		return
	}
	if !strings.HasPrefix(path, "/_matrix/app/v1/transactions/") {
		code := 404
		if path == "/_matrix/app/v1/ping" {
			code = 200
		}
		b.reply(w, code, py.Obj{})
		return
	}
	body := readBody(r)
	if body == nil {
		b.reply(w, 400, errBody("M_BAD_JSON", ""))
		return
	}
	txn := path[strings.LastIndex(path, "/")+1:]
	if b.seen.add(txn) {
		for _, e := range py.List(body.Get("events")) {
			if event, ok := e.(py.Obj); ok {
				b.teams.take(event)
			}
		}
		edus := body.Get("ephemeral")
		if !py.Truthy(edus) {
			edus = body.Get("de.sorunome.msc2409.ephemeral")
		}
		for _, e := range py.List(edus) {
			if edu, ok := e.(py.Obj); ok {
				b.teams.receipt(edu)
			}
		}
	}
	b.reply(w, 200, py.Obj{})
}

// local answers Weft's own services only (the archive's bridge token): older Teams messages, and when Karchi is busy.
func (b *Bridge) local(w http.ResponseWriter, r *http.Request, query string, ask func(map[string]string) (py.Obj, error)) {
	token := ""
	if raw, err := os.ReadFile(b.cfg.ArchiveTokenFile); err == nil {
		token = py.Strip(string(raw))
	}
	given := bearer(r)
	if token == "" || subtle.ConstantTimeCompare([]byte(given), []byte(token)) != 1 {
		b.reply(w, 401, errBody("M_FORBIDDEN", ""))
		return
	}
	out, err := ask(py.ParseQS(query))
	if err == nil {
		if out != nil { // nil: ask answered by itself (a file)
			b.reply(w, 200, out)
		}
		return
	}
	var (
		ae *ApiError
		ge *GraphError
		th *Throttled
		me *MatrixError
	)
	switch {
	case errors.As(err, &ae):
		b.reply(w, ae.Status, errBody(ae.Errcode, ae.Message))
	case errors.As(err, &ge):
		b.log("local:", ge.Status, ge.Code)
		b.reply(w, 502, errBody("SK.KARCHI.REFUSED", fmt.Sprintf("Microsoft refused (%d %s)", ge.Status, ge.Code)))
	case errors.As(err, &th):
		b.reply(w, 429, errBody("M_LIMIT_EXCEEDED", "Microsoft is throttling"))
	case errors.As(err, &me):
		b.log("local: matrix", me)
		b.reply(w, 502, errBody("SK.KARCHI.UNREACHABLE", ""))
	default:
		b.log("local: failed:", kindOf(err))
		b.reply(w, 500, errBody("M_UNKNOWN", ""))
	}
}

func is(parts []string, want ...string) bool {
	if len(parts) != len(want) {
		return false
	}
	for i, w := range want {
		if w != "*" && parts[i] != w {
			return false
		}
	}
	return true
}

// route answers one provisioning call of a product (outlook or teams).
func (b *Bridge) route(product, method string, parts []string, body py.Obj, args map[string]string, token string) (any, error) {
	spec := products[product]
	flow := py.Obj{{K: "id", V: "microsoft"}, {K: "name", V: "Microsoft"}, {K: "description", V: spec.name + " cez prihlásenie Microsoftom"}}
	get, post := method == http.MethodGet, method == http.MethodPost
	teams := product == "teams"
	switch {
	case get && is(parts, "whoami"):
		return py.Obj{{K: "network", V: py.Obj{{K: "displayname", V: spec.name}}}, {K: "login_flows", V: []any{flow}},
			{K: "homeserver", V: b.cfg.ServerName}, {K: "logins", V: b.accounts.View(product)}}, nil
	case get && is(parts, "login", "flows"):
		return py.Obj{{K: "flows", V: []any{flow}}}, nil
	case post && is(parts, "login", "start", "microsoft"):
		return b.startLogin(product, args["full"] == "1")
	case post && is(parts, "login", "step", "*", stepID, "user_input"):
		// Weft starts a fresh sign-in after any failure that is not a wrong paste (a code works once).
		out, err := func() (py.Obj, error) {
			found, err := b.process(parts[2])
			if err != nil {
				return nil, err
			}
			if found.product != product {
				return nil, apiErr(404, "SK.KARCHI.EXPIRED", "Prihlásenie vypršalo.")
			}
			return b.submitLogin(product, parts[2], found, body)
		}()
		var ae *ApiError
		if err != nil && errors.As(err, &ae) && ae.Errcode != "SK.KARCHI.INVALID_INPUT" && ae.Message != badClientMsg {
			ae.Message += " Klikni znova Otvoriť Microsoft."
		}
		return out, err
	case post && is(parts, "login", "cancel", "*"):
		// A full sign-in closed unfinished: Microsoft may have stopped it at "Need admin approval" with no way back
		// to Weft, so the next one asks only for what mail and chats need.
		b.mu.Lock()
		found := b.processes[parts[2]]
		delete(b.processes, parts[2])
		if found != nil && found.extras {
			b.baseOnly[product] = now()
		}
		b.mu.Unlock()
		return py.Obj{}, nil
	case post && is(parts, "logout", "*"):
		if !b.accounts.Remove(product, parts[1]) {
			return nil, noLogin()
		}
		return py.Obj{}, nil
	case post && is(parts, "send", "*") && product == "outlook":
		if b.accounts.Get("outlook", parts[1]) == nil {
			return nil, noLogin()
		}
		if err := b.sendMail(parts[1], body, token); err != nil {
			return nil, err
		}
		wake(b.mailWake) // the sent mail comes into the archive with the next batch
		return py.Obj{}, nil
	case post && is(parts, "trash") && product == "outlook":
		return b.trash(body)
	case post && is(parts, "forward") && product == "outlook":
		return b.forward(body)
	case post && is(parts, "unsubscribe", "headers") && product == "outlook":
		return b.unsubscribeHeaders(body)
	case get && is(parts, "consent"):
		return b.consentReport(product), nil
	case post && is(parts, "features"):
		if err := b.setFeatures(body); err != nil {
			return nil, err
		}
		return py.Obj{{K: "choices", V: b.choicesView()}}, nil
	case get && is(parts, "calendar"):
		return b.calendars(args)
	case post && is(parts, "calendar"):
		return b.calendarOp(body)
	case post && is(parts, "schedule"):
		return b.schedule(body)
	case get && is(parts, "people"):
		return b.people(args)
	case get && is(parts, "tasks"):
		return b.tasks()
	case post && is(parts, "tasks"):
		return b.taskOp(body)
	case get && is(parts, "presence") && teams:
		return b.teams.presence(args)
	case post && is(parts, "presence") && teams:
		return b.teams.setPresence(body)
	case get && is(parts, "channels") && teams:
		return b.teams.channels()
	case post && is(parts, "channels") && teams:
		return b.teams.channelOp(body)
	case post && is(parts, "meeting", "*") && teams:
		account, err := b.teams.loginFor(parts[1])
		if err != nil {
			return nil, err
		}
		return b.createMeeting(account, body)
	case post && is(parts, "search_users") && teams:
		account, err := b.teams.loginFor(args["login_id"])
		if err != nil {
			return nil, err
		}
		results, err := b.teams.search(account, py.Or(body.Get("query")))
		if err != nil {
			return nil, err
		}
		return py.Obj{{K: "results", V: results}}, nil
	case get && is(parts, "resolve_identifier", "*") && teams:
		account, err := b.teams.loginFor(args["login_id"])
		if err != nil {
			return nil, err
		}
		return b.teams.resolve(account, parts[1])
	case post && is(parts, "create_dm", "*") && teams:
		account, err := b.teams.loginFor(args["login_id"])
		if err != nil {
			return nil, err
		}
		return b.teams.createDM(account, parts[1])
	}
	return nil, apiErr(404, "M_UNRECOGNIZED", "")
}
