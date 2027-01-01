package tool

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestReadResult(t *testing.T) {
	// Every letter has two bytes, and the heading of a part says where the next one begins.
	text := strings.Repeat("é", MaxRead)
	read := ReadResult{Get: func(_ context.Context, ref string, offset, length int64) ([]byte, int64, error) {
		if ref != "x" {
			return nil, 0, &Failed{"no such ref"}
		}
		from := min(offset, int64(len(text)))
		return []byte(text[from:min(from+length, int64(len(text)))]), int64(len(text)), nil
	}}
	var got strings.Builder
	next := 0
	for calls := 0; next >= 0; calls++ {
		if calls > 3 {
			t.Fatal("it does not come to the end")
		}
		r, err := read.Run(t.Context(), Call{Args: jsontext.Value(fmt.Sprintf(`{"ref":"x","offset":%d,"length":1000000}`, next))})
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Text) > MaxRead+200 {
			t.Errorf("a part has %d bytes", len(r.Text))
		}
		head, part, _ := strings.Cut(r.Text, "\n")
		got.WriteString(part)
		if _, err := fmt.Sscanf(head[strings.Index(head, ". ")+2:], "The next part begins at %d.", &next); err != nil {
			next = -1
		}
	}
	if got.String() != text {
		t.Errorf("the parts together are another text, of %d bytes", got.Len())
	}

	for _, args := range []string{`{}`, `{"ref":"y"}`, `{"ref":"x","offset":-1}`, `{"ref":"x","length":-1}`, `{"ref":"x","offset":99999999}`, `{"ref":"x","more":1}`, `{"ref":1}`} {
		var failed *Failed
		if _, err := read.Run(t.Context(), Call{Args: jsontext.Value(args)}); !errors.As(err, &failed) {
			t.Errorf("%s: got %v", args, err)
		}
	}
	// A letter that is cut off in the middle waits for the next part. Bytes that are no letters do not stop the reading.
	for in, want := range map[string]int{"aé": 3, "a\xc3": 1, "a\xe2\x82": 1, "\xff\xff": 2, "\x80\x80\x80\x80\x80": 5, "": 0} {
		if n := wholeLetters([]byte(in)); n != want {
			t.Errorf("%q: %d, want %d", in, n, want)
		}
	}
}
