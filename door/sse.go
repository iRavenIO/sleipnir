package door

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
)

// readEvents reads a stream of server-sent events and gives the data of each to take, until take says that it is done.
// Every byte that was read stands in raw afterwards. A stream that ends before take is done is ErrCut, and an event
// without the empty line behind it does not count.
func readEvents(r io.Reader, raw *bytes.Buffer, take func(data []byte) (done bool, err error)) error {
	br := bufio.NewReader(r)
	var data []byte
	has := false
	for {
		start := raw.Len()
		if err := readLine(br, raw); err != nil {
			return err
		}
		line := bytes.TrimSuffix(raw.Bytes()[start:raw.Len()-1], []byte("\r"))
		if len(line) == 0 {
			if has {
				done, err := take(data)
				if done || err != nil {
					return err
				}
			}
			data, has = data[:0], false
			continue
		}
		// The name of the event stands in its data too, so the other fields say nothing new.
		name, value, _ := bytes.Cut(line, []byte(":"))
		if string(name) != "data" {
			continue
		}
		if has {
			data = append(data, '\n')
		}
		data = append(data, bytes.TrimPrefix(value, []byte(" "))...)
		has = true
	}
}

// readLine adds one line with its end to raw.
func readLine(br *bufio.Reader, raw *bytes.Buffer) error {
	for {
		part, err := br.ReadSlice('\n')
		if raw.Len()+len(part) > MaxAnswer {
			return ErrTooLong
		}
		raw.Write(part)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, bufio.ErrBufferFull):
		case errors.Is(err, io.EOF):
			return ErrCut
		default:
			return fmt.Errorf("%w: %w", ErrCut, err)
		}
	}
}
