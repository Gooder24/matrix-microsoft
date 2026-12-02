package bridge

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// asToken reads a key of an appservice registration (as_token, hs_token).
func asToken(path, key string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	m := py.MustCompile(`^`+key+`:\s*['"]?([^'"\s]+)`, "m").Search(string(raw))
	if m == nil {
		return "", fmt.Errorf("no %s in %s", key, path)
	}
	return m.G(1), nil
}

// matrix calls the homeserver's client API as the bridge bot (user), a ghost or Karchi (his double puppet); user ""
// is the appservice itself. Its answer is the JSON it gave; a refusal is a MatrixError.
func (b *Bridge) matrix(method, path string, body any, user string, query ...[2]string) (py.Obj, error) {
	var params [][2]string
	if user != "" {
		params = append(params, [2]string{"user_id", user})
	}
	params = append(params, query...)
	url := b.cfg.Homeserver + "/_matrix/client/v3" + path
	if len(params) > 0 {
		url += "?" + py.URLEncode(params...)
	}
	var data []byte
	if body != nil {
		data = py.Marshal(body)
	}
	token := b.asTok
	if user == b.cfg.Admin {
		token = b.puppetTok
	}
	resp, err := fetch(method, url, data, map[string]string{"Authorization": "Bearer " + token, "Content-Type": "application/json"},
		60*time.Second)
	if err != nil {
		return nil, err
	}
	if !resp.ok() {
		raw := resp.body
		if len(raw) == 0 {
			raw = []byte("{}")
		}
		v, _ := loads(raw)
		d := py.Dict(v)
		return nil, &MatrixError{resp.status, py.Str(orDefault(d.Get("errcode"), "")), py.Str(orDefault(d.Get("error"), ""))}
	}
	v, err := loads(resp.body)
	if err != nil {
		return nil, err
	}
	return py.Dict(v), nil
}

// matrixUpload puts a file on the homeserver as the bridge bot; its mxc:// address.
func (b *Bridge) matrixUpload(data []byte, name, kind string) (string, error) {
	resp, err := fetch("POST", b.cfg.Homeserver+"/_matrix/media/v3/upload?filename="+q(name)+"&user_id="+q(b.bot), data,
		map[string]string{"Authorization": "Bearer " + b.asTok, "Content-Type": kind}, 120*time.Second)
	if err != nil {
		return "", err
	}
	if !resp.ok() {
		return "", &PyError{"HTTPError", fmt.Sprintf("HTTP Error %d", resp.status)}
	}
	v, err := loads(resp.body)
	if err != nil {
		return "", err
	}
	uri, ok := py.Dict(v).Get("content_uri").(string)
	if !ok {
		return "", &PyError{"KeyError", "'content_uri'"}
	}
	return uri, nil
}

var mxcRe = py.MustCompile(`mxc://([^/]+)/([A-Za-z0-9_-]+)`, "")

// homeserverFile is a file in Weft: with Karchi's token (a mail from the Accounts API) or, token nil, as the bridge
// bot (a Teams room).
func (b *Bridge) homeserverFile(mxc string, token *string, limit int, tooLargeMsg string) ([]byte, error) {
	m := mxcRe.FullMatch(mxc)
	if m == nil {
		return nil, invalid("Príloha nemá platnú adresu.")
	}
	url := b.cfg.Homeserver + "/_matrix/client/v1/media/download/" + m.G(1) + "/" + m.G(2)
	auth := b.asTok
	if token == nil {
		url += "?user_id=" + q(b.bot)
	} else if *token != "" {
		auth = *token
	}
	failed := apiErr(502, "SK.KARCHI.UNREACHABLE", "Prílohu sa nepodarilo načítať. Skús to znova.")
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, failed
	}
	req.Header.Set("User-Agent", "Python-urllib/3.13")
	req.Header.Set("Authorization", "Bearer "+auth)
	resp, err := client(120 * time.Second).Do(req)
	if err != nil {
		return nil, failed
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, failed // urllib's HTTPError is an OSError too
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return nil, failed
	}
	if len(data) > limit {
		return nil, apiErr(413, "SK.KARCHI.TOO_LARGE", tooLargeMsg)
	}
	return data, nil
}

// isMatrix says whether err is the homeserver's refusal with one of these errcodes.
func isMatrix(err error, codes ...string) bool {
	var me *MatrixError
	if !errors.As(err, &me) {
		return false
	}
	for _, c := range codes {
		if me.Errcode == c {
			return true
		}
	}
	return len(codes) == 0
}
