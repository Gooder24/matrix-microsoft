package py

import (
	"bufio"
	"os"
	"strings"
)

// The mimetypes module as Python 3.13 sets it up on Linux: its default tables, then /etc/mime.types and the other
// files it knows, each line a type and its extensions, a later one winning for an extension.
var (
	typesMap   = [2]map[string]string{{}, {}} // [0] non-strict, [1] strict, as Python's (non-strict, strict)
	typesInv   = [2]map[string][]string{{}, {}}
	suffixMap  = map[string]string{}
	encodings  = map[string]string{}
	knownFiles = []string{"/etc/mime.types", "/etc/httpd/mime.types", "/etc/httpd/conf/mime.types", "/etc/apache/mime.types",
		"/etc/apache2/mime.types", "/usr/local/etc/httpd/conf/mime.types", "/usr/local/lib/netscape/mime.types",
		"/usr/local/etc/httpd/conf/mime.types", "/usr/local/etc/mime.types"}
)

func addType(typ, ext string, strict bool) {
	if typ == "" {
		return
	}
	i := 0
	if strict {
		i = 1
	}
	typesMap[i][ext] = typ
	for _, e := range typesInv[i][typ] {
		if e == ext {
			return
		}
	}
	typesInv[i][typ] = append(typesInv[i][typ], ext)
}

func mimeInit() {
	for _, kv := range data.Suffix {
		suffixMap[kv[0]] = kv[1]
	}
	for _, kv := range data.Encodings {
		encodings[kv[0]] = kv[1]
	}
	for _, kv := range data.Types {
		addType(kv[1], kv[0], true)
	}
	for _, kv := range data.Common {
		addType(kv[1], kv[0], false)
	}
	for _, name := range knownFiles {
		if st, err := os.Stat(name); err == nil && st.Mode().IsRegular() {
			readMimeTypes(name)
		}
	}
}

func readMimeTypes(name string) {
	f, err := os.Open(name)
	if err != nil {
		return
	}
	defer f.Close()
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadString('\n')
		if line != "" {
			words := Split(line)
			for i, w := range words {
				if strings.HasPrefix(w, "#") {
					words = words[:i]
					break
				}
			}
			if len(words) > 0 {
				for _, suff := range words[1:] {
					addType(words[0], "."+suff, true)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// Split is str.split() without arguments.
func Split(s string) []string { return strings.FieldsFunc(s, IsSpace) }

// splitext is posixpath.splitext: the last dot after the last slash, dots leading the name not counted.
func splitext(p string) (string, string) {
	sep := strings.LastIndexByte(p, '/')
	dot := strings.LastIndexByte(p, '.')
	if dot > sep {
		for i := sep + 1; i < dot; i++ {
			if p[i] != '.' {
				return p[:dot], p[dot:]
			}
		}
	}
	return p, ""
}

// GuessType is mimetypes.guess_type(name)[0], "" for None.
func GuessType(name string) string {
	if scheme, rest, ok := urlScheme(name); ok && len([]rune(scheme)) > 1 {
		if scheme == "data" {
			comma := strings.IndexByte(rest, ',')
			if comma < 0 {
				return ""
			}
			typ := rest[:comma]
			if semi := strings.IndexByte(rest[:comma], ';'); semi >= 0 {
				typ = rest[:semi]
			}
			if strings.Contains(typ, "=") || !strings.Contains(typ, "/") {
				typ = "text/plain"
			}
			return typ
		}
		return guessFileType(rest)
	}
	return guessFileType(name) // posix: splitdrive takes nothing
}

func guessFileType(path string) string {
	base, ext := splitext(path)
	for {
		s, ok := suffixMap[Lower(ext)]
		if !ok {
			break
		}
		base, ext = splitext(base + s)
	}
	if _, ok := encodings[ext]; ok {
		_, ext = splitext(base)
	}
	return typesMap[1][Lower(ext)]
}

// urlScheme is urllib.parse.urlparse's scheme (lower case) and path, for a name that has one.
func urlScheme(url string) (string, string, bool) {
	url = strings.TrimLeft(url, "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f ")
	url = strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(url)
	i := strings.IndexByte(url, ':')
	if i <= 0 || !(url[0] >= 'a' && url[0] <= 'z' || url[0] >= 'A' && url[0] <= 'Z') {
		return "", "", false
	}
	for _, c := range []byte(url[:i]) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.') {
			return "", "", false
		}
	}
	scheme, rest := strings.ToLower(url[:i]), url[i+1:]
	// urlparse: a netloc after //, then the params after the last ; of the path's last segment, query, fragment
	if strings.HasPrefix(rest, "//") {
		rest = rest[2:]
		end := strings.IndexAny(rest, "/?#")
		if end < 0 {
			return scheme, "", true
		}
		rest = rest[end:]
	}
	if j := strings.IndexByte(rest, '#'); j >= 0 {
		rest = rest[:j]
	}
	if j := strings.IndexByte(rest, '?'); j >= 0 {
		rest = rest[:j]
	}
	if usesParams[scheme] && strings.Contains(rest, ";") {
		slash := strings.LastIndexByte(rest, '/')
		if k := strings.IndexByte(rest[slash+1:], ';'); k >= 0 {
			rest = rest[:slash+1+k]
		}
	}
	return scheme, rest, true
}

var usesParams = map[string]bool{"": true, "ftp": true, "hdl": true, "prospero": true, "http": true, "imap": true, "https": true,
	"shttp": true, "rtsp": true, "rtsps": true, "rtspu": true, "sip": true, "sips": true, "mms": true, "sftp": true, "tel": true}

// GuessExtension is mimetypes.guess_extension(type), "" for None.
func GuessExtension(typ string) string {
	if exts := typesInv[1][Lower(typ)]; len(exts) > 0 {
		return exts[0]
	}
	return ""
}
