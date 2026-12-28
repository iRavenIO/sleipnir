package door

import (
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/iRavenIO/sleipnir/log"
)

// This file holds what the doors openai_responses and openai_chat share.

// system joins the system texts into one. Some models behind these doors take only one system message.
func system(req *Request) string {
	var texts []string
	for _, s := range append([]string{req.System1}, req.System2...) {
		if s != "" {
			texts = append(texts, s)
		}
	}
	return strings.Join(texts, "\n\n")
}

// resultText is the text of a result. These doors have no member that says that a call failed, so the text says it.
func resultText(b Block) string {
	if b.IsError {
		return "Error: " + b.Text
	}
	return b.Text
}

func marshalBody(v any) ([]byte, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRequest, err)
	}
	return body, nil
}

type openAITokenDetails struct {
	Cached     int `json:"cached_tokens"`
	CacheWrite int `json:"cache_write_tokens"`
}

// openAIUsage reads the counts of both doors, which differ in their names only.
type openAIUsage struct {
	Input         int                `json:"input_tokens"`
	InputDetails  openAITokenDetails `json:"input_tokens_details"`
	Output        int                `json:"output_tokens"`
	Prompt        int                `json:"prompt_tokens"`
	PromptDetails openAITokenDetails `json:"prompt_tokens_details"`
	Completion    int                `json:"completion_tokens"`
}

// neutral takes what came from the cache or went into it out of the input, as log.Usage counts them apart.
func (u openAIUsage) neutral() (log.Usage, error) {
	d := openAITokenDetails{u.InputDetails.Cached + u.PromptDetails.Cached, u.InputDetails.CacheWrite + u.PromptDetails.CacheWrite}
	out := log.Usage{Input: u.Input + u.Prompt - d.Cached - d.CacheWrite, Output: u.Output + u.Completion, CacheRead: d.Cached, CacheWrite: d.CacheWrite}
	if out.Input < 0 || out.Output < 0 || out.CacheRead < 0 || out.CacheWrite < 0 {
		return log.Usage{}, fmt.Errorf("%w: its counts of tokens make no sense", ErrAnswer)
	}
	return out, nil
}
