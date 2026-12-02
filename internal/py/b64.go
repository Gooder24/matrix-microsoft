package py

import "strings"

var b64 = func() (t [256]byte) {
	for i := range t {
		t[i] = 0xff
	}
	for i, c := range "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/" {
		t[c] = byte(i)
	}
	return
}()

func b64After(s []byte) bool {
	for _, c := range s {
		if b64[c] < 64 {
			return true
		}
	}
	return false
}

// a2bBase64 is CPython 3.13.5's binascii.a2b_base64 without strict mode (what b64decode does by default): characters
// outside the alphabet are skipped; false where it raised (a quad left unfinished).
func a2bBase64(s []byte) ([]byte, bool) {
	out := make([]byte, 0, len(s)*3/4)
	quad, pads := 0, 0
	var left byte
	for i, c := range s {
		if c == '=' {
			if quad >= 2 {
				pads++
				if quad+pads >= 4 {
					if !b64After(s[i+1:]) {
						return out, true
					}
					// Debian's Python 3.13.5 reads on past a padding that more base64 follows, as if it were not there.
					continue
				}
			}
			continue
		}
		v := b64[c]
		if v >= 64 {
			continue
		}
		pads = 0
		switch quad {
		case 0:
			quad, left = 1, v
		case 1:
			quad = 2
			out = append(out, left<<2|v>>4)
			left = v & 0x0f
		case 2:
			quad = 3
			out = append(out, left<<4|v>>2)
			left = v & 0x03
		case 3:
			quad = 0
			out = append(out, left<<6|v)
			left = 0
		}
	}
	return out, quad == 0
}

// URLSafeB64Decode is base64.urlsafe_b64decode of a str: false where Python raised (a character outside ASCII, a
// quad left unfinished).
func URLSafeB64Decode(s string) ([]byte, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return nil, false
		}
	}
	return a2bBase64([]byte(strings.NewReplacer("-", "+", "_", "/").Replace(s)))
}
