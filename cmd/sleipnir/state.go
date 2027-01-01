package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
)

// stateFile is a log.HeadKeeper in a file that only grows. A line holds the id of a run and a number, and the highest one
// counts, or the id of a question and the digest of what it was about.
// Several programs can write to it at once, because each line is one write at its end.
type stateFile struct {
	path string
	mu   sync.Mutex
	file *os.File
}

var _ log.HeadKeeper = (*stateFile)(nil)

func (s *stateFile) Note(ctx context.Context, run string, seq uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.write(run, strconv.FormatUint(seq, 10))
}

// NoteAsk keeps what a question was about when it was shown. The log lies where others may write, and a yes must not
// come to hold for another call than the one that the person saw.
func (s *stateFile) NoteAsk(ctx context.Context, a log.Ask) error {
	if known, err := s.HasAsk(ctx, a); known || err != nil {
		return err
	}
	return s.write(a.Ask, aboutAsk(a))
}

// HasAsk says whether this very question was shown.
func (s *stateFile) HasAsk(ctx context.Context, a log.Ask) (known bool, err error) {
	about := aboutAsk(a)
	err = s.each(ctx, a.Ask, func(value string) { known = known || value == about })
	return known, err
}

func aboutAsk(a log.Ask) string {
	about := a.Args
	if a.Tool == tool.AskName {
		about = a.Touches // the question itself
	}
	sum := sha256.Sum256([]byte(a.Tool + "\x00" + about))
	return hex.EncodeToString(sum[:])
}

func (s *stateFile) write(name, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		file, err := os.OpenFile(s.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		s.file = file
		if folder, err := os.Open(filepath.Dir(s.path)); err == nil {
			err = folder.Sync()
			_ = folder.Close()
			if err != nil {
				return err
			}
		}
	}
	// A crash can leave half a line. The newline in front keeps this one apart from it.
	if _, err := fmt.Fprintf(s.file, "\n%s %s\n", name, value); err != nil {
		return err
	}
	return s.file.Sync()
}

func (s *stateFile) Last(ctx context.Context, run string) (seq uint64, known bool, err error) {
	err = s.each(ctx, run, func(value string) {
		if n, err := strconv.ParseUint(value, 10, 64); err == nil {
			seq, known = max(seq, n), true
		}
	})
	return seq, known, err
}

// each gives the values that stand behind a name.
func (s *stateFile) each(ctx context.Context, name string, give func(value string)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	file, err := os.Open(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	lines := bufio.NewScanner(file)
	for lines.Scan() {
		if of, value, ok := strings.Cut(lines.Text(), " "); ok && of == name {
			give(value)
		}
	}
	return lines.Err()
}

func (s *stateFile) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return nil
	}
	return s.file.Close()
}
