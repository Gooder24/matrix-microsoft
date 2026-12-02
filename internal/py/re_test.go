package py

import "testing"

func TestClasses(t *testing.T) {
	cases := []struct {
		pattern, flags, in string
		want               bool
	}{
		{`^\s*re\s*:`, "i", "  RE : x", true},
		{`^\s+$`, "", "  ", true},
		{`^\w+$`, "", "čšž_9", true},
		{`^\d$`, "", "٣", true},
		{`\bab\b`, "", "x ab y", true},
		{`\bab\b`, "", "xab", false},
		{`^[\s\w]+$`, "", "a b", true},
		{`<(p|div)>x</\1>`, "i", "<DIV>x</DIV>", true},
		{`<(p|div)>x</\1>`, "", "<p>x</div>", false},
		{`a\n\tb`, "", "a\n\tb", true},
	}
	for _, c := range cases {
		if got := MustCompile(c.pattern, c.flags).Search(c.in) != nil; got != c.want {
			t.Errorf("%q on %q: %v, want %v", c.pattern, c.in, got, c.want)
		}
	}
	if spaceClass == "" || wordClass == "" || digitClass == "" {
		t.Fatal("a class is empty")
	}
}
