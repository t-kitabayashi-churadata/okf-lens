package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/t-kitabayashi-churadata/okf-lens/internal/index"
	"github.com/t-kitabayashi-churadata/okf-lens/internal/query"
	"github.com/t-kitabayashi-churadata/okf-lens/internal/source"
)

// openIndex は、search と types が使う索引を開く。使えなければ nil を返し、全走査にする。
// 索引はあるが使えないとき(作ったときと除外の指定が違うなど)は、理由を標準エラー出力に書く。
func openIndex(c common, stderr io.Writer) *index.DB {
	if *c.noIndex {
		return nil
	}
	db, reason := index.OpenForSearch(*c.dir, *c.exclude)
	if db == nil && reason != "" {
		fmt.Fprintf(stderr, "注意: 索引を使わず、全ファイルを読む: %s\n", reason)
	}
	return db
}

// searchByIndex は、索引で絞った文書を、全走査と同じ規則で並べて返す。
func searchByIndex(idx *index.DB, q query.Query, linksTo, linkedFrom []string, stderr io.Writer) ([]query.Match, error) {
	allowed := allowedByLinks(idx, linksTo, linkedFrom, stderr)
	docs, err := idx.Docs(index.Filter{Text: q.Text, Types: q.Types, Where: q.Where, Paths: allowed})
	if err != nil {
		return nil, err
	}
	if err := idx.Err(); err != nil {
		return nil, err
	}
	// Where と、リンクの条件は、索引で評価済み。残りは、スコアと並びのために評価する。
	q.Where = nil
	return query.Search(docs, q), nil
}

func indexUsage(w io.Writer) {
	fmt.Fprint(w, `使い方:
  okf-lens index build [--dir D] [--exclude P]...   全ファイルを読み、索引を作り直す
  okf-lens index update [--dir D] [--stdin] [PATH...]   指定したファイルだけ、索引に反映する

索引は <dir>/.okf-lens-index/index.db に作る。search と types は、索引があれば、それを使う(--no-index で使わない)。
update の PATH は、現在のディレクトリ、または --dir からの相対パス。
--stdin では、標準入力の各行を PATH として読む。各行は、パスだけか、git diff --name-status の出力でもよい。
  例: git diff --name-status HEAD@{1} HEAD | okf-lens index update --dir wiki --stdin
`)
}

func runIndex(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		indexUsage(stderr)
		return exitUsage
	}
	switch args[0] {
	case "build":
		return runIndexBuild(args[1:], stdout, stderr)
	case "update":
		return runIndexUpdate(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		indexUsage(stdout)
		return exitOK
	default:
		fmt.Fprintf(stderr, "不明なサブコマンド: index %s\n\n", args[0])
		indexUsage(stderr)
		return exitUsage
	}
}

func runIndexBuild(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("index build", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", ".", "対象のディレクトリ")
	exclude := new(multiFlag)
	fs.Var(exclude, "exclude", "除外するファイルやディレクトリ(gitignore 風)。繰り返し指定できる。索引に記録し、search では同じ指定のときだけ索引を使う")
	positional, err := parseInterspersed(fs, args)
	if code, ok := parseResult(err); !ok {
		return code
	}
	if len(positional) > 0 {
		fmt.Fprintf(stderr, "index build は引数を取らない: %q\n", strings.Join(positional, " "))
		return exitUsage
	}
	res, err := index.Build(*dir, index.Options{Exclude: *exclude})
	if err != nil {
		fmt.Fprintf(stderr, "エラー: %v\n", err)
		if errors.Is(err, source.ErrInvalidPattern) {
			return exitUsage
		}
		return exitError
	}
	fmt.Fprintf(stdout, "索引を作った: %d 件(読み飛ばし %d 件、警告 %d 件)、%.1f 秒。%s\n",
		res.Notes, res.Skipped, res.Warnings, res.Elapsed.Seconds(), index.Path(*dir))
	return exitOK
}

func runIndexUpdate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("index update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", ".", "対象のディレクトリ")
	stdin := fs.Bool("stdin", false, "標準入力の各行を、変更したパスとして読む(git diff --name-status の出力でもよい)")
	positional, err := parseInterspersed(fs, args)
	if code, ok := parseResult(err); !ok {
		return code
	}
	var raw []string
	raw = append(raw, positional...)
	if *stdin {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintf(stderr, "エラー: 標準入力を読めない: %v\n", err)
			return exitError
		}
		raw = append(raw, index.ParseChangeList(string(b))...)
	}
	var paths []string
	outside := 0
	for _, p := range raw {
		if rel, ok := index.RelativeTo(*dir, p); ok {
			paths = append(paths, rel)
		} else {
			outside++
		}
	}
	if len(raw) == 0 {
		fmt.Fprintln(stderr, "index update には、PATH か --stdin が要る")
		return exitUsage
	}
	res, err := index.Update(*dir, paths)
	if err != nil {
		fmt.Fprintf(stderr, "エラー: %v\n", err)
		if errors.Is(err, index.ErrNoIndex) {
			fmt.Fprintln(stderr, "先に okf-lens index build で、索引を作る")
		}
		return exitError
	}
	fmt.Fprintf(stdout, "索引を更新した: 追加か更新 %d 件、削除 %d 件、対象外 %d 件、%.2f 秒\n",
		res.Upserted, res.Deleted, res.Ignored+outside, res.Elapsed.Seconds())
	return exitOK
}
