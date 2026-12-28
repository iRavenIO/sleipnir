package log

import (
	"bufio"
	"errors"
	"fmt"
	"io"
)

// ErrTorn says that the last line has no newline. Such a line was never acknowledged.
var ErrTorn = errors.New("the last line has no newline")

// LineError refuses a log and names the line.
type LineError struct {
	Line uint64
	Err  error
}

func (e *LineError) Error() string { return fmt.Sprintf("log refused at line %d: %v", e.Line, e.Err) }

func (e *LineError) Unwrap() error { return e.Err }

// Reader reads a log from its first line, or from where a chain stands.
type Reader struct {
	src   *bufio.Reader
	chain Chain
	good  int64
	err   error
}

// NewReader reads a whole log.
func NewReader(src io.Reader) *Reader { return newReader(src, Chain{}) }

func newReader(src io.Reader, chain Chain) *Reader {
	return &Reader{src: bufio.NewReader(src), chain: chain}
}

// Next gives the next entry. At the end of the log it gives io.EOF, or ErrTorn when an unfinished line stands there.
// Every other error refuses the log and comes again at each later call.
func (r *Reader) Next() (Entry, error) {
	if r.err != nil {
		return Entry{}, r.err
	}
	data, err := r.line()
	if err != nil {
		r.err = err
		return Entry{}, err
	}
	e, err := r.chain.Read(data)
	if err != nil {
		r.err = &LineError{r.chain.Next(), err}
		return Entry{}, r.err
	}
	r.good += int64(len(data)) + 1
	return e, nil
}

// line reads up to the next newline and never holds much more than MaxLine bytes.
func (r *Reader) line() ([]byte, error) {
	var data []byte
	for {
		part, err := r.src.ReadSlice('\n')
		data = append(data, part...)
		switch {
		case err == nil && len(data) <= MaxLine+1:
			return data[:len(data)-1], nil
		case len(data) > MaxLine:
			return nil, &LineError{r.chain.Next(), fmt.Errorf("the line is longer than %d bytes", MaxLine)}
		case errors.Is(err, bufio.ErrBufferFull):
		case errors.Is(err, io.EOF) && len(data) > 0:
			return nil, ErrTorn
		default:
			return nil, err
		}
	}
}

// end reads the rest of the log and gives each entry to keep. It says whether a torn line follows.
func (r *Reader) end(keep func(Entry) error) (torn bool, err error) {
	for {
		e, err := r.Next()
		switch {
		case errors.Is(err, io.EOF):
			return false, nil
		case errors.Is(err, ErrTorn):
			return true, nil
		case err != nil:
			return false, err
		}
		if err := keep(e); err != nil {
			return false, err
		}
	}
}
