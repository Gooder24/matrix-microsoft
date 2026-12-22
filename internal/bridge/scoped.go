package bridge

import (
	"errors"
	"strings"
	"sync"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// What Weft does beyond mail and chats needs permissions of its own, so each such part has its own access token, asked
// for when it is first used and kept until it runs out. A refusal is kept for a while too: Weft asks again and again
// and a missing consent does not change that often.

const refusedFor = 300 // seconds a refused permission is not asked for again

// part is something of Microsoft Weft uses: the features that must be on, and what a missing consent reads like.
type part struct {
	features []string
	needs    string
	off      string
	scopes   []string
}

const inSettings = " máš vo Wefte vypnuté. Zapni to v Nastavenia → Účty → Teams → Čo smie Weft."

var partsOf = map[string]part{
	"calendar":  {[]string{"calendar"}, "Kalendár Weft ešte nesmie čítať. ", "Kalendár a stretnutia" + inSettings, gs("Calendars.ReadWrite")},
	"tasks":     {[]string{"tasks"}, "Úlohy (To Do) Weft ešte nesmie čítať. ", "Úlohy (To Do)" + inSettings, gs("Tasks.ReadWrite")},
	"contacts":  {[]string{"contacts"}, "Kontakty Weft ešte nesmie čítať. ", "Kontakty" + inSettings, gs("Contacts.ReadWrite")},
	"people":    {[]string{"contacts"}, "Ľudí, s ktorými píšeš, Weft ešte nesmie čítať. ", "Kontakty" + inSettings, gs("People.Read")},
	"directory": {nil, "Ľudí z firmy Weft ešte nesmie čítať. ", "", gs("User.ReadBasic.All")},
	"presence": {[]string{"presence"}, "Kto je online, Weft ešte nesmie vedieť. ", "Kto je online" + inSettings,
		gs("Presence.Read.All", "Presence.ReadWrite")},
	"channels": {[]string{"channels", "channel_read"}, "Kanály tímov Weft ešte nesmie čítať. ", "Tímy a kanály" + inSettings,
		gs("Team.ReadBasic.All", "Channel.ReadBasic.All", "ChannelMessage.Read.All", "ChannelMessage.Send", "Files.ReadWrite.All")},
}

type accessKey struct{ product, key, part string }

type scopedAccess struct {
	signin  float64
	scopes  string
	token   string
	expires float64
	refused *ApiError
}

type scopedTokens struct {
	mu   sync.Mutex
	held map[accessKey]scopedAccess
}

// partOn is an error when Karchi turned the part off.
func (b *Bridge) partOn(name string) error {
	for _, f := range partsOf[name].features {
		if !b.featureOn(f) {
			return apiErr(403, "SK.KARCHI.FEATURE_OFF", partsOf[name].off)
		}
	}
	return nil
}

// scopeTries are asked for in this order; the first Microsoft grants is used.
func (b *Bridge) scopeTries(name, tid string) [][]string {
	own := partsOf[name].scopes
	if name != "calendar" || tid == consumers || !b.featureOn("shared") {
		return [][]string{own}
	}
	return [][]string{append(append([]string{}, own...), g+"Calendars.ReadWrite.Shared"), own}
}

func (b *Bridge) scoped(product, key, name string) (string, error) {
	p := accessKey{product, key, name}
	signin := b.accounts.Signin(product, key)
	tries := b.scopeTries(name, b.accounts.TenantOf(product, key))
	asked := strings.Join(tries[0], " ")
	b.tokens.mu.Lock()
	held, ok := b.tokens.held[p]
	b.tokens.mu.Unlock()
	if ok && held.signin == signin && held.scopes == asked && held.expires > now()+60 {
		if held.refused != nil {
			return "", held.refused
		}
		return held.token, nil
	}
	keep := func(c scopedAccess) {
		c.signin, c.scopes = signin, asked
		b.tokens.mu.Lock()
		defer b.tokens.mu.Unlock()
		if b.tokens.held == nil {
			b.tokens.held = map[accessKey]scopedAccess{}
		}
		b.tokens.held[p] = c
	}
	for _, scopes := range tries {
		ans, err := b.accounts.redeem(product, key, scopes)
		if err == nil {
			token := py.Str(ans.Get("access_token"))
			keep(scopedAccess{token: token, expires: now() + float64(expiresIn(ans))})
			return token, nil
		}
		var ae *ApiError
		if !errors.As(err, &ae) || ae.Errcode != "SK.KARCHI.DENIED" {
			return "", err
		}
	}
	refused := b.needsConsent(product, key, name)
	keep(scopedAccess{refused: refused, expires: now() + 60 + refusedFor})
	return "", refused
}

func (b *Bridge) needsConsent(product, key, name string) *ApiError {
	return apiErr(403, "SK.KARCHI.NEEDS_CONSENT", partsOf[name].needs+b.needsAdmin(b.accounts.TenantOf(product, key)))
}

// partRefused: Graph's own refusal of the permission reads like the sign-in's. „Access denied“ to one thing (a
// calendar somebody shares) is not the permission's.
func (b *Bridge) partRefused(product, key, name string, err error) error {
	var ge *GraphError
	if errors.As(err, &ge) {
		if ge.Status == 401 {
			b.tokens.mu.Lock()
			delete(b.tokens.held, accessKey{product, key, name})
			b.tokens.mu.Unlock()
		}
		if ge.Status == 401 || ge.Status == 403 && ge.Code != "ErrorAccessDenied" {
			return b.needsConsent(product, key, name)
		}
	}
	return err
}

// partCall is one Graph request of a part; its error is what Weft shows, gone what it says of a thing Microsoft no
// longer has.
func (b *Bridge) partCall(product, key, name, gone, method, url string, body any, headers map[string]string) (py.Obj, error) {
	token, err := b.scoped(product, key, name)
	if err != nil {
		return nil, err
	}
	v, _, _, err := b.graphRaw(token, method, url, body, nil, headers, 30, false)
	if err == nil {
		return py.Dict(v), nil
	}
	code, text := graphFailure(b.partRefused(product, key, name, err))
	status := 502
	switch code {
	case "SK.KARCHI.NEEDS_CONSENT":
		status = 403
	case "M_NOT_FOUND":
		status, text = 404, gone
	case "SK.KARCHI.REFUSED":
		status = 400
	case "M_LIMIT_EXCEEDED":
		status, text = 429, "Microsoft teraz neprijíma, skús to o chvíľu."
	case "SK.KARCHI.UNREACHABLE":
		status = 504
	}
	return nil, apiErr(status, code, text)
}

// graphFailure is why something could not be read or done, for Weft to show.
func graphFailure(err error) (string, string) {
	var ae *ApiError
	var ge *GraphError
	var th *Throttled
	switch {
	case errors.As(err, &ae):
		return ae.Errcode, ae.Message
	case errors.As(err, &th):
		return "M_LIMIT_EXCEEDED", "Microsoft teraz obmedzuje požiadavky."
	case errors.As(err, &ge) && ge.Status == 404:
		return "M_NOT_FOUND", "Microsoft to už nemá."
	case errors.As(err, &ge):
		return "SK.KARCHI.REFUSED", "Microsoft odmietol: " + py.Runes(ge.Message, 200)
	}
	return "SK.KARCHI.UNREACHABLE", unreachable
}

type account struct{ product, key, email string }

// mailboxes are the usable accounts, one signed in to both Teams and Outlook once.
func (b *Bridge) mailboxes() []account {
	var out []account
	seen := map[string]bool{}
	for _, product := range []string{"teams", "outlook"} {
		for _, key := range b.accounts.Usable(product) {
			c := b.accounts.Get(product, key)
			if c == nil {
				continue
			}
			who := py.Str(c.Get("tid")) + "/" + py.Lower(py.Str(c.Get("oid")))
			if !seen[who] {
				seen[who] = true
				out = append(out, account{product, key, py.Or(c.Get("email"))})
			}
		}
	}
	return out
}

// eachMailbox asks every mailbox at once; what one could not give is said in its entry.
func (b *Bridge) eachMailbox(field string, read func(account) ([]any, error)) py.Obj {
	accounts := b.mailboxes()
	out := make([]any, len(accounts))
	var wg sync.WaitGroup
	for i, a := range accounts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			entry := py.Obj{{K: "product", V: a.product}, {K: "login", V: a.key}, {K: "name", V: a.email}}
			list, err := read(a)
			if err != nil {
				code, text := graphFailure(err)
				entry = append(entry, py.KV{K: "errcode", V: code}, py.KV{K: "error", V: text})
				list = []any{}
			}
			out[i] = append(entry, py.KV{K: field, V: list})
		}()
	}
	wg.Wait()
	return py.Obj{{K: "accounts", V: out}}
}

// mailboxOf is the account a request names by product and login.
func (b *Bridge) mailboxOf(body py.Obj) (account, error) {
	product, _ := body.Get("product").(string)
	key, _ := body.Get("login").(string)
	if products[product] == nil {
		return account{}, invalid("Chýba účet.")
	}
	c := b.accounts.Get(product, key)
	if c == nil {
		return account{}, noLogin()
	}
	return account{product, key, py.Or(c.Get("email"))}, nil
}
