package cli

import (
	"github.com/t-kitabayashi-churadata/okf-lens/internal/index"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// indexFixture は、リンク、タグ、状態、日付を持つバンドルを作る。
func indexFixture(t *testing.T) string {
	t.Helper()
	dir := fixture(t)
	files := map[string]string{
		"a/one.md":   "---\ntype: 決定\ntitle: 価格改定は新規顧客のみ\nx-state: 確定\nx-as-of: 2026-12-01\ntags: [価格]\nsources:\n  - resource: /raw/m.md\n---\n本文\n\n## 根拠\n- [two](/a/two.md)\n",
		"a/two.md":   "---\ntype: 事実\ntitle: 現行の価格表\naliases: [料金表, price list]\nx-state: 未確認\n---\n本文 [参照](../api/auth.md)\n",
		"a/three.md": "---\ntype: 論点\ntitle: 契約の更新条件\nstatus: deprecated\nlist: [x, y]\n---\n[壊れた](/zzz/none.md) [one](one.md)\n",
		"a/Four.md":  "---\ntype: 決定\ntitle: ABC_100%\n---\nbody\n",
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// 索引を使った検索と、全走査の検索は、標準出力と終了コードが同じになる。
func TestIndex_sameResultsAsScan(t *testing.T) {
	dir := indexFixture(t)
	if code, out, errOut := run(t, "index", "build", "--dir", dir); code != 0 {
		t.Fatalf("build: code=%d out=%s err=%s", code, out, errOut)
	}
	cases := [][]string{
		{"search"},
		{"search", "認証"},
		{"search", "価格"},
		{"search", "価格改定"},
		{"search", "料金"},
		{"search", "料金表"},
		{"search", "PRICE LIST"},
		{"search", "api"},
		{"search", "ID"},
		{"search", "a"},
		{"search", "ABC_100%"},
		{"search", "_"},
		{"search", "%"},
		{"search", `"`},
		{"search", "価格 現行"},
		{"search", "契約", "--type", "論点"},
		{"search", "--type", "API", "--type", "画面"},
		{"search", "--type", "api"},
		{"search", "--tag", "設計"},
		{"search", "--tag", "設計/基本設計", "認証"},
		{"search", "--where", "status=draft"},
		{"search", "--where", "status=stable"},
		{"search", "--where", "status=deprecated"},
		{"search", "--where", "x-state=確定"},
		{"search", "--where", "x-as-of=2026-12-01"},
		{"search", "--where", "list=y"},
		{"search", "--where", "sources=x"},
		{"search", "--where", "TYPE=決定"},
		{"search", "--links-to", "a/two"},
		{"search", "--links-to", "/a/two.md", "--where", "x-state=確定"},
		{"search", "--links-to", "api/auth"},
		{"search", "--links-to", "zzz/none"},
		{"search", "--links-to", "nothing/here"},
		{"search", "--linked-from", "a/three"},
		{"search", "--linked-from", "a/one", "--links-to", "a/one"},
		{"search", "--links-to", "a/two", "--linked-from", "a/three"},
		{"search", "価格", "--format", "json"},
		{"search", "--format", "json"},
		{"types"},
		{"types", "--format", "json"},
	}
	for _, c := range cases {
		withDir := append(append([]string{}, c...), "--dir", dir)
		codeI, outI, errI := run(t, withDir...)
		codeS, outS, errS := run(t, append(withDir, "--no-index")...)
		if codeI != codeS || outI != outS {
			t.Errorf("%v\n索引: code=%d\n%s\n全走査: code=%d\n%s", c, codeI, outI, codeS, outS)
		}
		// 標準エラー出力のうち、件数と注意は同じ。読み飛ばしの要約(索引では出さない)は除く。
		if filterStderr(errI) != filterStderr(errS) {
			t.Errorf("%v: stderr が違う\n索引: %q\n全走査: %q", c, errI, errS)
		}
	}
}

func filterStderr(s string) string {
	var keep []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, "読み飛ばした") {
			continue
		}
		keep = append(keep, l)
	}
	return strings.Join(keep, "\n")
}

func TestIndex_update(t *testing.T) {
	dir := indexFixture(t)
	if code, _, errOut := run(t, "index", "build", "--dir", dir); code != 0 {
		t.Fatalf("build: %s", errOut)
	}

	// 追加、更新、削除を、PATH で反映する。
	write := func(rel, content string) {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a/five.md", "---\ntype: 事実\ntitle: 新しい価格方針\n---\n[one](one.md)\n")
	write("a/two.md", "---\ntype: 事実\ntitle: 改訂後の料金\n---\n")
	if err := os.Remove(filepath.Join(dir, "a", "three.md")); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := run(t, "index", "update", "--dir", dir, "a/five.md", "a/two.md", "a/three.md", "README.md", "notes.txt")
	if code != 0 {
		t.Fatalf("update: code=%d err=%s", code, errOut)
	}
	if !strings.Contains(out, "追加か更新 2 件、削除 1 件、対象外 2 件") {
		t.Errorf("out = %q", out)
	}
	for _, c := range [][]string{
		{"search", "価格"}, {"search", "料金"}, {"search", "契約"}, {"search", "--links-to", "a/one"},
		{"search", "--links-to", "a/two"}, {"types"},
	} {
		withDir := append(append([]string{}, c...), "--dir", dir)
		_, outI, _ := run(t, withDir...)
		_, outS, _ := run(t, append(withDir, "--no-index")...)
		if outI != outS {
			t.Errorf("%v\n索引:\n%s\n全走査:\n%s", c, outI, outS)
		}
	}
}

func TestIndex_parseChangeList(t *testing.T) {
	// git diff --name-status の形と、パスだけの行を読める。名前変更は、旧と新の両方が対象。
	in := "M\twiki/03.wiki/a.md\nA\twiki/03.wiki/b.md\nD\twiki/03.wiki/c.md\nR100\twiki/old.md\twiki/new.md\nplain/path.md\n\n"
	want := []string{"wiki/03.wiki/a.md", "wiki/03.wiki/b.md", "wiki/03.wiki/c.md", "wiki/old.md", "wiki/new.md", "plain/path.md"}
	got := index.ParseChangeList(in)
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %q", got)
	}
}

// 索引を作ったときと除外の指定が違うときは、索引を使わず、注意を出す。
func TestIndex_excludeMismatchFallsBack(t *testing.T) {
	dir := indexFixture(t)
	if code, _, errOut := run(t, "index", "build", "--dir", dir); code != 0 {
		t.Fatalf("build: %s", errOut)
	}
	_, out, errOut := run(t, "search", "--dir", dir, "--exclude", "a/", "価格")
	if !strings.Contains(errOut, "注意: 索引を使わず") {
		t.Errorf("stderr = %q", errOut)
	}
	if strings.Contains(out, "a/two.md") {
		t.Errorf("除外が効いていない: %s", out)
	}
}

// 索引が無ければ、これまでどおり全走査する(注意も出さない)。
func TestIndex_absentIsSilent(t *testing.T) {
	dir := indexFixture(t)
	_, _, errOut := run(t, "search", "--dir", dir, "価格")
	if strings.Contains(errOut, "索引") {
		t.Errorf("stderr = %q", errOut)
	}
}

// 索引ディレクトリ(.okf-lens-index)は、走査の対象にならない。
func TestIndex_dirIsNotScanned(t *testing.T) {
	dir := indexFixture(t)
	if code, _, errOut := run(t, "index", "build", "--dir", dir); code != 0 {
		t.Fatalf("build: %s", errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, ".okf-lens-index", "index.db")); err != nil {
		t.Fatal(err)
	}
	_, _, errOut := run(t, "search", "--dir", dir, "--no-index")
	if strings.Contains(errOut, ".okf-lens-index") {
		t.Errorf("stderr = %q", errOut)
	}
}
