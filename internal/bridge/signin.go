package bridge

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

const (
	noClientMsg = "Prihlásenie cez Microsoft nejde: microsoft-client.json na asuse je pokazený (treba v ňom client_id, " +
		"alebo ho zmaž a Weft sa prihlási cez Microsoft Graph Command Line Tools)."
	badClientMsg = "Microsoft nepozná appku Weft (zmazaná alebo zle nastavená registrácia v Entra). " +
		"Oprav microsoft-client.json na asuse a pripoj účet znova."
)

// Without an own Entra app (microsoft-client.json), sign-in goes through Microsoft's public app for using one's own
// Graph data, Microsoft Graph Command Line Tools: a public client for school, work and personal accounts that takes
// http://localhost. A school that allows no user consent still asks its admin, as it would for any app.
func defaultClient() py.Obj {
	return py.Obj{{K: "client_id", V: "14d82eec-204b-4c2f-b7e8-296a70dab67e"}, {K: "name", V: "Microsoft Graph Command Line Tools"}}
}

// msClient is the app sign-ins use; nil when microsoft-client.json is broken.
func (b *Bridge) msClient() py.Obj {
	raw, err := os.ReadFile(filepath.Join(b.cfg.StateDir, "microsoft-client.json"))
	if errors.Is(err, os.ErrNotExist) {
		return defaultClient()
	}
	if err != nil {
		return nil
	}
	v, err := loads(raw)
	data, ok := v.(py.Obj)
	if err != nil || !ok {
		return nil
	}
	if id, ok := data.Get("client_id").(string); ok && id != "" {
		return data
	}
	return nil
}

func (b *Bridge) clientOrDefault() py.Obj {
	if c := b.msClient(); c != nil {
		return c
	}
	return defaultClient()
}

// adminConsentURL is one page where an admin of the school or company grants Weft everything (allScopes) for every
// user there. Microsoft then sends the admin's browser to http://localhost with admin_consent=True.
func (b *Bridge) adminConsentURL(tenant string) string {
	client := b.clientOrDefault()
	if tenant == "" || tenant == consumers {
		tenant = py.Or(client.Get("tenant"))
	}
	if tenant == "" || tenant == "common" || tenant == "consumers" { // no admin consent there; the admin's sign-in picks
		tenant = "organizations"
	}
	return b.cfg.Login + "/" + tenant + "/v2.0/adminconsent?" + py.URLEncode(
		[2]string{"client_id", py.Str(client.Get("client_id"))}, [2]string{"scope", strings.Join(b.allowed(allScopes), " ")},
		[2]string{"redirect_uri", redirectURI}, [2]string{"state", "weft"})
}

func (b *Bridge) needsAdmin(tenant string) string {
	return "Správca tvojej školy alebo firmy schváli Weft pre všetkých naraz týmto odkazom: " + b.adminConsentURL(tenant)
}

var (
	notConsent  = py.MustCompile(`AADSTS(530\d\d|50105)\b`, "")
	conditional = py.MustCompile(`AADSTS530\d\d\b`, "")
)

func consentRefusal(code, description string) bool {
	if notConsent.Search(description) != nil { // Conditional Access or not assigned to the app, not consent
		return false
	}
	if code == "access_denied" || code == "consent_required" {
		return true
	}
	for _, c := range []string{"AADSTS65001", "AADSTS65004", "AADSTS90094", "AADSTS900941"} {
		if strings.Contains(description, c) {
			return true
		}
	}
	return false
}

// aadMessage is Microsoft's refusal (error and AADSTS code in its description) as what Karchi can do about it.
func (b *Bridge) aadMessage(code, description, product string) *ApiError {
	what := products[product].what
	has := func(s string) bool { return strings.Contains(description, s) }
	switch {
	case has("AADSTS65001") || has("AADSTS90094") || has("AADSTS900941"):
		return apiErr(400, "SK.KARCHI.DENIED", "Tvoja škola alebo firma nepustí Weft "+what+" bez súhlasu správcu. "+b.needsAdmin(""))
	case conditional.Search(description) != nil:
		return apiErr(400, "SK.KARCHI.DENIED", "Pravidlá tvojej školy alebo firmy (Conditional Access) Weft nepustia.")
	case has("AADSTS50105"):
		app := py.Or(b.clientOrDefault().Get("name"))
		if app == "" {
			app = "Weft"
		}
		return apiErr(400, "SK.KARCHI.DENIED", "Správca tvojej školy alebo firmy ťa k appke "+app+" nepriradil; "+
			"musí ťa pridať v Entra (Enterprise applications → "+app+" → Users and groups).")
	case code == "access_denied" || code == "consent_required":
		return apiErr(400, "SK.KARCHI.DENIED", "Microsoft prístup nepovolil; na konci treba kliknúť Accept (Prijať).")
	case code == "invalid_client" || code == "unauthorized_client" || has("AADSTS700016") || has("AADSTS7000218"):
		return apiErr(400, "SK.KARCHI.BAD_CREDENTIALS", badClientMsg)
	case code == "interaction_required":
		return apiErr(400, "SK.KARCHI.BAD_CREDENTIALS", "Microsoft chce, aby si sa prihlásil znova (napríklad nové "+
			"overenie v dvoch krokoch). Pripoj účet znova.")
	case code == "invalid_grant":
		return apiErr(400, "SK.KARCHI.BAD_CREDENTIALS", revoked)
	}
	return apiErr(504, "SK.KARCHI.UNREACHABLE", unreachable)
}

// tokenRequest asks Microsoft's token endpoint. clientID: the app a login was made with (its refresh token works only
// there), if not today's. scopes: other than the product's own (a refresh token gives any scope its sign-in consented
// to).
func (b *Bridge) tokenRequest(tenant string, fields [][2]string, product, clientID string, scopes []string) (py.Obj, error) {
	client := b.msClient()
	if clientID != "" && clientID != py.Str(py.Get(client, "client_id")) {
		client = py.Obj{{K: "client_id", V: clientID}}
	}
	if client == nil {
		return nil, apiErr(503, "SK.KARCHI.NO_CLIENT", noClientMsg)
	}
	if len(scopes) == 0 {
		scopes = products[product].scopes
	}
	data := append(append([][2]string{}, fields...), [2]string{"client_id", py.Str(client.Get("client_id"))},
		[2]string{"scope", strings.Join(scopes, " ")})
	if secret := client.Get("client_secret"); py.Truthy(secret) {
		data = append(data, [2]string{"client_secret", py.Str(secret)})
	}
	resp, err := fetch("POST", b.cfg.Login+"/"+tenant+"/oauth2/v2.0/token", []byte(py.URLEncode(data...)), nil, 20*time.Second)
	if err != nil {
		return nil, apiErr(504, "SK.KARCHI.UNREACHABLE", unreachable)
	}
	if !resp.ok() {
		v, _ := loads(resp.body)
		body := py.Dict(v) // a body that is no object reads as an empty one
		return nil, b.aadMessage(py.Or(body.Get("error")), py.Or(body.Get("error_description")), product)
	}
	v, err := loads(resp.body)
	if err != nil {
		return nil, apiErr(504, "SK.KARCHI.UNREACHABLE", unreachable)
	}
	answer, ok := v.(py.Obj)
	if !ok || !py.Truthy(answer.Get("access_token")) {
		return nil, apiErr(502, "SK.KARCHI.UNREACHABLE", unreachable)
	}
	return answer, nil
}

// claimsOf is the id token's claims. It came straight from Microsoft's token endpoint over TLS: no signature check.
func claimsOf(idToken string) py.Obj {
	parts := strings.Split(idToken, ".")
	if len(parts) < 2 {
		return py.Obj{}
	}
	payload := parts[1]
	raw, ok := py.URLSafeB64Decode(payload + strings.Repeat("=", (4-len(payload)%4)%4))
	if !ok {
		return py.Obj{}
	}
	v, err := loads(raw)
	if err != nil {
		return py.Obj{}
	}
	return py.Dict(v)
}

// process is a sign-in in progress; older ones than processTTL are forgotten.
func (b *Bridge) process(id string) (*signinProcess, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := now()
	for k, v := range b.processes {
		if t-v.created > processTTL {
			delete(b.processes, k)
		}
	}
	found, ok := b.processes[id]
	if !ok {
		return nil, apiErr(404, "SK.KARCHI.EXPIRED", "Prihlásenie vypršalo.")
	}
	return found, nil
}

// signinScopes is everything at once, unless such a sign-in was just refused or left unfinished (baseOnly) and Karchi
// did not ask for everything himself (full: Settings → „Povoliť vybrané“).
func (b *Bridge) signinScopes(product string, client py.Obj, full bool) []string {
	b.mu.Lock()
	since := b.baseOnly[product]
	b.mu.Unlock()
	if !full && now()-since < baseOnlySecs {
		return products[product].scopes
	}
	return b.allUserScopes(product, client)
}

func (b *Bridge) allUserScopes(product string, client py.Obj) []string {
	spec := products[product]
	tenant := py.Or(client.Get("tenant"))
	if tenant == "" {
		tenant = "common"
	}
	if product == "teams" || tenant != "common" && tenant != "consumers" {
		return b.allowed(unique(spec.scopes, userScopes))
	}
	return b.allowed(append(append([]string{}, spec.scopes...), spec.extra...))
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func randHex(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

func b64url(raw []byte) string { return base64.RawURLEncoding.EncodeToString(raw) }

func (b *Bridge) startLogin(product string, full bool) (py.Obj, error) {
	client := b.msClient()
	if client == nil {
		return nil, apiErr(503, "SK.KARCHI.NO_CLIENT", noClientMsg)
	}
	processID := randHex(16)
	secret := make([]byte, 48)
	_, _ = rand.Read(secret)
	verifier := b64url(secret)
	scopes := b.signinScopes(product, client, full)
	spec := products[product]
	extras := !equal(scopes, spec.scopes)
	b.mu.Lock()
	b.processes[processID] = &signinProcess{created: now(), verifier: verifier, product: product, extras: extras}
	b.mu.Unlock()
	tenant := py.Or(client.Get("tenant"))
	if tenant == "" {
		tenant = spec.tenant
	}
	challenge := sha256.Sum256([]byte(verifier))
	url := b.cfg.Login + "/" + tenant + "/oauth2/v2.0/authorize?" + py.URLEncode(
		[2]string{"client_id", py.Str(client.Get("client_id"))},
		[2]string{"response_type", "code"},
		[2]string{"redirect_uri", redirectURI},
		[2]string{"response_mode", "query"},
		[2]string{"scope", strings.Join(scopes, " ")},
		[2]string{"state", processID},
		[2]string{"prompt", "select_account"},
		[2]string{"code_challenge", b64url(challenge[:])},
		[2]string{"code_challenge_method", "S256"},
	)
	school := ""
	if product == "teams" {
		school = " Prihlás sa školským alebo pracovným účtom; osobné konto Teams Microsoft cudzím appkám nesprístupní."
	}
	more := ""
	if extras {
		more = " Ak Microsoft chce schválenie správcu a ďalej ťa nepustí, klikni tu Zrušiť a pripoj účet znova: Weft vtedy " +
			"pýta len to, čo treba na poštu a chaty."
	} else if !equal(b.allUserScopes(product, client), scopes) {
		more = " Weft teraz pýta len to, čo treba na poštu a chaty; ostatné funkcie pridá prihlásenie (Znova prihlásiť) " +
			"po hodine alebo súhlas správcu."
	}
	return py.Obj{
		{K: "login_id", V: processID},
		{K: "type", V: "user_input"},
		{K: "step_id", V: stepID},
		{K: "instructions", V: "Otvor Microsoft, vyber účet a povoľ Weftu prístup " + spec.what + "." + school + " Prehliadač potom " +
			"ukáže, že sa stránka nedá načítať; to je v poriadku. Skopíruj celú adresu z jeho riadku a vlož ju sem." + more},
		{K: "sk.karchi.open_url", V: url},
		{K: "sk.karchi.open_label", V: "Otvoriť Microsoft"},
		{K: "user_input", V: py.Obj{{K: "fields", V: []any{py.Obj{{K: "type", V: "text"}, {K: "id", V: "redirect"},
			{K: "name", V: "Adresa stránky, ktorá sa nenačítala"}}}}}},
	}, nil
}

var (
	spaces = py.MustCompile(`\s+`, "")
	oidRe  = py.MustCompile(`[A-Za-z0-9-]{8,64}`, "")
)

func (b *Bridge) submitLogin(product, processID string, found *signinProcess, body py.Obj) (py.Obj, error) {
	pasted := spaces.SubStr(py.Or(body.Get("redirect")), "")
	rest := pasted
	if _, after, ok := strings.Cut(pasted, "?"); ok {
		rest = after
	}
	rest, _, _ = strings.Cut(rest, "#")
	query := py.ParseQS(rest)
	code, state := query["code"], query["state"]
	if state != "" && state != processID {
		return nil, invalid("Táto adresa patrí k staršiemu pokusu. Vlož adresu z poslednej " +
			"karty Microsoftu, alebo klikni znova Otvoriť Microsoft.")
	}
	if e, ok := query["error"]; ok {
		description := query["error_description"]
		if found.extras && consentRefusal(e, description) {
			b.mu.Lock()
			b.baseOnly[product] = now()
			b.mu.Unlock()
			return nil, apiErr(400, "SK.KARCHI.DENIED", "Microsoft nedal Weftu všetko, čo pýtal (napríklad čaká na súhlas "+
				"správcu). Ďalšie prihlásenie pýta len to, čo už smie. "+b.needsAdmin(""))
		}
		return nil, b.aadMessage(e, description, product)
	}
	if code == "" || state == "" {
		return nil, invalid("Toto nie je celá adresa od Microsoftu. Skopíruj celý riadok " +
			"adresy, začína http://localhost.")
	}
	client := b.msClient()
	tenant := py.Or(py.Get(client, "tenant"))
	if tenant == "" {
		tenant = products[product].tenant
	}
	token, err := b.tokenRequest(tenant, [][2]string{{"grant_type", "authorization_code"}, {"code", code},
		{"redirect_uri", redirectURI}, {"code_verifier", found.verifier}}, product, "", nil)
	if err != nil {
		var ae *ApiError
		if errors.As(err, &ae) {
			if ae.Message == revoked { // invalid_grant here: the code was used already or is too old
				ae.Message = "Tento kód od Microsoftu už neplatí."
			} else if ae.Errcode == "SK.KARCHI.DENIED" && found.extras && strings.Contains(ae.Message, "bez súhlasu správcu") {
				b.mu.Lock()
				b.baseOnly[product] = now()
				b.mu.Unlock()
				ae.Message += " Weft sa teraz pripojí len k tomu, čo už smie."
			}
		}
		return nil, err
	}
	granted := map[string]bool{}
	for _, s := range py.Split(py.Str(orDefault(token.Get("scope"), ""))) {
		granted[py.Lower(s[strings.LastIndex(s, "/")+1:])] = true
	}
	spec := products[product]
	if !granted[py.Lower(spec.needs)] {
		return nil, apiErr(400, "SK.KARCHI.DENIED", "Microsoft nedal Weftu prístup "+spec.what+".")
	}
	if !py.Truthy(token.Get("refresh_token")) {
		return nil, apiErr(502, "SK.KARCHI.UNREACHABLE", "Microsoft neposlal trvalý prístup.")
	}
	claims := claimsOf(py.Or(token.Get("id_token")))
	if product == "teams" && claims.Get("tid") == consumers {
		return nil, apiErr(400, "SK.KARCHI.DENIED", "Toto je osobný účet Microsoft. Teams sa dá pripojiť len školským "+
			"alebo pracovným účtom.")
	}
	access := py.Str(token.Get("access_token"))
	v, _, _, err := b.graphRaw(access, "GET", "/me?$select=id,displayName,mail,userPrincipalName", nil, nil, nil, 0, false)
	if err == nil && product == "teams" {
		_, _, _, err = b.graphRaw(access, "GET", "/me/chats?$top=1", nil, nil, nil, 0, false)
	}
	var ge *GraphError
	var th *Throttled
	switch {
	case errors.As(err, &ge):
		return nil, apiErr(400, "SK.KARCHI.DENIED", "Microsoft prihlásenie prijal, ale "+spec.name+
			" prístup odmietol ("+itoa(ge.Status)+" "+ge.Code+").")
	case errors.As(err, &th):
		return nil, apiErr(503, "SK.KARCHI.UNREACHABLE", unreachable)
	case err != nil:
		return nil, err
	}
	me := py.Dict(v)
	oid := firstOr(me.Get("id"), claims.Get("oid"))
	if oidRe.FullMatch(oid) == nil {
		return nil, apiErr(502, "SK.KARCHI.UNREACHABLE", "Microsoft neposlal, kto si.")
	}
	email := firstOr(me.Get("mail"), claims.Get("email"), claims.Get("preferred_username"), me.Get("userPrincipalName"), oid)
	creds := py.Obj{{K: "email", V: email}, {K: "name", V: firstOr(me.Get("displayName"), claims.Get("name"), email)},
		{K: "oid", V: oid}, {K: "tid", V: py.Or(claims.Get("tid"))}, {K: "refresh_token", V: token.Get("refresh_token")},
		{K: "client", V: orDefault(py.Get(client, "client_id"), "")}}
	key := py.Lower(oid)
	b.accounts.Put(product, key, creds, access2(access, expiresIn(token)))
	b.mu.Lock()
	delete(b.processes, processID)
	b.mu.Unlock()
	b.log("connected a " + product + " account")
	if product == "teams" {
		wake(b.teams.wake)
	} else {
		wake(b.mailWake)
	}
	return py.Obj{{K: "login_id", V: processID}, {K: "type", V: "complete"}, {K: "step_id", V: "sk.karchi.microsoft.complete"},
		{K: "instructions", V: "Pripojené: " + email}, {K: "complete", V: py.Obj{{K: "user_login_id", V: key}}}}, nil
}

func access2(token string, expires int64) access { return access{token, now() + float64(expires)} }

// firstOr is str(a or b or … or ""): the first truthy value as text.
func firstOr(vs ...any) string {
	for _, v := range vs {
		if py.Truthy(v) {
			return py.Str(v)
		}
	}
	return ""
}

func itoa(n int) string { return strconv.Itoa(n) }
