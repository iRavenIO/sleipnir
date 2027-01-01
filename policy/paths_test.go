package policy

import "testing"

func TestPaths(t *testing.T) {
	for _, c := range []struct {
		pattern, path string
		want          bool
	}{
		{"secrets", "secrets", true}, {"secrets", "secrets/a/b", true}, {"secrets", "a/secrets", false}, {"secrets", "secrets2", false},
		{"./secrets/", "secrets/a", true}, {"Secrets", "sECRETS/x", true}, {"stra\u00dfe", "STRASSE", true}, {"caf\u00e9", "cafe\u0301", true},
		{"**/.env", ".env", true}, {"**/.env", "a/b/.env", true}, {"**/.env", "a/.env.local", false}, {"*.pem", "a.pem", true}, {"*.pem", "a/b.pem", false},
		{"a/**/z", "a/z", true}, {"a/**/z", "a/b/c/z/more", true}, {"a/**/z", "b/z", false}, {"a/?", "a/b", true}, {"a/?", "a/bc", false},
		{"**", ".", true}, {"**", "a", true}, {"a", ".", false}, {"[", "a", true}, {"a/[", "b", false}, {"a/[", "a/b", true}, {"@docs/x", "@docs/x/y", true},
	} {
		if got := holds([]string{c.pattern}, c.path); got != c.want {
			t.Errorf("%q and %q: %v", c.pattern, c.path, got)
		}
	}
	p := Paths{Deny: []string{"secrets"}, ReadOnly: []string{"docs"}, Stranger: []string{"in"}}
	for path, want := range map[string][3]bool{
		"secrets/a": {false, false, false}, "docs/a": {true, false, false}, "in/a": {true, true, true}, "b": {true, true, false},
	} {
		if got := [3]bool{p.MayRead(path), p.MayWrite(path), p.IsStranger(path)}; got != want {
			t.Errorf("%s: %v", path, got)
		}
	}
	if p.AllStranger() || !(Paths{Stranger: []string{"a", "./**"}}).AllStranger() {
		t.Error("everything comes from a stranger")
	}
}
