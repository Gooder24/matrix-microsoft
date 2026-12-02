package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Gooder24/matrix-microsoft/internal/py"
)

// ApiError is an answer of the provisioning API: its status, errcode and Slovak message.
type ApiError struct {
	Status           int
	Errcode, Message string
}

func (e *ApiError) Error() string { return e.Message }

func apiErr(status int, errcode, message string) *ApiError {
	return &ApiError{status, errcode, message}
}

// GraphError is Graph's refusal: its status and the code and message of its error object.
type GraphError struct {
	Status        int
	Code, Message string
}

func (e *GraphError) Error() string { return fmt.Sprintf("%d %s %s", e.Status, e.Code, e.Message) }

// Throttled is Graph's 429, 503 or 504 with how long to wait (Retry-After, else 30 s).
type Throttled struct{ Seconds float64 }

func (e *Throttled) Error() string { return fmt.Sprintf("throttled for %gs", e.Seconds) }

// MatrixError is the homeserver's refusal.
type MatrixError struct {
	Status           int
	Errcode, Message string
}

func (e *MatrixError) Error() string { return fmt.Sprintf("%d %s %s", e.Status, e.Errcode, e.Message) }

// PyError is any other exception the Python bridge would have raised, by its kind (ValueError, KeyError…).
type PyError struct{ Kind, Text string }

func (e *PyError) Error() string { return e.Kind + ": " + e.Text }

// kindOf is type(err).__name__ for the journal.
func kindOf(err error) string {
	var (
		a *ApiError
		g *GraphError
		t *Throttled
		m *MatrixError
		p *PyError
	)
	switch {
	case errors.As(err, &a):
		return "ApiError"
	case errors.As(err, &g):
		return "GraphError"
	case errors.As(err, &t):
		return "Throttled"
	case errors.As(err, &m):
		return "MatrixError"
	case errors.As(err, &p):
		return p.Kind
	case errors.Is(err, context.DeadlineExceeded), isTimeout(err):
		return "TimeoutError"
	}
	return "URLError"
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// response is what urllib gave: a 2xx answer's body, or an HTTPError (any other status) with its body.
type response struct {
	status int
	header http.Header
	body   []byte
}

// deadlineConn is a socket with Python's timeout: each read and write may take at most this long.
type deadlineConn struct {
	net.Conn
	timeout time.Duration
}

func (c *deadlineConn) Read(b []byte) (int, error) {
	_ = c.Conn.SetDeadline(time.Now().Add(c.timeout))
	return c.Conn.Read(b)
}

func (c *deadlineConn) Write(b []byte) (int, error) {
	_ = c.Conn.SetDeadline(time.Now().Add(c.timeout))
	return c.Conn.Write(b)
}

var (
	clientsMu sync.Mutex
	clients   = map[time.Duration]*http.Client{}
)

// client is urllib's opener for one timeout: redirects followed as urllib follows them (GET and HEAD any of 301,
// 302, 303, 307, 308; POST 301 to 303 as a GET; others none, so the 3xx is the error).
func client(timeout time.Duration) *http.Client {
	clientsMu.Lock()
	defer clientsMu.Unlock()
	if c, ok := clients[timeout]; ok {
		return c
	}
	dialer := &net.Dialer{Timeout: timeout}
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &deadlineConn{conn, timeout}, nil
		},
		TLSHandshakeTimeout: timeout,
		DisableCompression:  true,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     30 * time.Second,
	}
	c := &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 10 {
			return errors.New("redirect error that would lead to an infinite loop")
		}
		code, method := req.Response.StatusCode, via[len(via)-1].Method
		if method == "GET" || method == "HEAD" || method == "POST" && code != 307 && code != 308 {
			return nil
		}
		return http.ErrUseLastResponse
	}}
	clients[timeout] = c
	return c
}

// fetch is one urllib request. A network failure is an error; any answer is a response.
func fetch(method, url string, body []byte, head map[string]string, timeout time.Duration) (*response, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		return nil, &PyError{"ValueError", "unknown url type"}
	}
	if body == nil && (method == "POST" || method == "PUT" || method == "PATCH") {
		req.ContentLength = 0
	}
	req.Header.Set("User-Agent", "Python-urllib/3.13")
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range head {
		req.Header.Set(k, v)
	}
	if v, ok := head["Content-Length"]; ok {
		var n int64
		fmt.Sscan(v, &n)
		req.ContentLength = n
	}
	resp, err := client(timeout).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return &response{resp.StatusCode, resp.Header, data}, nil
}

func (r *response) ok() bool { return r.status >= 200 && r.status < 300 }

// loads is json.loads of a body: UTF-8 (a BOM allowed), anything else a ValueError.
func loads(b []byte) (any, error) {
	if !utf8.Valid(b) {
		return nil, &PyError{"UnicodeDecodeError", "not UTF-8"}
	}
	v, err := py.Decode(b)
	if err != nil {
		return nil, &PyError{"JSONDecodeError", err.Error()}
	}
	return v, nil
}

// asciiStrip is bytes.strip().
func asciiStrip(b []byte) []byte { return bytes.Trim(b, " \t\n\r\x0b\x0c") }

var unreachable = "Microsoft neodpovedá. Skús to o chvíľu."

// graphRaw is one Graph request. A URL outside Graph never gets the token (upload sessions sign their own links).
// raw: the body and its Content-Type instead of JSON. body: sent as JSON; data: sent as it is.
func (b *Bridge) graphRaw(access, method, url string, body any, data []byte, headers map[string]string, timeout int, raw bool) (any, []byte, string, error) {
	if !strings.HasPrefix(url, "http") {
		url = b.cfg.Graph + url
	}
	head := map[string]string{}
	for k, v := range headers {
		head[k] = v
	}
	if access != "" && strings.HasPrefix(url, b.cfg.Graph) {
		head["Authorization"] = "Bearer " + access
	}
	if body != nil {
		data = py.Marshal(body)
		if _, ok := head["Content-Type"]; !ok {
			head["Content-Type"] = "application/json"
		}
	}
	if timeout == 0 {
		timeout = 60
	}
	resp, err := fetch(method, url, data, head, time.Duration(timeout)*time.Second)
	if err != nil {
		return nil, nil, "", apiErr(504, "SK.KARCHI.UNREACHABLE", unreachable)
	}
	if !resp.ok() {
		if resp.status == 429 || resp.status == 503 || resp.status == 504 {
			after := resp.header.Get("Retry-After")
			if after == "" {
				return nil, nil, "", &Throttled{30}
			}
			s, ok := py.ParseFloat(after)
			if !ok {
				return nil, nil, "", &PyError{"ValueError", "could not convert string to float"}
			}
			return nil, nil, "", &Throttled{s}
		}
		detail := py.Obj{}
		if v, err := loads(resp.body); err == nil {
			if o, ok := v.(py.Obj); ok {
				detail = py.Dict(o.Get("error"))
			}
		}
		return nil, nil, "", &GraphError{resp.status, py.Or(detail.Get("code")), py.Or(detail.Get("message"))}
	}
	if raw {
		return nil, resp.body, resp.header.Get("Content-Type"), nil
	}
	if len(asciiStrip(resp.body)) == 0 {
		return py.Obj{}, nil, "", nil
	}
	v, err := loads(resp.body)
	if err != nil {
		return nil, nil, "", apiErr(504, "SK.KARCHI.UNREACHABLE", unreachable)
	}
	return v, nil, "", nil
}
