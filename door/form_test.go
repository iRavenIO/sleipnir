package door_test

import (
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/door/standin"
)

// Each provider reads the form in a field of its own.
func TestTheFormOfAnAnswer(t *testing.T) {
	const form = `{"type":"object"}`
	for name, c := range map[string]struct {
		open func(*testing.T) (*standin.Server, door.Door)
		want string
	}{
		"messages": {func(t *testing.T) (*standin.Server, door.Door) {
			return open(t, standin.Step{Stream: fixture(t, "done")})
		}, `"output_config":{"format":{"type":"json_schema","schema":` + form + `}}`},
		"responses": {func(t *testing.T) (*standin.Server, door.Door) {
			return openAt(t, responses, standin.Step{Stream: fixture(t, "responses_done")})
		}, `"text":{"format":{"type":"json_schema","name":"result","strict":true,"schema":` + form + `}}`},
		"chat": {func(t *testing.T) (*standin.Server, door.Door) {
			return openAt(t, chat, standin.Step{Stream: fixture(t, "chat_done")})
		}, `"response_format":{"type":"json_schema","json_schema":{"name":"result","strict":true,"schema":` + form + `}}`},
	} {
		s, d := c.open(t)
		req := ask()
		req.Form = jsontext.Value(form)
		if _, err := d.Call(t.Context(), req, options, nil); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := string(s.Requests()[0].Body); !strings.Contains(got, c.want) {
			t.Errorf("%s: got %s", name, got)
		}
	}
}
