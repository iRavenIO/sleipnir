package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/iRavenIO/sleipnir/log"
)

// stateFile is a log.HeadKeeper in a file that only grows. Each line holds the id of a run and a number, and the highest
// one counts. Several programs can write to it at once, because each line is one write at its end.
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
	if _, err := fmt.Fprintf(s.file, "\n%s %d\n", run, seq); err != nil {
		return err
	}
	return s.file.Sync()
}

func (s *stateFile) Last(ctx context.Context, run string) (seq uint64, known bool, err error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	file, err := os.Open(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = file.Close() }()
	lines := bufio.NewScanner(file)
	for lines.Scan() {
		name, number, _ := strings.Cut(lines.Text(), " ")
		if n, err := strconv.ParseUint(number, 10, 64); err == nil && name == run {
			seq, known = max(seq, n), true
		}
	}
	return seq, known, lines.Err()
}

func (s *stateFile) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return nil
	}
	return s.file.Close()
}
