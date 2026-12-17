// Package index は、検索ルートの concept を SQLite に写した索引を作り、更新する。
// 索引は <検索ルート>/.okf-lens-index/index.db に置く。派生物なので、消しても build で作り直せる。
// 検索は search.go が行う。索引を使った結果は、全走査の結果と同じになることを目指す。
package index

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // 純 Go の SQLite。FTS5 を含む。

	"github.com/t-kitabayashi-churadata/okf-lens/internal/graph"
	"github.com/t-kitabayashi-churadata/okf-lens/internal/okf"
	"github.com/t-kitabayashi-churadata/okf-lens/internal/query"
	"github.com/t-kitabayashi-churadata/okf-lens/internal/source"
)

// SchemaVersion は表の構造の版。変えたら、古い索引は使われず、build が必要になる。
const SchemaVersion = "1"

// DirName は索引を置くディレクトリ名。"." で始まるため、走査の対象にならない。
const DirName = ".okf-lens-index"

// FileName は索引のファイル名。
const FileName = "index.db"

// Path は dir の索引ファイルのパスを返す。
func Path(dir string) string { return filepath.Join(dir, DirName, FileName) }

// Exists は dir に索引ファイルがあるかを返す。
func Exists(dir string) bool {
	st, err := os.Stat(Path(dir))
	return err == nil && st.Mode().IsRegular()
}

const schema = `
CREATE TABLE meta(k TEXT PRIMARY KEY, v TEXT NOT NULL);
CREATE TABLE notes(
  id INTEGER PRIMARY KEY,
  path TEXT NOT NULL UNIQUE,
  key TEXT NOT NULL,
  type TEXT NOT NULL,
  type_f TEXT NOT NULL,
  title TEXT NOT NULL,
  description TEXT NOT NULL,
  aliases TEXT NOT NULL,
  tags TEXT NOT NULL,
    mtime INTEGER NOT NULL
);
CREATE TABLE kv(id INTEGER NOT NULL, k TEXT NOT NULL, v TEXT NOT NULL);
CREATE TABLE links(src INTEGER NOT NULL, dst TEXT NOT NULL);
CREATE VIRTUAL TABLE fts USING fts5(title, aliases, description, body, tokenize='trigram');
`

const secondaryIndexes = `
CREATE INDEX notes_key ON notes(key);
CREATE INDEX notes_type ON notes(type_f);
CREATE INDEX kv_kv ON kv(k, v);
CREATE INDEX kv_id ON kv(id);
CREATE INDEX links_dst ON links(dst);
CREATE INDEX links_src ON links(src);
`

// Options は build と update の設定。
type Options struct {
	// Exclude は除外パターン(--exclude)。索引に記録し、検索時に同じ指定のときだけ索引を使う。
	Exclude []string
}

// BuildResult は build の結果。
type BuildResult struct {
	Notes    int
	Skipped  int
	Warnings int
	Elapsed  time.Duration
}

// row は、1つの concept を索引に入れる形にしたもの。
type row struct {
	path     string
	key      string
	typ      string
	title    string
	desc     string
	aliases  string // JSON
	tags     string // JSON
	mtime    int64
	kv       [][2]string
	links    []string // リンク先の Key(重複なし)
	ftsTitle string
	ftsAlias string
	ftsDesc  string
	ftsBody  string
	warnings int
}

func makeRow(d *okf.Document, mtime int64) row {
	r := row{
		path:  d.Path,
		key:   graph.Key(d.Path),
		typ:   d.Type,
		title: d.Title,
		desc:  d.Description,
		mtime: mtime,
	}
	r.aliases = mustJSON(nonNil(d.Aliases))
	r.tags = mustJSON(nonNil(d.Tags))
	r.warnings = len(d.Warnings)

	seen := map[[2]string]bool{}
	for k, v := range d.Fields {
		fk := query.Fold(strings.TrimSpace(k))
		for _, val := range query.FieldValues(v) {
			p := [2]string{fk, val}
			if !seen[p] {
				seen[p] = true
				r.kv = append(r.kv, p)
			}
		}
	}
	sort.Slice(r.kv, func(i, j int) bool {
		if r.kv[i][0] != r.kv[j][0] {
			return r.kv[i][0] < r.kv[j][0]
		}
		return r.kv[i][1] < r.kv[j][1]
	})

	from := r.key
	dup := map[string]bool{}
	for _, raw := range okf.ExtractLinks(d) {
		to, ok := graph.Resolve(d.Path, raw)
		if !ok || to == from || dup[to] {
			continue
		}
		dup[to] = true
		r.links = append(r.links, to)
	}

	r.ftsTitle = query.Fold(d.Title)
	r.ftsAlias = query.Fold(strings.Join(d.Aliases, "\n"))
	r.ftsDesc = query.Fold(d.Description)
	r.ftsBody = query.Fold(d.Body)
	return r
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// firstString は frontmatter の値を、索引に入れる1つの文字列にする。日時は日付にする。
func firstString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case time.Time:
		return x.Format("2006-01-02")
	case []any, map[string]any:
		return ""
	default:
		return fmt.Sprint(x)
	}
}

// stmts は、1件の書き込みに使う準備済みの文。
type stmts struct {
	insNote *sql.Stmt
	insKV   *sql.Stmt
	insLink *sql.Stmt
	insFTS  *sql.Stmt
}

func prepare(tx *sql.Tx) (*stmts, error) {
	var s stmts
	var err error
	prep := func(q string) *sql.Stmt {
		if err != nil {
			return nil
		}
		var st *sql.Stmt
		st, err = tx.Prepare(q)
		return st
	}
	s.insNote = prep(`INSERT INTO notes(path,key,type,type_f,title,description,aliases,tags,mtime) VALUES(?,?,?,?,?,?,?,?,?)`)
	s.insKV = prep(`INSERT INTO kv(id,k,v) VALUES(?,?,?)`)
	s.insLink = prep(`INSERT INTO links(src,dst) VALUES(?,?)`)
	s.insFTS = prep(`INSERT INTO fts(rowid,title,aliases,description,body) VALUES(?,?,?,?,?)`)
	return &s, err
}

func (s *stmts) close() {
	for _, st := range []*sql.Stmt{s.insNote, s.insKV, s.insLink, s.insFTS} {
		if st != nil {
			st.Close()
		}
	}
}

func (s *stmts) insert(r row) error {
	res, err := s.insNote.Exec(r.path, r.key, r.typ, query.Fold(strings.TrimSpace(r.typ)), r.title, r.desc, r.aliases, r.tags, r.mtime)
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	for _, p := range r.kv {
		if _, err := s.insKV.Exec(id, p[0], p[1]); err != nil {
			return err
		}
	}
	for _, to := range r.links {
		if _, err := s.insLink.Exec(id, to); err != nil {
			return err
		}
	}
	_, err = s.insFTS.Exec(id, r.ftsTitle, r.ftsAlias, r.ftsDesc, r.ftsBody)
	return err
}

func openDB(file string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", file)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// Build は dir の全 concept を読み、索引を作り直す。
// 一時ファイルに作ってから置き換えるので、失敗しても、古い索引は壊れない。
func Build(dir string, opts Options) (*BuildResult, error) {
	start := time.Now()
	paths, err := source.ListDir(dir, source.ListOptions{Exclude: opts.Exclude})
	if err != nil {
		return nil, err
	}
	idxDir := filepath.Join(dir, DirName)
	if err := os.MkdirAll(idxDir, 0o755); err != nil {
		return nil, err
	}
	tmp := filepath.Join(idxDir, FileName+".tmp")
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		os.Remove(tmp + suffix)
	}
	db, err := openDB(tmp)
	if err != nil {
		return nil, err
	}
	closed := false
	defer func() {
		if !closed {
			db.Close()
		}
		os.Remove(tmp)
	}()

	for _, p := range []string{`PRAGMA journal_mode=OFF`, `PRAGMA synchronous=OFF`, `PRAGMA temp_store=MEMORY`, `PRAGMA cache_size=-262144`} {
		if _, err := db.Exec(p); err != nil {
			return nil, err
		}
	}
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}

	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	st, err := prepare(tx)
	if err != nil {
		tx.Rollback()
		return nil, err
	}

	res := &BuildResult{}
	rows := make(chan row, 256)
	skips := make(chan struct{}, 256)
	work := make(chan string, 256)
	var wg sync.WaitGroup
	for i := 0; i < runtime.NumCPU(); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range work {
				r, ok := readRow(dir, p)
				if !ok {
					skips <- struct{}{}
					continue
				}
				rows <- r
			}
		}()
	}
	go func() {
		for _, p := range paths {
			work <- p
		}
		close(work)
		wg.Wait()
		close(rows)
		close(skips)
	}()
	var skipWG sync.WaitGroup
	skipWG.Add(1)
	go func() {
		defer skipWG.Done()
		for range skips {
			res.Skipped++
		}
	}()

	var insertErr error
	for r := range rows {
		if insertErr != nil {
			continue // 送り手を止めないよう、読み捨てる
		}
		if err := st.insert(r); err != nil {
			insertErr = err
			continue
		}
		res.Notes++
		res.Warnings += r.warnings
	}
	skipWG.Wait()
	st.close()
	if insertErr != nil {
		tx.Rollback()
		return nil, insertErr
	}
	if err := writeMeta(tx, opts, dir); err != nil {
		tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if _, err := db.Exec(secondaryIndexes); err != nil {
		return nil, err
	}
	if err := db.Close(); err != nil {
		return nil, err
	}
	closed = true

	final := Path(dir)
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		os.Remove(final + suffix)
	}
	if err := os.Rename(tmp, final); err != nil {
		return nil, err
	}
	res.Elapsed = time.Since(start)
	return res, nil
}

// readRow は1ファイルを読んで、索引に入れる形にする。concept として読めなければ ok は false。
func readRow(dir, rel string) (row, bool) {
	full := filepath.Join(dir, filepath.FromSlash(rel))
	data, err := os.ReadFile(full)
	if err != nil {
		return row{}, false
	}
	doc, err := okf.Parse(rel, data)
	if err != nil {
		return row{}, false
	}
	var mtime int64
	if st, err := os.Stat(full); err == nil {
		mtime = st.ModTime().UnixNano()
	}
	return makeRow(doc, mtime), true
}

func writeMeta(tx *sql.Tx, opts Options, dir string) error {
	ex := opts.Exclude
	if ex == nil {
		ex = []string{}
	}
	meta := map[string]string{
		"schema":     SchemaVersion,
		"exclude":    mustJSON(ex),
		"ignore":     source.IgnoreFileDigest(dir),
		"built_at":   time.Now().UTC().Format(time.RFC3339),
		"build_goos": runtime.GOOS,
	}
	for k, v := range meta {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO meta(k,v) VALUES(?,?)`, k, v); err != nil {
			return err
		}
	}
	return nil
}

// UpdateResult は update の結果。
type UpdateResult struct {
	Upserted int
	Deleted  int
	Ignored  int // concept として読めない、または対象外のパス(索引にも無かったもの)
	Elapsed  time.Duration
}

// Update は、paths のファイルだけを、索引に反映する。
// ファイルがあって concept として読めれば追加か更新、無い(または読めない、除外対象)なら削除する。
// paths は、dir からの相対パス。索引が無い、または版が違うときは ErrNoIndex を返す。
func Update(dir string, paths []string) (*UpdateResult, error) {
	start := time.Now()
	db, err := openExisting(dir, true)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	m, err := db.meta()
	if err != nil {
		return nil, err
	}
	var exclude []string
	_ = json.Unmarshal([]byte(m["exclude"]), &exclude)

	tx, err := db.sql.Begin()
	if err != nil {
		return nil, err
	}
	st, err := prepare(tx)
	if err != nil {
		tx.Rollback()
		return nil, err
	}
	defer st.close()

	res := &UpdateResult{}
	seen := map[string]bool{}
	for _, rel := range paths {
		rel = filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel)))
		if seen[rel] {
			continue
		}
		seen[rel] = true
		ok, err := source.IncludedDir(dir, exclude, rel)
		if err != nil {
			tx.Rollback()
			return nil, err
		}
		if !ok {
			// 対象外のパス。索引にあれば消す(除外パターンの変更や、移動の跡)。
			n, err := deleteByPath(tx, rel)
			if err != nil {
				tx.Rollback()
				return nil, err
			}
			if n == 0 {
				res.Ignored++
			} else {
				res.Deleted++
			}
			continue
		}
		r, readable := readRow(dir, rel)
		if !readable {
			n, err := deleteByPath(tx, rel)
			if err != nil {
				tx.Rollback()
				return nil, err
			}
			if n > 0 {
				res.Deleted++
			} else {
				res.Ignored++
			}
			continue
		}
		if _, err := deleteByPath(tx, rel); err != nil {
			tx.Rollback()
			return nil, err
		}
		if err := st.insert(r); err != nil {
			tx.Rollback()
			return nil, err
		}
		res.Upserted++
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	res.Elapsed = time.Since(start)
	return res, nil
}

// deleteByPath は、path の concept を、全表から消す。消した件数を返す。
func deleteByPath(tx *sql.Tx, path string) (int, error) {
	var id int64
	err := tx.QueryRow(`SELECT id FROM notes WHERE path=?`, path).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	for _, q := range []string{
		`DELETE FROM kv WHERE id=?`,
		`DELETE FROM links WHERE src=?`,
		`DELETE FROM fts WHERE rowid=?`,
		`DELETE FROM notes WHERE id=?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return 0, err
		}
	}
	return 1, nil
}

// ParseChangeList は、update に渡す変更の一覧(1行1件)を、パスの列にする。
// 各行は、パスだけか、`git diff --name-status` の形(状態の文字+タブ+パス。名前変更は旧パスと新パスの2つ)。
func ParseChangeList(text string) []string {
	var out []string
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		line = strings.TrimRight(line, " \t")
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) > 1 && isStatus(fields[0]) {
			out = append(out, fields[1:]...)
			continue
		}
		out = append(out, line)
	}
	return out
}

// isStatus は、git の状態コード(A、M、D、R100、C75 など)かを返す。
func isStatus(s string) bool {
	if s == "" || s[0] < 'A' || s[0] > 'Z' {
		return false
	}
	_, err := strconv.Atoi(s[1:])
	return len(s) == 1 || err == nil
}

// RelativeTo は、利用者が渡したパス p を、dir からの相対パスにする。
// まず、現在のディレクトリからの相対(git diff の出力は、リポジトリのルートからなので)として、
// dir の中を指すかを見る。そうでなければ、dir からの相対としてそのまま使う。dir の外なら ok は false。
func RelativeTo(dir, p string) (string, bool) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	candidate := p
	if !filepath.IsAbs(candidate) {
		if abs, err := filepath.Abs(candidate); err == nil {
			candidate = abs
		}
	}
	if rel, err := filepath.Rel(absDir, candidate); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(rel), true
	}
	if filepath.IsAbs(p) {
		return "", false
	}
	if fs.ValidPath(filepath.ToSlash(filepath.Clean(p))) {
		return filepath.ToSlash(filepath.Clean(p)), true
	}
	return "", false
}
