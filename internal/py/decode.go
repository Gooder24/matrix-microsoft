package py

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
)

// Float writes f as Python's repr does.
func Float(f float64) string { return float(f) }

// Decode reads JSON as Python's json.loads does: objects as Obj in their order (a repeated key keeps its first
// place and its last value), arrays as []any, numbers as int64 (json.RawMessage when too large) or float64, and a
// UTF-8 BOM in front allowed.
func Decode(raw []byte) (any, error) {
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	v, err := value(d)
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("pyjson: extra data")
	}
	return v, nil
}

func value(d *json.Decoder) (any, error) {
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch x := t.(type) {
	case json.Delim:
		switch x {
		case '{':
			var o Obj
			for d.More() {
				kt, err := d.Token()
				if err != nil {
					return nil, err
				}
				k := kt.(string)
				v, err := value(d)
				if err != nil {
					return nil, err
				}
				found := false
				for i := range o {
					if o[i].K == k {
						o[i].V, found = v, true
					}
				}
				if !found {
					o = append(o, KV{k, v})
				}
			}
			if _, err := d.Token(); err != nil {
				return nil, err
			}
			if o == nil {
				o = Obj{}
			}
			return o, nil
		case '[':
			a := []any{}
			for d.More() {
				v, err := value(d)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
			if _, err := d.Token(); err != nil {
				return nil, err
			}
			return a, nil
		}
		return nil, errors.New("pyjson: unexpected delimiter")
	case json.Number:
		s := string(x)
		if !strings.ContainsAny(s, ".eE") {
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				return n, nil
			}
			return json.RawMessage(s), nil
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil && !math.IsInf(f, 0) {
			return nil, err
		}
		return f, nil
	}
	return t, nil // string, bool, nil
}
