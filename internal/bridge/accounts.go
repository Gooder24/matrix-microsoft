package bridge

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

var revoked = "Microsoft prístup pre Weft zrušil alebo vypršal. Pripoj účet znova."

type pk struct{ product, key string }

type state struct{ event, message string }

type access struct {
	token   string
	expires float64
}

// Accounts are the stored logins by product and Entra object id (refresh token, file mode 600) and their last known
// state. Microsoft hands out a new refresh token with every access token; this is its only writer.
type Accounts struct {
	b          *Bridge
	mu         sync.Mutex
	wake       chan struct{}
	creds      py.Obj // product -> key -> login, in the file's order
	state      map[pk]state
	failures   map[pk][2]float64 // count, since
	nextAt     map[pk]float64
	access     map[pk]access
	refreshing map[pk]*sync.Mutex
}

func (b *Bridge) newAccounts() *Accounts {
	a := &Accounts{b: b, wake: make(chan struct{}, 1), state: map[pk]state{}, failures: map[pk][2]float64{},
		nextAt: map[pk]float64{}, access: map[pk]access{}, refreshing: map[pk]*sync.Mutex{}}
	a.creds = b.loadAccounts()
	for _, p := range a.creds {
		for _, l := range py.Dict(p.V) {
			a.state[pk{p.K, l.K}] = state{"CONNECTING", ""}
		}
	}
	return a
}

func (b *Bridge) accountsFile() string { return filepath.Join(b.cfg.StateDir, "accounts.json") }

func (b *Bridge) loadAccounts() py.Obj {
	path := b.accountsFile()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return py.Obj{}
	}
	if err == nil {
		if v, err := loads(raw); err == nil {
			if data, ok := v.(py.Obj); ok && validAccounts(data) {
				return data
			}
		}
	}
	aside := filepath.Join(filepath.Dir(path), fmt.Sprintf("accounts.json.bad-%d", int64(now())))
	if err := os.Rename(path, aside); err != nil {
		panic(err)
	}
	b.log(fmt.Sprintf("unreadable accounts file moved to %s; starting without logins", filepath.Base(aside)))
	return py.Obj{}
}

func validAccounts(data py.Obj) bool {
	for _, p := range data {
		if products[p.K] == nil {
			return false
		}
		logins, ok := p.V.(py.Obj)
		if !ok {
			return false
		}
		for _, l := range logins {
			c, ok := l.V.(py.Obj)
			if !ok || !py.Truthy(c.Get("refresh_token")) || !py.Truthy(c.Get("email")) {
				return false
			}
		}
	}
	return true
}

// save writes the logins through a temporary file of mode 600 (the caller holds mu).
func (a *Accounts) save() {
	path := a.b.accountsFile()
	tmp := strings.TrimSuffix(path, ".json") + ".tmp"
	os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err == nil {
		_, err = f.Write(py.Marshal(a.creds))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		panic(err) // as Python's OSError: the request that changed a login fails
	}
}

func (a *Accounts) logins(product string) py.Obj { return py.Dict(a.creds.Get(product)) }

// login is the stored login, or nil (the caller holds mu).
func (a *Accounts) login(product, key string) py.Obj {
	if c, ok := a.logins(product).Get(key).(py.Obj); ok {
		return c
	}
	return nil
}

func clone(o py.Obj) py.Obj {
	if o == nil {
		return nil
	}
	return append(py.Obj{}, o...)
}

// Get is a copy of one login, nil when there is none.
func (a *Accounts) Get(product, key string) py.Obj {
	a.mu.Lock()
	defer a.mu.Unlock()
	return clone(a.login(product, key))
}

func added(c py.Obj) float64 { return num(c.Get("added")) }

// num is a JSON number as a float (0 for anything else).
func num(v any) float64 {
	switch x := v.(type) {
	case int64:
		return float64(x)
	case float64:
		return x
	case bool:
		if x {
			return 1
		}
	}
	return 0
}

// sortedKeys orders logins by when they were added (a stable sort, as Python's).
func (a *Accounts) sortedKeys(product string) []string {
	logins := a.logins(product)
	keys := make([]string, len(logins))
	for i, l := range logins {
		keys[i] = l.K
	}
	sort.SliceStable(keys, func(i, j int) bool {
		return added(py.Dict(logins.Get(keys[i]))) < added(py.Dict(logins.Get(keys[j])))
	})
	return keys
}

// Usable are the logins not waiting for Karchi, oldest first.
func (a *Accounts) Usable(product string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, k := range a.sortedKeys(product) {
		if a.state[pk{product, k}].event != "BAD_CREDENTIALS" {
			out = append(out, k)
		}
	}
	return out
}

// TenantOf is the login's tenant id, "" when unknown.
func (a *Accounts) TenantOf(product, key string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return py.Or(py.Get(a.login(product, key), "tid"))
}

// View is whoami's logins.
func (a *Accounts) View(product string) []py.Obj {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []py.Obj
	for _, k := range a.sortedKeys(product) {
		c := a.login(product, k)
		st, ok := a.state[pk{product, k}]
		if !ok {
			st = state{"CONNECTING", ""}
		}
		email := c.Get("email")
		name := c.Get("name")
		if !py.Truthy(name) {
			name = email
		}
		out = append(out, py.Obj{{K: "id", V: k}, {K: "name", V: email},
			{K: "state", V: py.Obj{{K: "state_event", V: st.event}, {K: "message", V: st.message}}},
			{K: "profile", V: py.Obj{{K: "email", V: email}, {K: "name", V: name}}}})
	}
	return out
}

// Put stores a new sign-in.
func (a *Accounts) Put(product, key string, creds py.Obj, acc access) {
	a.mu.Lock()
	logins := a.logins(product)
	old := py.Dict(logins.Get(key))
	add := old.Get("added")
	if !py.Truthy(add) {
		add = now()
	}
	c := append(clone(creds), py.KV{K: "added", V: add}, py.KV{K: "signed_in", V: now()})
	c = dedupe(c)
	if !a.creds.Has(product) {
		a.creds = append(a.creds, py.KV{K: product, V: py.Obj{}})
		logins = py.Obj{}
	}
	a.creds = a.creds.Set(product, logins.Set(key, c))
	p := pk{product, key}
	a.state[p] = state{"CONNECTED", ""}
	delete(a.failures, p)
	a.nextAt[p] = now() + float64(a.b.cfg.CheckSeconds)
	a.access[p] = acc
	a.save()
	a.mu.Unlock()
	a.Wake()
}

// dedupe is {**creds, "added": …, "signed_in": …}: a key given again keeps its first place and its last value.
func dedupe(o py.Obj) py.Obj {
	var out py.Obj
	for _, kv := range o {
		out = out.Set(kv.K, kv.V)
	}
	return out
}

// Wake makes the checker look now.
func (a *Accounts) Wake() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// Remove drops a login; false when there was none.
func (a *Accounts) Remove(product, key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	logins := a.logins(product)
	if !logins.Has(key) {
		return false
	}
	var rest py.Obj
	for _, l := range logins {
		if l.K != key {
			rest = append(rest, l)
		}
	}
	if rest == nil {
		rest = py.Obj{}
	}
	a.creds = a.creds.Set(product, rest)
	p := pk{product, key}
	delete(a.state, p)
	delete(a.failures, p)
	delete(a.nextAt, p)
	delete(a.access, p)
	a.save()
	return true
}

func signinOf(c py.Obj) float64 {
	if v := c.Get("signed_in"); py.Truthy(v) {
		return num(v)
	}
	return num(c.Get("added"))
}

// Signin is which sign-in a login is now.
func (a *Accounts) Signin(product, key string) float64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return signinOf(a.login(product, key))
}

// mark: a refusal that waits for Karchi (revoked login, missing client) stops sign-ins until he reconnects, only for
// the sign-in that was refused.
func (a *Accounts) mark(product, key string, err *ApiError, signin float64) {
	if !needsKarchi[err.Errcode] {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if live := a.login(product, key); live != nil && signinOf(live) == signin {
		a.state[pk{product, key}] = state{"BAD_CREDENTIALS", err.Message}
	}
}

func (a *Accounts) lockFor(p pk) *sync.Mutex {
	a.mu.Lock()
	defer a.mu.Unlock()
	l, ok := a.refreshing[p]
	if !ok {
		l = &sync.Mutex{}
		a.refreshing[p] = l
	}
	return l
}

func noLogin() *ApiError { return apiErr(404, "SK.KARCHI.NO_LOGIN", "Tento účet tu už nie je.") }

func tenantFor(product string, c py.Obj) string {
	if py.Str(c.Get("tid")) == consumers && c.Get("tid") != nil {
		return "consumers"
	}
	if t := py.Or(c.Get("tid")); t != "" {
		return t
	}
	return products[product].tenant
}

// Token is an access token for the login, renewed with its refresh token when it has less than a minute left.
func (a *Accounts) Token(product, key string, force bool) (string, error) {
	p := pk{product, key}
	l := a.lockFor(p)
	l.Lock()
	defer l.Unlock()
	a.mu.Lock()
	cached, haveCache := a.access[p]
	creds := clone(a.login(product, key))
	st := a.state[p]
	a.mu.Unlock()
	if creds == nil {
		return "", noLogin()
	}
	if st.event == "BAD_CREDENTIALS" {
		msg := st.message
		if msg == "" {
			msg = revoked
		}
		return "", apiErr(401, "SK.KARCHI.BAD_CREDENTIALS", msg)
	}
	if haveCache && !force && cached.expires > now()+60 {
		return cached.token, nil
	}
	answer, err := a.b.tokenRequest(tenantFor(product, creds), [][2]string{{"grant_type", "refresh_token"},
		{"refresh_token", py.Str(creds.Get("refresh_token"))}}, product, py.Or(creds.Get("client")), nil)
	if err != nil {
		var ae *ApiError
		if errors.As(err, &ae) {
			a.mark(product, key, ae, signinOf(creds))
			a.mu.Lock()
			gone := a.login(product, key) == nil
			a.mu.Unlock()
			if gone {
				return "", noLogin()
			}
		}
		return "", err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	live := a.login(product, key)
	if live == nil {
		return "", noLogin()
	}
	if signinOf(live) != signinOf(creds) { // signed in again while this refresh ran
		if fresh, ok := a.access[p]; ok {
			return fresh.token, nil
		}
		return "", apiErr(503, "SK.KARCHI.RETRY", "Účet sa práve znova pripojil, skús to o chvíľu.")
	}
	if rt := answer.Get("refresh_token"); py.Truthy(rt) {
		a.setLogin(product, key, live.Set("refresh_token", rt))
		a.save()
	}
	tok := py.Str(answer.Get("access_token"))
	a.access[p] = access{tok, now() + float64(expiresIn(answer))}
	return tok, nil
}

func (a *Accounts) setLogin(product, key string, c py.Obj) {
	a.creds = a.creds.Set(product, a.logins(product).Set(key, c))
}

// expiresIn is int(answer.get("expires_in") or 3600).
func expiresIn(answer py.Obj) int64 {
	v := answer.Get("expires_in")
	if !py.Truthy(v) {
		return 3600
	}
	switch x := v.(type) {
	case int64:
		return x
	case float64:
		return int64(x)
	case string:
		if n, ok := py.Int(py.Strip(x)); ok {
			return n
		}
	}
	return 3600
}

// ScopedToken is an access token for scopes beyond the product's own (a meeting's calendar). A refusal leaves the
// login as it is.
func (a *Accounts) ScopedToken(product, key string, scopes []string) (string, error) {
	ans, err := a.redeem(product, key, scopes)
	if err != nil {
		return "", err
	}
	return py.Str(ans.Get("access_token")), nil
}

// Consented are the Graph permissions this login's app may use now, without the Graph prefix.
func (a *Accounts) Consented(product, key string) (map[string]bool, error) {
	ans, err := a.redeem(product, key, []string{g + ".default", "offline_access"})
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, s := range py.Split(py.Str(orDefault(ans.Get("scope"), ""))) {
		if strings.HasPrefix(s, g) {
			out[s[strings.LastIndex(s, "/")+1:]] = true
		}
	}
	return out, nil
}

func orDefault(v any, def any) any {
	if v == nil {
		return def
	}
	return v
}

func (a *Accounts) redeem(product, key string, scopes []string) (py.Obj, error) {
	p := pk{product, key}
	l := a.lockFor(p)
	l.Lock()
	defer l.Unlock()
	a.mu.Lock()
	creds := clone(a.login(product, key))
	a.mu.Unlock()
	if creds == nil {
		return nil, noLogin()
	}
	answer, err := a.b.tokenRequest(tenantFor(product, creds), [][2]string{{"grant_type", "refresh_token"},
		{"refresh_token", py.Str(creds.Get("refresh_token"))}}, product, py.Or(creds.Get("client")), scopes)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if live := a.login(product, key); live != nil && signinOf(live) == signinOf(creds) && py.Truthy(answer.Get("refresh_token")) {
		a.setLogin(product, key, live.Set("refresh_token", answer.Get("refresh_token")))
		a.save()
	}
	return answer, nil
}

// call is one Graph request's options.
type call struct {
	body    any
	data    []byte
	headers map[string]string
	timeout int
	raw     bool
}

// Graph is Graph as this login; an expired access token is renewed once.
func (a *Accounts) Graph(product, key, method, url string, c call) (any, []byte, string, error) {
	signin := a.Signin(product, key)
	tok, err := a.Token(product, key, false)
	if err != nil {
		return nil, nil, "", err
	}
	v, raw, kind, err := a.b.graphRaw(tok, method, url, c.body, c.data, c.headers, c.timeout, c.raw)
	var ge *GraphError
	if !errors.As(err, &ge) || ge.Status != 401 {
		return v, raw, kind, err
	}
	if tok, err = a.Token(product, key, true); err != nil {
		return nil, nil, "", err
	}
	v, raw, kind, err = a.b.graphRaw(tok, method, url, c.body, c.data, c.headers, c.timeout, c.raw)
	if errors.As(err, &ge) && ge.Status == 401 {
		failed := apiErr(401, "SK.KARCHI.BAD_CREDENTIALS", revoked)
		a.mark(product, key, failed, signin)
		return nil, nil, "", failed
	}
	return v, raw, kind, err
}

// GraphObj is Graph returning a JSON object (anything else counts as an empty one).
func (a *Accounts) GraphObj(product, key, method, url string, c call) (py.Obj, error) {
	v, _, _, err := a.Graph(product, key, method, url, c)
	if err != nil {
		return nil, err
	}
	return py.Dict(v), nil
}

// checkDue looks at the logins whose time has come; returns how long until the next.
func (a *Accounts) checkDue() float64 {
	t := now()
	a.mu.Lock()
	var todo []pk
	for _, p := range a.creds {
		for _, l := range py.Dict(p.V) {
			k := pk{p.K, l.K}
			if a.state[k].event != "BAD_CREDENTIALS" && a.nextAt[k] <= t {
				todo = append(todo, k)
			}
		}
	}
	a.mu.Unlock()
	for _, p := range todo {
		creds := a.Get(p.product, p.key)
		var result *state
		_, err := a.GraphObj(p.product, p.key, "GET", "/me?$select=id", call{})
		var ae *ApiError
		var ge *GraphError
		var th *Throttled
		switch {
		case err == nil:
			result = &state{"CONNECTED", ""}
		case errors.As(err, &ae):
			if needsKarchi[ae.Errcode] {
				result = &state{"BAD_CREDENTIALS", ae.Message}
			}
		case errors.As(err, &ge), errors.As(err, &th):
		default:
			a.b.log("check failed: " + kindOf(err))
		}
		a.mu.Lock()
		if signinOf(a.login(p.product, p.key)) != signinOf(creds) {
			a.mu.Unlock()
			continue
		}
		if result == nil {
			f, ok := a.failures[p]
			if !ok {
				f = [2]float64{0, now()}
			}
			a.failures[p] = [2]float64{f[0] + 1, f[1]}
			wait := float64(a.b.cfg.RetrySeconds) * pow2(f[0])
			a.nextAt[p] = now() + min(wait, float64(a.b.cfg.CheckSeconds))
			if f[0]+1 >= transientLimit {
				a.state[p] = state{"TRANSIENT_DISCONNECT", "Microsoft neodpovedá od " + time.Unix(int64(f[1]), 0).Format("15:04") + "."}
			}
		} else {
			delete(a.failures, p)
			a.nextAt[p] = now() + float64(a.b.cfg.CheckSeconds)
			a.state[p] = *result
		}
		a.mu.Unlock()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	due := now() + float64(a.b.cfg.CheckSeconds)
	first := true
	for _, p := range a.creds {
		for _, l := range py.Dict(p.V) {
			k := pk{p.K, l.K}
			if a.state[k].event != "BAD_CREDENTIALS" {
				if first || a.nextAt[k] < due {
					due = a.nextAt[k]
				}
				first = false
			}
		}
	}
	return max(1.0, due-now())
}

func pow2(n float64) float64 {
	out := 1.0
	for i := 0; i < int(n); i++ {
		out *= 2
	}
	return out
}

// Run checks each login every CHECK_SECONDS (sooner after a failure).
func (a *Accounts) Run() {
	for {
		wait := float64(a.b.cfg.CheckSeconds)
		func() {
			defer func() {
				if r := recover(); r != nil {
					a.b.log(fmt.Sprintf("check failed: %v", r))
				}
			}()
			wait = a.checkDue()
		}()
		select {
		case <-a.wake:
		case <-time.After(time.Duration(min(wait, float64(a.b.cfg.CheckSeconds)) * float64(time.Second))):
		}
	}
}
