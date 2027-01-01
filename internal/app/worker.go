package app

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/iRavenIO/odin/pkg/version"

	root "github.com/iRavenIO/sleipnir"
	"github.com/iRavenIO/sleipnir/door"
	service "github.com/iRavenIO/sleipnir/internal/api"
	"github.com/iRavenIO/sleipnir/internal/work"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/loop"
	"github.com/iRavenIO/sleipnir/policy"
	"github.com/iRavenIO/sleipnir/tool/mcp"
)

// maxTokens is the most that one answer of a model may hold.
const maxTokens = 8192

func (p *program) newWorker() *work.Worker {
	logs := p.logs()
	return &work.Worker{
		Table: p.table(),
		Open: func(ctx context.Context, id, sealedKey string) (log.Store, error) {
			return logs.Open(ctx, id, sealedKey)
		},
		Seal: func(ctx context.Context, id, sealedKey string) (func([]byte) []byte, error) {
			seal, _, err := logs.Live(ctx, id, sealedKey)
			return seal, err
		},
		Cache: p.cache, Queue: p.queue, Wake: service.Wake,
		Max:     func() int { return int(p.settings.Int(root.SettingMaxRuns)) },
		Equip:   p.equip,
		Program: version.Release,
	}
}

// equip gives a run what its log names: its model at Huginn and its MCP servers. Without a policy each call of a tool is a
// question to the person.
func (p *program) equip(ctx context.Context, _ string, start *log.Start, store log.Store) (loop.Config, error) {
	key, err := p.settings.Secret(ctx, root.SettingKey)
	if err != nil {
		return loop.Config{}, err
	}
	defer clear(key)
	doors := doorsAt(p.baseURL+"/huginn", string(key))
	model, err := doors(start.Door)
	if err != nil {
		return loop.Config{}, err
	}
	known := p.settings.Map(root.SettingServers)
	var servers []mcp.Server
	for _, name := range serversOf(start) {
		if known[name] == "" {
			return loop.Config{}, fmt.Errorf("no setting names the MCP server %s any more", name)
		}
		servers = append(servers, mcp.Server{Name: name, URL: known[name]})
	}
	tools, err := mcp.Restore(ctx, start, store, servers, options(ctx))
	if err != nil {
		return loop.Config{}, err
	}
	return loop.Config{Door: model, Doors: doors, Tools: tools, MaxTokens: maxTokens,
		Policy: policy.Policy{Model: policy.Model{Allow: []string{start.Model}}, MCP: policy.MCP{Allow: serversOf(start)}}}, nil
}

func doorsAt(base, key string) func(name string) (door.Door, error) {
	return func(name string) (door.Door, error) {
		switch name {
		case "anthropic_messages":
			return door.NewMessages(base, key), nil
		case "openai_responses":
			return door.NewResponses(base, key), nil
		case "openai_chat":
			return door.NewChat(base, key), nil
		}
		return nil, fmt.Errorf("there is no door %q", name)
	}
}

// serversOf gives the MCP servers whose tools a run has.
func serversOf(start *log.Start) (out []string) {
	for _, ref := range slices.Concat(start.Tools, start.Hidden) {
		if rest, ok := strings.CutPrefix(ref.Name, mcp.Prefix); ok {
			if name, _, _ := strings.Cut(rest, "__"); !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	return out
}
