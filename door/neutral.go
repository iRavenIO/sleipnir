// Package door holds the neutral form in which Sleipnir speaks to a model. The form lives here and not in the package
// loop, because the loop builds it and the doors read it: loop imports door, and never the other way round.
package door

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
)

// Request is what a model is asked, in the order in which a provider's cache reads it: the tools, the two parts of the
// system text, the messages.
type Request struct {
	Tools []Tool
	// System1 is Sleipnir's own text, System2 the texts of the caller in their order.
	System1  string
	System2  []string
	Messages []Message
	// Form is a JSON schema that the provider has to hold the answer to, or nothing.
	Form jsontext.Value

	// Marks are the places where a door that takes marks lets the provider keep what stands before. They are no part of
	// Bytes.
	Marks []Mark
	// Open counts the tool calls that have no result yet. A provider refuses such a request, so it is not to be sent.
	Open int
}

// Tool is the definition of a tool. Its JSON form is the blob that the start of a log names.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Schema      jsontext.Value `json:"schema"`
}

// jsonSchema is the type of an output form at every provider, and formName the name that two of them want for it.
const (
	jsonSchema = "json_schema"
	formName   = "result"
)

// Role says who speaks in a message. The results of tools stand in a message of the user.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// Message is a list of blocks of one side. Two messages of the same side never follow each other.
type Message struct {
	Role   Role
	Blocks []Block
}

// BlockType says what a block is.
type BlockType string

const (
	BlockText       BlockType = "text"
	BlockToolCall   BlockType = "tool_call"
	BlockToolResult BlockType = "tool_result"
	BlockThinking   BlockType = "thinking"
)

// Block is one block of a message. A text has Text. A tool call has Call, Tool and Args. A tool result has Call, Text
// and IsError. Thinking has Opaque, the provider's own bytes. When a text or a call of an answer has Opaque too, a door
// sends that in place of the other members.
type Block struct {
	Type BlockType `json:"type"`
	Text string    `json:"text,omitzero"`
	// Call is the id of the call: the provider's own, or one made from it when it came before. No two calls of a request
	// share one.
	Call    string `json:"call,omitzero"`
	Tool    string `json:"tool,omitzero"`
	Args    string `json:"args,omitzero"`
	IsError bool   `json:"is_error,omitzero"`
	Opaque  []byte `json:"opaque,omitempty"`
	// Answer tells the answers in one message apart: blocks of one answer have the same number. It is no part of Bytes.
	Answer uint64 `json:"-"`
}

// Part is a part of a request that a mark can stand in.
type Part string

const (
	PartTools    Part = "tools"
	PartSystem2  Part = "system2"
	PartMessages Part = "messages"
)

// Mark stands behind one element of a part. Index is the tool, the text or the message; Block is the block of the
// message.
type Mark struct {
	Part  Part
	Index int
	Block int
}

// Bytes gives the canonical form of the request without its marks: one line of JSON for each tool, each system text,
// each change of the side that speaks and each block. No line depends on a later one, so a request that only grew at
// its end begins with the bytes of the old one.
func (r *Request) Bytes() ([]byte, error) {
	var out bytes.Buffer
	line := func(v any) error {
		if err := json.MarshalWrite(&out, v); err != nil {
			return err
		}
		return out.WriteByte('\n')
	}
	if len(r.Form) > 0 {
		if err := line(struct {
			Form jsontext.Value `json:"form"`
		}{r.Form}); err != nil {
			return nil, err
		}
	}
	for _, t := range r.Tools {
		if err := line(struct {
			Tool Tool `json:"tool"`
		}{t}); err != nil {
			return nil, err
		}
	}
	if err := line(struct {
		Text string `json:"system1"`
	}{r.System1}); err != nil {
		return nil, err
	}
	for _, s := range r.System2 {
		if err := line(struct {
			Text string `json:"system2"`
		}{s}); err != nil {
			return nil, err
		}
	}
	for _, m := range r.Messages {
		if err := line(struct {
			Role Role `json:"role"`
		}{m.Role}); err != nil {
			return nil, err
		}
		for _, b := range m.Blocks {
			if err := line(b); err != nil {
				return nil, err
			}
		}
	}
	return out.Bytes(), nil
}
