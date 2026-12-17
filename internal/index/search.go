package index

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/t-kitabayashi-churadata/okf-lens/internal/okf"
	"github.com/t-kitabayashi-churadata/okf-lens/internal/query"
	"github.com/t-kitabayashi-churadata/okf-lens/internal/source"
)

// ErrNoIndex は、索引が無い、または版が違って使えないときに返る。
var ErrNoIndex = errors.New("index: 索引が無い、または版が違う(okf-lens index build で作る)")

// DB は開いた索引。
type DB struct {
	sql *sql.DB
	err error // 逆引きなど、エラーを返せない関数で起きた最初のエラー
}

// Close は索引を閉じる。
func (d *DB) Close() error { return d.sql.Close() }

// Err は、Has などで起きた最初のエラーを返す。
func (d *DB) Err() error { return d.err }

func (d *DB) note(err error) {
	if err != nil && d.err == nil {
		d.err = err
	}
}

// openExisting は索引を開く。writable が false なら、書き込みを禁じる。
func openExisting(dir string, writable bool) (*DB, error) {
	if !Exists(dir) {
		return nil, ErrNoIndex
	}
	db, err := openDB(Path(dir))
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`PRAGMA busy_timeout=5000`); err != nil {
		db.Close()
		return nil, err
	}
	if !writable {
		if _, err := db.Exec(`PRAGMA query_only=1`); err != nil {
			db.Close()
			return nil, err
		}
	}
	d := &DB{sql: db}
	m, err := d.meta()
	if err != nil || m["schema"] != SchemaVersion {
		db.Close()
		return nil, ErrNoIndex
	}
	return d, nil
}

func (d *DB) meta() (map[string]string, error) {
	rows, err := d.sql.Query(`SELECT k, v FROM meta`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		m[k] = v
	}
	return m, rows.Err()
}

// OpenForSearch は、検索に使う索引を開く。
// 索引が、いまの検索と食い違うとき(除外パターンや .okf-lensignore が、作ったときと違う)は、
// 使わない。使わない理由を reason に返し、db は nil になる。索引が無いときは reason も空。
func OpenForSearch(dir string, exclude []string) (db *DB, reason string) {
	d, err := openExisting(dir, false)
	if err != nil {
		if errors.Is(err, ErrNoIndex) && !Exists(dir) {
			return nil, ""
		}
		return nil, err.Error()
	}
	m, err := d.meta()
	if err != nil {
		d.Close()
		return nil, err.Error()
	}
	var built []string
	_ = json.Unmarshal([]byte(m["exclude"]), &built)
	if !sameStrings(built, exclude) {
		d.Close()
		return nil, "--exclude が、索引を作ったときと違う"
	}
	if m["ignore"] != source.IgnoreFileDigest(dir) {
		d.Close()
		return nil, ".okf-lensignore が、索引を作ったときと違う(okf-lens index build で作り直す)"
	}
	return d, ""
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Filter は、索引で絞る条件。query.Query のうち、索引で先に絞れるもの。
// 絞った結果は、query.Search が、改めてスコアと並びを決める。
type Filter struct {
	Text  string
	Types []string
	Where map[string]string
	// Paths が nil でなければ、この中のパスだけが対象(リンクの条件で絞った結果)。空でもよい。
	Paths map[string]bool
}

// Docs は、条件に一致する concept を、検索に必要な項目だけ持つ Document にして返す。
// Document の Fields と Body は空。Where と Paths は、ここで評価済みなので、
// query.Search には、Text、Tags、Types だけを渡す。
func (d *DB) Docs(f Filter) ([]*okf.Document, error) {
	var where []string
	var args []any

	if f.Paths != nil {
		list := make([]string, 0, len(f.Paths))
		for p := range f.Paths {
			list = append(list, p)
		}
		b, _ := json.Marshal(list)
		where = append(where, `n.path IN (SELECT value FROM json_each(?))`)
		args = append(args, string(b))
	}

	var types []string
	for _, t := range f.Types {
		if t = query.Fold(strings.TrimSpace(t)); t != "" {
			types = append(types, t)
		}
	}
	if len(types) > 0 {
		where = append(where, `n.type_f IN (`+placeholders(len(types))+`)`)
		for _, t := range types {
			args = append(args, t)
		}
	}

	for _, term := range strings.Fields(query.Fold(f.Text)) {
		if len([]rune(term)) >= 3 {
			where = append(where, `n.id IN (SELECT rowid FROM fts WHERE fts MATCH ?)`)
			args = append(args, `{title aliases description} : "`+strings.ReplaceAll(term, `"`, `""`)+`"`)
			continue
		}
		// 3文字未満の語は trigram の索引で引けないので、LIKE(部分一致)で探す。
		like := "%" + escapeLike(term) + "%"
		where = append(where, `n.id IN (SELECT rowid FROM fts WHERE title LIKE ? ESCAPE '\' OR aliases LIKE ? ESCAPE '\' OR description LIKE ? ESCAPE '\')`)
		args = append(args, like, like, like)
	}

	keys := make([]string, 0, len(f.Where))
	for k := range f.Where {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		key := query.Fold(strings.TrimSpace(k))
		val := query.Fold(strings.TrimSpace(f.Where[k]))
		cond := `EXISTS (SELECT 1 FROM kv WHERE kv.id=n.id AND kv.k=? AND kv.v=?)`
		args = append(args, key, val)
		if key == "status" && val == query.DefaultStatus {
			// status を省略した文書は、stable として扱う。
			cond = `(` + cond + ` OR NOT EXISTS (SELECT 1 FROM kv WHERE kv.id=n.id AND kv.k='status'))`
		}
		where = append(where, cond)
	}

	q := `SELECT n.path, n.type, n.title, n.description, n.aliases, n.tags FROM notes n`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, ` AND `)
	}
	rows, err := d.sql.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("index: %w", err)
	}
	defer rows.Close()
	var docs []*okf.Document
	for rows.Next() {
		var p, typ, title, desc, aliases, tags string
		if err := rows.Scan(&p, &typ, &title, &desc, &aliases, &tags); err != nil {
			return nil, err
		}
		doc := &okf.Document{Path: p, Type: typ, Title: title, Description: desc}
		_ = json.Unmarshal([]byte(aliases), &doc.Aliases)
		_ = json.Unmarshal([]byte(tags), &doc.Tags)
		if len(doc.Aliases) == 0 {
			doc.Aliases = nil
		}
		if len(doc.Tags) == 0 {
			doc.Tags = nil
		}
		docs = append(docs, doc)
	}
	return docs, rows.Err()
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// Has は、key の concept があるかを返す。graph.Graph と同じ形。
func (d *DB) Has(key string) bool {
	var one int
	err := d.sql.QueryRow(`SELECT 1 FROM notes WHERE key=? LIMIT 1`, key).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	d.note(err)
	return err == nil
}

// Path は、key の concept のパスを返す。graph.Graph と同じ形。
func (d *DB) Path(key string) (string, bool) {
	var p string
	err := d.sql.QueryRow(`SELECT path FROM notes WHERE key=? ORDER BY path DESC LIMIT 1`, key).Scan(&p)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	d.note(err)
	return p, err == nil
}

// Backlinks は、target(Key)にリンクしている concept のパスを、昇順で返す。
func (d *DB) Backlinks(target string) []string {
	rows, err := d.sql.Query(`SELECT n.path FROM links l JOIN notes n ON n.id=l.src WHERE l.dst=? ORDER BY n.path`, target)
	if err != nil {
		d.note(err)
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			d.note(err)
			return out
		}
		out = append(out, p)
	}
	d.note(rows.Err())
	return out
}

// Outlinks は、source(Key)がリンクしている先の Key を、昇順で返す。壊れたリンクも含む。
func (d *DB) Outlinks(source string) []string {
	rows, err := d.sql.Query(`SELECT DISTINCT l.dst FROM links l JOIN notes n ON n.id=l.src WHERE n.key=? ORDER BY l.dst`, source)
	if err != nil {
		d.note(err)
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			d.note(err)
			return out
		}
		out = append(out, k)
	}
	d.note(rows.Err())
	return out
}

// TypeCount は type の表記ごとの件数。
type TypeCount struct {
	Type  string
	Count int
}

// Types は、type の表記ごとの件数を、件数の降順、同数なら type の昇順で返す。
func (d *DB) Types() ([]TypeCount, error) {
	rows, err := d.sql.Query(`SELECT type, COUNT(*) FROM notes GROUP BY type`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TypeCount
	for rows.Next() {
		var tc TypeCount
		if err := rows.Scan(&tc.Type, &tc.Count); err != nil {
			return nil, err
		}
		out = append(out, tc)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Type < out[j].Type
	})
	return out, nil
}
