package standin

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"reflect"
	"strings"
)

func bearer(r *http.Request) *refusal {
	if key, ok := strings.CutPrefix(r.Header.Get("authorization"), "Bearer "); !ok || key == "" {
		return &refusal{http.StatusUnauthorized, "invalid_request_error", "You didn't provide an API key."}
	}
	return nil
}

func checkTools(tools []map[string]any) *refusal {
	for i, t := range tools {
		if name, _ := t["name"].(string); name == "" {
			return bad("tools[%d]: a function has a name", i)
		}
		if _, ok := t["parameters"].(map[string]any); !ok {
			return bad("tools[%d].parameters: expected an object", i)
		}
	}
	return nil
}

// checkResponses refuses what the provider refuses, and a request that would leave something at the provider.
func (s *Server) checkResponses(r *http.Request, body []byte) (conversation, *refusal) {
	var none conversation
	if no := bearer(r); no != nil {
		return none, no
	}
	var v struct {
		Model  string           `json:"model"`
		Max    int              `json:"max_output_tokens"`
		Stream bool             `json:"stream"`
		Store  *bool            `json:"store"`
		Tools  []map[string]any `json:"tools"`
		Input  []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return none, bad("%v", err)
	}
	if v.Model == "" || v.Max < 1 || !v.Stream || v.Store == nil || *v.Store || len(v.Input) == 0 {
		return none, bad("model, max_output_tokens, stream, store: false and input are required here")
	}
	if no := checkTools(v.Tools); no != nil {
		return none, no
	}
	now := conversation{Tools: any(v.Tools)}
	open := map[string]bool{}
	for i, item := range v.Input {
		id, _ := item["call_id"].(string)
		switch item["type"] {
		case "message", nil:
			if role, _ := item["role"].(string); role != "user" && role != "assistant" && role != "developer" || item["content"] == nil {
				return none, bad("input[%d]: a message has a role and a content", i)
			}
		case "function_call":
			args, ok := item["arguments"].(string)
			if name, _ := item["name"].(string); id == "" || name == "" || !ok || (args != "" && !isObject(args)) || open[id] {
				return none, bad("input[%d]: a call has an id of its own, a name and arguments", i)
			}
			open[id] = true
		case "function_call_output":
			if _, ok := item["output"].(string); !ok || !open[id] {
				return none, bad("No tool call found for function call output with call_id %s.", id)
			}
			delete(open, id)
		case "reasoning":
			if i+1 == len(v.Input) || v.Input[i+1]["type"] == "function_call_output" || v.Input[i+1]["role"] == "user" {
				return none, bad("input[%d]: the reasoning has nothing behind it", i)
			}
			s.reasoning(item, now)
		default:
			return none, bad("input[%d]: unknown type %v", i, item["type"])
		}
		now.Content = append(now.Content, content{Block: any(item)})
	}
	for id := range open {
		return none, bad("No tool output found for function call %s.", id)
	}
	return now, nil
}

// reasoning counts an item that is not the one that went out, or that stands behind something else. Earlier reasoning is a
// part of what stands before it, since the documents ask for every item.
func (s *Server) reasoning(item map[string]any, now conversation) {
	for _, g := range s.given {
		if reflect.DeepEqual(g.block, any(item)) && reflect.DeepEqual(g.before, now) {
			return
		}
	}
	s.lost++
}

func (s *Server) rememberResponses(events [][]byte, sent conversation) {
	now := conversation{sent.System, sent.Tools, append([]content(nil), sent.Content...)}
	for _, e := range events {
		_, data, ok := bytes.Cut(e, []byte("data: "))
		var v struct {
			Type string         `json:"type"`
			Item map[string]any `json:"item"`
		}
		if !ok || json.Unmarshal(data, &v) != nil || v.Type != "response.output_item.done" {
			continue
		}
		if v.Item["type"] == "reasoning" {
			before := now
			before.Content = append([]content(nil), now.Content...)
			s.given = append(s.given, given{block: any(v.Item), before: before})
		}
		now.Content = append(now.Content, content{Block: any(v.Item)})
	}
}

func isObject(s string) bool {
	var v map[string]any
	return json.Unmarshal([]byte(s), &v) == nil && v != nil
}

func checkChat(r *http.Request, body []byte) *refusal {
	if no := bearer(r); no != nil {
		return no
	}
	var v struct {
		Model  string `json:"model"`
		Max    int    `json:"max_completion_tokens"`
		Stream bool   `json:"stream"`
		Store  *bool  `json:"store"`
		Tools  []struct {
			Type     string         `json:"type"`
			Function map[string]any `json:"function"`
		} `json:"tools"`
		Messages []struct {
			Role      string `json:"role"`
			Content   any    `json:"content"`
			CallID    string `json:"tool_call_id"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return bad("%v", err)
	}
	if v.Model == "" || v.Max < 1 || !v.Stream || v.Store == nil || *v.Store || len(v.Messages) == 0 {
		return bad("model, max_completion_tokens, stream, store: false and messages are required here")
	}
	var tools []map[string]any
	for _, t := range v.Tools {
		if t.Type != "function" {
			return bad("tools: unknown type %q", t.Type)
		}
		tools = append(tools, t.Function)
	}
	if no := checkTools(tools); no != nil {
		return no
	}
	open := map[string]bool{}
	for i, m := range v.Messages {
		if len(open) > 0 && m.Role != "tool" {
			return bad("An assistant message with 'tool_calls' must be followed by tool messages responding to each 'tool_call_id'.")
		}
		if m.Content == nil && len(m.ToolCalls) == 0 {
			return bad("messages[%d]: content is required", i)
		}
		switch m.Role {
		case "system", "user":
		case "assistant":
			for _, c := range m.ToolCalls {
				if c.ID == "" || open[c.ID] || c.Type != "function" || c.Function.Name == "" || !isObject(c.Function.Arguments) {
					return bad("messages[%d]: a call has an id of its own, a name and arguments", i)
				}
				open[c.ID] = true
			}
		case "tool":
			if !open[m.CallID] {
				return bad("messages[%d]: messages with role 'tool' must be a response to a preceding message with 'tool_calls'.", i)
			}
			delete(open, m.CallID)
		default:
			return bad("messages[%d]: unknown role %q", i, m.Role)
		}
	}
	if len(open) > 0 {
		return bad("An assistant message with 'tool_calls' must be followed by tool messages responding to each 'tool_call_id'.")
	}
	return nil
}
