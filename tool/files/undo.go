package files

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io/fs"

	"github.com/iRavenIO/sleipnir/log"
)

// Blobs gives the old contents.
type Blobs interface {
	GetBlob(ctx context.Context, sha256 string, offset, length int64) ([]byte, error)
}

// Undone says what became of one file.
type Undone struct {
	Path string
	// Err is why the file was left as it is. Nil means that it holds what it held before the run.
	Err error
}

// ErrChanged says that somebody else has changed a file since the run wrote it.
var ErrChanged = errors.New("the file was changed by somebody else")

// step is one write of a run. An empty digest stands for no file.
type step struct {
	before, after string
	sure          bool // the log says that it was done
}

// Undo puts back every file that a run has written, the last one first. A file that somebody else has changed stays as
// it is. Folders that the run made stay too. Done twice, it changes nothing the second time.
func (r *Root) Undo(ctx context.Context, entries []log.Entry, blobs Blobs) ([]Undone, error) {
	args := map[log.CallRef]string{}
	starts := map[uint64]*log.ToolStart{}
	ends := map[uint64]log.Outcome{}
	for _, e := range entries {
		switch body := e.Body.(type) {
		case *log.Assistant:
			for i, b := range body.Blocks {
				if b.Type == log.BlockToolCall {
					args[log.CallRef{Answer: e.Seq, Block: i}] = b.Args
				}
			}
		case *log.ToolStart:
			starts[e.Seq] = body
			if body.For.In != 0 {
				args[body.For] = body.Args
			}
		case *log.ToolEnd:
			ends[body.Start] = body.Outcome
		}
	}
	steps := map[string][]step{}
	places := map[string]place{}
	order := []string{}
	var out []Undone
	for i := len(entries) - 1; i >= 0; i-- {
		seq := entries[i].Seq
		start := starts[seq]
		if start == nil || start.After == "" || ends[seq] == log.OutcomeError {
			continue
		}
		given := pathOf(jsontext.Value(args[start.For]))
		p, err := r.find(given)
		if err != nil || p.label != "" || len(p.names) == 0 {
			out = append(out, Undone{given, errors.Join(errors.New("the path no longer leads to a file of this folder"), err)})
			continue
		}
		at := p.path()
		if _, known := places[at]; !known {
			places[at] = p
			order = append(order, at)
		}
		steps[at] = append(steps[at], step{start.Before, start.After, ends[seq] == log.OutcomeOK})
	}
	for _, at := range order {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		out = append(out, Undone{at, putBack(ctx, places[at], steps[at], blobs)})
	}
	return out, nil
}

func putBack(ctx context.Context, p place, steps []step, blobs Blobs) error {
	now, mode, err := p.read()
	sum := ""
	if err == nil {
		sum = digest(now)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	first, ok := before(sum, steps)
	switch {
	case !ok:
		return ErrChanged
	case first == sum:
		return nil
	case first == "":
		return p.remove()
	}
	old, err := blobs.GetBlob(ctx, first, 0, -1)
	if err != nil {
		return fmt.Errorf("the old content: %w", err)
	}
	if digest(old) != first {
		return errors.New("the old content is damaged")
	}
	if sum == "" {
		mode = 0o644
	}
	return p.write(old, mode, "undo")
}

// before gives what a file held before the steps, which stand with the last one first. ok is false if the file is none
// of what the steps made, or if somebody else wrote between two of them.
func before(now string, steps []step) (string, bool) {
	for i := range steps {
		if at, ok := back(now, steps[i:]); ok {
			return at, true
		}
	}
	return now, now == steps[len(steps)-1].before
}

func back(now string, steps []step) (string, bool) {
	moved := false
	for _, s := range steps {
		switch {
		case now == s.after:
			now, moved = s.before, true
		case !s.sure && now == s.before: // it was never done
		default:
			return "", false
		}
	}
	return now, moved
}
