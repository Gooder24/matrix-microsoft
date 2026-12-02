// Package py holds what the bridge needs to do exactly as Python 3.13 did. This file writes JSON the way Python's json.dumps does by default: ", " and ": " between items, every
// character outside ASCII as \uXXXX, and objects in the order they were built. Weft does not care, but the bridge's
// answers then stay byte for byte what the Python bridge before it gave, which its checks compare.
package py

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

// Obj is a JSON object whose keys keep their order.
type Obj []KV

// KV is one key of an Obj.
type KV struct {
	K string
	V any
}

// Get returns the value of key k, or nil.
func (o Obj) Get(k string) any {
	for _, kv := range o {
		if kv.K == k {
			return kv.V
		}
	}
	return nil
}

// Marshal encodes v. It takes Obj, maps with string keys (sorted), slices, strings, bools, numbers, nil and
// json.RawMessage (written as it is).
func Marshal(v any) []byte {
	var b strings.Builder
	(&writer{b: &b, ascii: true}).write(reflect.ValueOf(v))
	return []byte(b.String())
}

// MarshalIndent is json.dumps(v, ensure_ascii=False, indent=2): items on lines of their own, "," between them,
// characters outside ASCII as they are.
func MarshalIndent(v any) []byte {
	var b strings.Builder
	(&writer{b: &b, indent: "  "}).write(reflect.ValueOf(v))
	return []byte(b.String())
}

type writer struct {
	b      *strings.Builder
	indent string
	ascii  bool
	depth  int
}

// sep writes what goes before item i of a container and open says the container's first line break.
func (w *writer) sep(i int) {
	if i > 0 {
		w.b.WriteByte(',')
		if w.indent == "" {
			w.b.WriteByte(' ')
		}
	}
	if w.indent != "" {
		w.b.WriteString("\n" + strings.Repeat(w.indent, w.depth))
	}
}

func (w *writer) close(n int, c byte) {
	w.depth--
	if w.indent != "" && n > 0 {
		w.b.WriteString("\n" + strings.Repeat(w.indent, w.depth))
	}
	w.b.WriteByte(c)
}

func (w *writer) str(s string) {
	if w.ascii {
		String(w.b, s)
	} else {
		stringUTF8(w.b, s)
	}
}

func (w *writer) write(v reflect.Value) {
	b := w.b
	if !v.IsValid() {
		b.WriteString("null")
		return
	}
	switch x := v.Interface().(type) {
	case Obj:
		b.WriteByte('{')
		w.depth++
		for i, kv := range x {
			w.sep(i)
			w.str(kv.K)
			b.WriteString(": ")
			w.write(reflect.ValueOf(kv.V))
		}
		w.close(len(x), '}')
		return
	case json.RawMessage:
		b.Write(x)
		return
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			b.WriteString("null")
			return
		}
		w.write(v.Elem())
	case reflect.String:
		w.str(v.String())
	case reflect.Bool:
		if v.Bool() {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		b.WriteString(strconv.FormatInt(v.Int(), 10))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		b.WriteString(strconv.FormatUint(v.Uint(), 10))
	case reflect.Float32, reflect.Float64:
		b.WriteString(float(v.Float()))
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.IsNil() {
			b.WriteString("[]")
			return
		}
		b.WriteByte('[')
		w.depth++
		for i := 0; i < v.Len(); i++ {
			w.sep(i)
			w.write(v.Index(i))
		}
		w.close(v.Len(), ']')
	case reflect.Map:
		keys := make([]string, 0, v.Len())
		for _, k := range v.MapKeys() {
			keys = append(keys, k.String())
		}
		sort.Strings(keys)
		b.WriteByte('{')
		w.depth++
		for i, k := range keys {
			w.sep(i)
			w.str(k)
			b.WriteString(": ")
			w.write(v.MapIndex(reflect.ValueOf(k).Convert(v.Type().Key())))
		}
		w.close(len(keys), '}')
	default:
		panic(fmt.Sprintf("pyjson: cannot write %s", v.Type()))
	}
}

// float writes a float as Python's repr does for the values a bridge sends (whole numbers keep ".0").
func float(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	s := strconv.FormatFloat(f, 'g', -1, 64)
	if abs := math.Abs(f); abs != 0 && (abs < 1e-4 || abs >= 1e16) {
		s = strconv.FormatFloat(f, 'e', -1, 64)
		mant, exp, _ := strings.Cut(s, "e")
		sign := exp[:1]
		exp = strings.TrimLeft(exp[1:], "0")
		if len(exp) < 2 {
			exp = strings.Repeat("0", 2-len(exp)) + exp
		}
		return mant + "e" + sign + exp
	}
	if !strings.ContainsAny(s, ".e") {
		s += ".0"
	}
	return s
}

// String writes s as a JSON string with Python's ensure_ascii escapes.
func String(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			switch {
			case r < 0x20 || (r >= 0x7f && r < 0x10000):
				if r == 0x7f {
					b.WriteRune(r)
				} else {
					fmt.Fprintf(b, `\u%04x`, r)
				}
			case r >= 0x10000:
				a, c := utf16.EncodeRune(r)
				fmt.Fprintf(b, `\u%04x\u%04x`, a, c)
			default:
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

// stringUTF8 writes s as ensure_ascii=False does: only ", \\ and control characters escaped.
func stringUTF8(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if r < 0x20 {
				fmt.Fprintf(b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}
