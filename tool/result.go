package tool

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"unicode/utf8"

	"github.com/iRavenIO/sleipnir/log"
)

// ReadResultName is the name of ReadResult. No other tool of a run can have it.
const ReadResultName = "read_result"

// MaxRead is how many bytes one call of ReadResult gives. With its heading such a part is never cut again.
const MaxRead = 15 << 10

// ReadResult gives a part of a text that was too long for a request: a result of a tool, or a message of the person.
type ReadResult struct {
	// Get gives up to length bytes of the text from offset on, and the size of the whole. It gives a Failed for a ref that
	// the run does not know. Past the end it gives nothing.
	Get func(ctx context.Context, ref string, offset, length int64) (part []byte, size int64, err error)
}

func (ReadResult) Name() string { return ReadResultName }

func (ReadResult) Description() string {
	return "Reads a part of a long text of this run that was cut or left out. ref is the reference that stands there, offset the first byte, from 0. " +
		fmt.Sprintf("One call gives at most %d bytes and says where the next part begins.", MaxRead)
}

func (ReadResult) Schema() jsontext.Value {
	return jsontext.Value(`{"type":"object","properties":{"ref":{"type":"string"},"offset":{"type":"integer","minimum":0},"length":{"type":"integer","minimum":1}},"required":["ref"],"additionalProperties":false}`)
}

func (ReadResult) Effect() log.Effect { return log.EffectRead }

func (t ReadResult) Run(ctx context.Context, call Call) (Result, error) {
	var args struct {
		Ref    string `json:"ref"`
		Offset int64  `json:"offset"`
		Length int64  `json:"length"`
	}
	if err := json.Unmarshal(call.Args, &args, json.RejectUnknownMembers(true)); err != nil {
		return Result{}, &Failed{fmt.Sprintf("The arguments do not fit the schema: %v", err)}
	}
	if args.Offset < 0 || args.Length < 0 {
		return Result{}, &Failed{"offset and length cannot be under 0."}
	}
	if args.Length == 0 || args.Length > MaxRead {
		args.Length = MaxRead
	}
	part, size, err := t.Get(ctx, args.Ref, args.Offset, args.Length)
	if err != nil {
		return Result{}, err
	}
	if len(part) == 0 {
		return Result{}, &Failed{fmt.Sprintf("Nothing stands at byte %d. The text has %d bytes.", args.Offset, size)}
	}
	end := args.Offset + int64(len(part))
	if end < size {
		if whole := wholeLetters(part); whole > 0 {
			part, end = part[:whole], args.Offset+int64(whole)
		}
	}
	rest := "This is the end."
	if end < size {
		rest = fmt.Sprintf("The next part begins at %d.", end)
	}
	return Result{Text: fmt.Sprintf("[Bytes %d to %d of %d. %s]\n%s", args.Offset, end, size, rest, part)}, nil
}

// wholeLetters is the length of b without a letter that is cut at its end.
func wholeLetters(b []byte) int {
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return i
			}
			break
		}
	}
	return len(b)
}
