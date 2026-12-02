package bridge

import "testing"

// TestInit only needs the package to load: every regular expression of it compiles.
func TestInit(t *testing.T) {
	if len(userScopes) == 0 {
		t.Fatal("no scopes")
	}
}
