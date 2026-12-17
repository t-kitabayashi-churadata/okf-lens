package index

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRelativeTo(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "wiki")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root) // git diff の出力は、リポジトリのルートからの相対

	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"wiki/03.wiki/a.md", "03.wiki/a.md", true},       // ルートからの相対
		{"03.wiki/a.md", "03.wiki/a.md", true},            // dir からの相対
		{filepath.Join(dir, "x", "b.md"), "x/b.md", true}, // 絶対パス
		{filepath.Join(root, "other", "c.md"), "", false}, // dir の外の絶対パス
		{"../outside.md", "", false},                      // dir の外
	}
	for _, c := range cases {
		got, ok := RelativeTo(dir, c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("RelativeTo(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestIsStatus(t *testing.T) {
	for s, want := range map[string]bool{"M": true, "A": true, "D": true, "R100": true, "C075": true, "wiki": false, "": false, "m": false, "Rx": false} {
		if got := isStatus(s); got != want {
			t.Errorf("isStatus(%q) = %v", s, got)
		}
	}
}
