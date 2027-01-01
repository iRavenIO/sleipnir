package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/iRavenIO/odin/pkg/settings"
	"github.com/iRavenIO/odin/pkg/version"

	root "github.com/iRavenIO/sleipnir"
	"github.com/iRavenIO/sleipnir/door"
	service "github.com/iRavenIO/sleipnir/internal/api"
	"github.com/iRavenIO/sleipnir/internal/cred"
	"github.com/iRavenIO/sleipnir/internal/runs"
	"github.com/iRavenIO/sleipnir/internal/trace"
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
	p.saga = &trace.Saga{Base: p.baseURL}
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
		Max:   func() int { return int(p.settings.Int(root.SettingMaxRuns)) },
		Equip: p.equip, EndCredential: p.credentials().End,
		Program: version.Release,
		Trace: func(ctx context.Context, run string, got runs.Taken, spans *trace.Run) {
			p.saga.Keep(ctx, spans, p.pass(run, got).Token)
		},
	}
}

func (p *program) pass(run string, got runs.Taken) *cred.Pass {
	pass := p.credentials().Pass(run)
	if got.Kind == runs.OwnerClient {
		pass.Client, pass.Ceiling = got.User, got.Ceiling
	}
	return pass
}

// policyOf gives the policy of a run. That of a client's run stands in its log, as the settings had it when the run was
// made. A run of a user has none yet: each call of a tool is a question to the user.
func policyOf(ctx context.Context, got runs.Taken, start *log.Start, store log.Store) (policy.Policy, error) {
	if got.Kind != runs.OwnerClient {
		return policy.Policy{Model: policy.Model{Allow: []string{start.Model}}, MCP: policy.MCP{Allow: serversOf(start)}}, nil
	}
	if len(start.Policies) != 1 {
		return policy.Policy{}, fmt.Errorf("the run of a client has %d policies", len(start.Policies))
	}
	text, err := store.GetBlob(ctx, start.Policies[0], 0, -1)
	if err != nil {
		return policy.Policy{}, err
	}
	return policy.Read(text)
}

// equip gives a run what its log names: its model at Huginn, its MCP servers and its policy.
func (p *program) equip(ctx context.Context, got runs.Taken, start *log.Start, store log.Store, spans *trace.Run) (loop.Config, error) {
	pass := p.pass(start.Run, got)
	pass.Now, pass.Tags = spans.Now, start.Tags
	doors := doorsAt(p.baseURL+"/huginn", pass)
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
	rules, err := policyOf(ctx, got, start, store)
	if err != nil {
		return loop.Config{}, err
	}
	with := options(ctx)
	with.Reads = rules.Reads
	tools, err := mcp.Restore(ctx, start, store, servers, with)
	if err != nil {
		return loop.Config{}, err
	}
	return loop.Config{Door: model, Doors: doors, Tools: tools, MaxTokens: maxTokens, Policy: rules}, nil
}

func (p *program) credentials() *cred.Keeper {
	return &cred.Keeper{Keys: p.sealer, Table: p.table(), Tenant: p.tenant,
		Heimdall: cred.Heimdall{Base: p.baseURL, Key: p.runsKey}}
}

// runsKey gives the key of the service at Heimdall, and nothing while nobody has set one.
func (p *program) runsKey(ctx context.Context) ([]byte, error) {
	key, err := p.settings.Secret(ctx, root.SettingKey)
	if errors.Is(err, settings.ErrNotSet) {
		return nil, nil
	}
	return key, err
}

func doorsAt(base string, pass *cred.Pass) func(name string) (door.Door, error) {
	return func(name string) (door.Door, error) {
		switch name {
		case "anthropic_messages":
			return pass.Door(func(key string) door.Door { return door.NewMessages(base, key) }), nil
		case "openai_responses":
			return pass.Door(func(key string) door.Door { return door.NewResponses(base, key) }), nil
		case "openai_chat":
			return pass.Door(func(key string) door.Door { return door.NewChat(base, key) }), nil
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
