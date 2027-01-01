package files

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io/fs"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
)

func (r *Root) writers() []tool.Tool {
	out := []tool.Tool{}
	for _, t := range []*one{
		{
			name: "write", about: "Writes a whole text file, new or in place of the old one. Folders that are missing are made.",
			schema: `{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}},"required":["path","content"],"additionalProperties":false}`,
			next:   written,
		},
		{
			name: "edit", about: "Changes a text file: old is replaced by new. old has to stand in the file exactly once, unless all is true.",
			schema: `{"type":"object","properties":{"path":{"type":"string"},"old":{"type":"string"},"new":{"type":"string"},"all":{"type":"boolean"}},"required":["path","old","new"],"additionalProperties":false}`,
			next:   edited,
		},
	} {
		t.root, t.effect, t.writes = r, log.EffectRepeat, true
		t.run = t.write
		out = append(out, t)
	}
	return out
}

func written(args jsontext.Value, _ []byte, _ bool) ([]byte, error) {
	var v struct {
		Path    string  `json:"path"`
		Content *string `json:"content"`
	}
	if err := parse(args, &v); err != nil {
		return nil, err
	}
	if v.Content == nil {
		return nil, &tool.Failed{Text: "The arguments do not fit the schema: content is missing."}
	}
	return []byte(*v.Content), nil
}

func edited(args jsontext.Value, old []byte, had bool) ([]byte, error) {
	var v struct {
		Path string `json:"path"`
		Old  string `json:"old"`
		New  string `json:"new"`
		All  bool   `json:"all"`
	}
	if err := parse(args, &v); err != nil {
		return nil, err
	}
	if !had {
		return nil, failed(fs.ErrNotExist)
	}
	n := bytes.Count(old, []byte(v.Old))
	switch {
	case v.Old == "":
		return nil, &tool.Failed{Text: "old is empty."}
	case !isText(old):
		return nil, failed(errors.New("the file is no text"))
	case n == 0:
		return nil, &tool.Failed{Text: "old does not stand in the file. Read the file again."}
	case n > 1 && !v.All:
		return nil, &tool.Failed{Text: fmt.Sprintf("old stands in the file %d times. Give more of the text around it, or set all.", n)}
	}
	return bytes.ReplaceAll(old, []byte(v.Old), []byte(v.New)), nil
}

// Prepare asks the rules about the place where the path of a call leads to now. For a call that writes it also says what
// the file holds and what it will hold.
func (t *one) Prepare(_ context.Context, call tool.Call) (tool.Plan, error) {
	p, err := t.root.at(pathOf(call.Args), call.Paths, t.writes)
	if err != nil || !t.writes {
		return tool.Plan{}, err
	}
	c, err := t.change(p, call.Args)
	if err != nil {
		return tool.Plan{}, err
	}
	return tool.Plan{Old: c.old, Had: c.had, After: digest(c.new)}, nil
}

// Touches says what a call will do.
func (t *one) Touches(args jsontext.Value) string {
	at := pathOf(args)
	if at == "" {
		at = "."
	}
	if t.writes {
		return fmt.Sprintf("It changes the file %q.", at)
	}
	return fmt.Sprintf("It reads in %q.", at)
}

type change struct {
	old, new []byte
	had      bool
	mode     fs.FileMode
}

func (t *one) change(p place, args jsontext.Value) (change, error) {
	c := change{had: true, mode: 0o644}
	if len(p.names) == 0 {
		return c, failed(errNoFile)
	}
	old, mode, err := p.read()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		c.had = false
	case err != nil:
		return c, failed(err)
	default:
		c.old, c.mode = old, mode
	}
	c.new, err = t.next(args, c.old, c.had)
	if err == nil && len(c.new) > maxFile {
		err = failed(errLong)
	}
	return c, err
}

// write does a call. The log holds what the file was and what it was to become, so a call that runs again after a crash
// can tell whether it was done. If the file is neither of the two, nobody can.
func (t *one) write(_ context.Context, call tool.Call) (tool.Result, error) {
	p, err := t.root.at(pathOf(call.Args), call.Paths, true)
	if call.After == "" {
		if err == nil {
			_, err = t.change(p, call.Args)
		}
		if err == nil {
			err = &tool.Failed{Text: "The file changed in this moment. Nothing was written. Try again."}
		}
		return tool.Result{}, asFailed(err)
	}
	if err != nil {
		return tool.Result{}, &tool.Unknown{Err: err}
	}
	done := tool.Result{Text: fmt.Sprintf("The file %q is written.", p.path())}
	now, _, err := p.read()
	sum := ""
	if err == nil {
		sum = digest(now)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return tool.Result{}, &tool.Unknown{Err: err}
	}
	switch sum {
	case call.After:
		return done, nil
	case call.Before:
	default:
		return tool.Result{}, &tool.Unknown{Err: errors.New("the file is neither the old one nor the new one")}
	}
	c, err := t.change(p, call.Args)
	if err != nil || digest(c.new) != call.After {
		return tool.Result{}, &tool.Unknown{Err: errors.Join(errors.New("the file changed"), err)}
	}
	if err := p.write(c.new, c.mode, call.Name); err != nil {
		return tool.Result{}, failed(err)
	}
	return done, nil
}
