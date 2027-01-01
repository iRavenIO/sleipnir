package files

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/policy"
	"github.com/iRavenIO/sleipnir/tool"
)

const (
	maxNames   = 2000    // that list and find give
	maxMatches = 500     // that search gives
	maxLine    = 300     // bytes of a line in search
	maxSeen    = 200_000 // how many files and folders one call looks at
	maxDepth   = 100
	maxSearch  = 5 << 20 // a larger file is not searched
)

var errFull = errors.New("there is more")

// one is a tool of this package.
type one struct {
	root   *Root
	name   string
	about  string
	schema string
	effect log.Effect
	writes bool
	run    func(ctx context.Context, call tool.Call) (tool.Result, error)
	next   func(args jsontext.Value, old []byte, had bool) ([]byte, error) // the new content, for a tool that writes
}

func (t *one) Name() string           { return t.name }
func (t *one) Description() string    { return t.about }
func (t *one) Schema() jsontext.Value { return jsontext.Value(t.schema) }
func (t *one) Effect() log.Effect     { return t.effect }

func (t *one) Run(ctx context.Context, call tool.Call) (tool.Result, error) { return t.run(ctx, call) }

// Tools gives the tools of the folder: read, list, find and search, and write and edit.
func (r *Root) Tools() []tool.Tool {
	reads := func(name, about, schema string, run func(context.Context, tool.Call) (tool.Result, error)) *one {
		return &one{root: r, name: name, about: about, schema: schema, effect: log.EffectRead, run: run}
	}
	out := []tool.Tool{
		reads("read", "Reads a text file. Paths begin at the folder of the run. line is the first line, from 1, and lines how many; without them the whole file is read.",
			`{"type":"object","properties":{"path":{"type":"string"},"line":{"type":"integer","minimum":1},"lines":{"type":"integer","minimum":1}},"required":["path"],"additionalProperties":false}`, r.read),
		reads("list", "Lists a folder. The name of a folder ends with a slash, that of a link with @.",
			`{"type":"object","properties":{"path":{"type":"string"}},"additionalProperties":false}`, r.list),
		reads("find", "Finds files and folders by name, below path. * and ? stand for letters of one name and ** for any number of folders. A pattern without a slash is compared with the last name only. The folder .git is left out.",
			`{"type":"object","properties":{"pattern":{"type":"string"},"path":{"type":"string"}},"required":["pattern"],"additionalProperties":false}`, r.byName),
		reads("search", "Finds lines that hold a text, in the files below path. With regexp the text is a regular expression. files is a pattern for their names, as for find. The folder .git is left out.",
			`{"type":"object","properties":{"text":{"type":"string"},"path":{"type":"string"},"files":{"type":"string"},"regexp":{"type":"boolean"}},"required":["text"],"additionalProperties":false}`, r.byText),
	}
	return append(out, r.writers()...)
}

func parse(args jsontext.Value, v any) error {
	if err := json.Unmarshal(args, v, json.RejectUnknownMembers(true)); err != nil {
		return &tool.Failed{Text: fmt.Sprintf("The arguments do not fit the schema: %v", err)}
	}
	return nil
}

func pathOf(args jsontext.Value) string {
	var v struct {
		Path string `json:"path"`
	}
	if json.Unmarshal(args, &v) != nil {
		return ""
	}
	return v.Path
}

func (r *Root) read(_ context.Context, call tool.Call) (tool.Result, error) {
	var v struct {
		Path  string `json:"path"`
		Line  int    `json:"line"`
		Lines int    `json:"lines"`
	}
	if err := parse(call.Args, &v); err != nil {
		return tool.Result{}, err
	}
	p, err := r.at(v.Path, call.Paths, false)
	if err != nil {
		return tool.Result{}, asFailed(err)
	}
	data, _, err := p.read()
	if err != nil {
		return tool.Result{}, failed(err)
	}
	outside := call.Paths.IsStranger(p.path())
	if !isText(data) {
		return tool.Result{}, failed(errors.New("the file is no text"))
	}
	if v.Line <= 1 && v.Lines <= 0 {
		return tool.Result{Text: string(data), Outside: outside}, nil
	}
	lines := strings.SplitAfter(string(data), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	from := max(v.Line, 1)
	if from > len(lines) {
		return tool.Result{}, failed(fmt.Errorf("the file has %d lines", len(lines)))
	}
	to := len(lines)
	if v.Lines > 0 && v.Lines < to-from+1 {
		to = from + v.Lines - 1
	}
	return tool.Result{Text: fmt.Sprintf("[Lines %d to %d of %d.]\n%s", from, to, len(lines), strings.Join(lines[from-1:to], "")), Outside: outside}, nil
}

func isText(data []byte) bool { return utf8.Valid(data) && !bytes.ContainsRune(data, 0) }

// asFailed is for a call that has begun: that it was denied is then a plain failure.
func asFailed(err error) error {
	var denied *tool.Denied
	if errors.As(err, &denied) {
		return &tool.Failed{Text: denied.Text}
	}
	return err
}

// folder opens the folder of a call.
func (r *Root) folder(at string, rules policy.Paths) (place, *os.Root, error) {
	p, err := r.at(at, rules, false)
	if err != nil {
		return p, nil, asFailed(err)
	}
	dir, err := openDir(p.root, p.names, false)
	if err != nil {
		return p, nil, failed(err)
	}
	return p, dir, nil
}

// entries gives the names in a folder in their order, without those that a rule denies.
func entries(dir *os.Root, at string, rules policy.Paths) ([]fs.DirEntry, error) {
	f, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	list, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	list = slices.DeleteFunc(list, func(e fs.DirEntry) bool {
		return strings.HasPrefix(e.Name(), ownPrefix) || !rules.MayRead(path.Join(at, e.Name()))
	})
	slices.SortFunc(list, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return list, nil
}

// shown is a name as the model reads it. One that could pass for two lines stands in quotes.
func shown(name string, mode fs.FileMode) string {
	if !utf8.ValidString(name) || strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		name = fmt.Sprintf("%q", name)
	}
	switch {
	case mode.IsDir():
		return name + "/"
	case mode&fs.ModeSymlink != 0:
		return name + "@"
	}
	return name
}

func (r *Root) list(_ context.Context, call tool.Call) (tool.Result, error) {
	var v struct {
		Path string `json:"path"`
	}
	if err := parse(call.Args, &v); err != nil {
		return tool.Result{}, err
	}
	p, dir, err := r.folder(v.Path, call.Paths)
	if err != nil {
		return tool.Result{}, err
	}
	defer func() { _ = dir.Close() }()
	list, err := entries(dir, p.path(), call.Paths)
	if err != nil {
		return tool.Result{}, failed(err)
	}
	res := tool.Result{Outside: call.Paths.IsStranger(p.path())}
	lines := []string{}
	for _, e := range list {
		if len(lines) == maxNames {
			lines = append(lines, fmt.Sprintf("[%d more were left out.]", len(list)-maxNames))
			break
		}
		lines = append(lines, shown(e.Name(), e.Type()))
		res.Outside = res.Outside || call.Paths.IsStranger(path.Join(p.path(), e.Name()))
	}
	if res.Text = strings.Join(lines, "\n"); res.Text == "" {
		res.Text = "[The folder is empty.]"
	}
	return res, nil
}

// walk goes through all that lies below a folder and follows no link. visit gets the open folder, the path from the
// first folder and the whole path.
func walk(ctx context.Context, dir *os.Root, whole string, rules policy.Paths, visit func(dir *os.Root, e fs.DirEntry, from, whole string) error) error {
	seen := 0
	var into func(dir *os.Root, from, whole string, depth int) error
	into = func(dir *os.Root, from, whole string, depth int) error {
		list, err := entries(dir, whole, rules)
		if err != nil {
			return nil // a folder that cannot be read holds nothing that can be given
		}
		for _, e := range list {
			if err := ctx.Err(); err != nil {
				return err
			}
			if seen++; seen > maxSeen {
				return errFull
			}
			if e.IsDir() && e.Name() == ".git" {
				continue
			}
			from, whole := path.Join(from, e.Name()), path.Join(whole, e.Name())
			if err := visit(dir, e, from, whole); err != nil {
				return err
			}
			if !e.IsDir() || depth == maxDepth {
				continue
			}
			child, err := openChild(dir, e.Name())
			if err != nil {
				continue
			}
			err = into(child, from, whole, depth+1)
			_ = child.Close()
			if err != nil {
				return err
			}
		}
		return nil
	}
	return into(dir, "", whole, 0)
}

// namePattern compares the last name with a pattern without a slash, and else the path.
func namePattern(pattern string) (func(from string) bool, error) {
	names := strings.Split(strings.Trim(pattern, "/"), "/")
	for _, n := range names {
		if _, err := path.Match(n, ""); err != nil {
			return nil, &tool.Failed{Text: "The pattern is broken."}
		}
	}
	if !strings.Contains(pattern, "/") && pattern != "**" {
		return func(from string) bool { ok, _ := path.Match(pattern, path.Base(from)); return ok }, nil
	}
	return func(from string) bool { return same(names, strings.Split(from, "/")) }, nil
}

func same(pattern, names []string) bool {
	if len(pattern) == 0 {
		return len(names) == 0
	}
	if pattern[0] == "**" {
		rest := pattern[1:]
		for len(rest) > 0 && rest[0] == "**" {
			rest = rest[1:]
		}
		for i := range len(names) + 1 {
			if same(rest, names[i:]) {
				return true
			}
		}
		return false
	}
	if len(names) == 0 {
		return false
	}
	ok, _ := path.Match(pattern[0], names[0])
	return ok && same(pattern[1:], names[1:])
}

func (r *Root) byName(ctx context.Context, call tool.Call) (tool.Result, error) {
	var v struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
	}
	if err := parse(call.Args, &v); err != nil {
		return tool.Result{}, err
	}
	fits, err := namePattern(v.Pattern)
	if err != nil {
		return tool.Result{}, err
	}
	return r.each(ctx, call, v.Path, maxNames, func(_ *os.Root, e fs.DirEntry, from, whole string) []string {
		if !fits(from) {
			return nil
		}
		return []string{shown(whole, e.Type())}
	})
}

func (r *Root) byText(ctx context.Context, call tool.Call) (tool.Result, error) {
	var v struct {
		Text   string `json:"text"`
		Path   string `json:"path"`
		Files  string `json:"files"`
		Regexp bool   `json:"regexp"`
	}
	if err := parse(call.Args, &v); err != nil {
		return tool.Result{}, err
	}
	if v.Text == "" {
		return tool.Result{}, &tool.Failed{Text: "The text is empty."}
	}
	if !v.Regexp {
		v.Text = regexp.QuoteMeta(v.Text)
	}
	want, err := regexp.Compile(v.Text)
	if err != nil {
		return tool.Result{}, &tool.Failed{Text: fmt.Sprintf("The regular expression is broken: %v", err)}
	}
	fits := func(string) bool { return true }
	if v.Files != "" {
		if fits, err = namePattern(v.Files); err != nil {
			return tool.Result{}, err
		}
	}
	return r.each(ctx, call, v.Path, maxMatches, func(dir *os.Root, e fs.DirEntry, from, whole string) []string {
		if !e.Type().IsRegular() || !fits(from) {
			return nil
		}
		data, _, err := readFile(dir, e.Name(), maxSearch)
		if err != nil || !isText(data) {
			return nil
		}
		var out []string
		n := 0
		for line := range strings.Lines(string(data)) {
			n++
			line = strings.TrimRight(line, "\r\n")
			if !want.MatchString(line) {
				continue
			}
			if len(line) > maxLine {
				line = strings.ToValidUTF8(line[:maxLine], "") + "..."
			}
			if out = append(out, fmt.Sprintf("%s:%d: %s", shown(whole, 0), n, line)); len(out) > maxMatches {
				break
			}
		}
		return out
	})
}

// each goes through the files below a path and gathers lines about them.
func (r *Root) each(ctx context.Context, call tool.Call, at string, most int, about func(dir *os.Root, e fs.DirEntry, from, whole string) []string) (tool.Result, error) {
	p, dir, err := r.folder(at, call.Paths)
	if err != nil {
		return tool.Result{}, err
	}
	defer func() { _ = dir.Close() }()
	res := tool.Result{}
	lines := []string{}
	err = walk(ctx, dir, p.path(), call.Paths, func(dir *os.Root, e fs.DirEntry, from, whole string) error {
		found := about(dir, e, from, whole)
		if len(found) > 0 && call.Paths.IsStranger(whole) {
			res.Outside = true
		}
		if lines = append(lines, found...); len(lines) > most {
			lines = lines[:most]
			return errFull
		}
		return nil
	})
	if err != nil && !errors.Is(err, errFull) {
		return tool.Result{}, err
	}
	if len(lines) == 0 {
		lines = []string{"[Nothing was found.]"}
	}
	if err != nil {
		lines = append(lines, "[There may be more. Ask for less at once.]")
	}
	res.Text = strings.Join(lines, "\n")
	return res, nil
}
