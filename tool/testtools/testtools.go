// Package testtools holds tools for tests that count how often they ran and who ran beside them.
package testtools

import (
	"context"
	"encoding/json/jsontext"
	"sync"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
)

// Bench is where the tools of one test run. It sees which run at the same time. The zero value is ready.
type Bench struct {
	mu      sync.Mutex
	active  int
	alone   bool
	most    int
	clashes int
}

// Most is the largest number of calls that ran at once.
func (b *Bench) Most() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.most
}

// Clashes is how often a call ran beside one that must run alone.
func (b *Bench) Clashes() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.clashes
}

func (b *Bench) enter(alone bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.alone || (alone && b.active > 0) {
		b.clashes++
	}
	b.active++
	b.alone = b.alone || alone
	b.most = max(b.most, b.active)
}

func (b *Bench) leave(alone bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.active--
	if alone {
		b.alone = false
	}
}

// Func is what a tool does. n is the number of the run of this tool, from 1.
type Func func(ctx context.Context, n int, call tool.Call) (tool.Result, error)

// Tool is a tool for tests.
type Tool struct {
	name   string
	effect log.Effect
	bench  *Bench
	do     Func

	mu    sync.Mutex
	calls []tool.Call
}

// New gives a tool on the bench. Without a function it gives back its arguments.
func (b *Bench) New(name string, effect log.Effect, do Func) *Tool {
	if do == nil {
		do = func(_ context.Context, _ int, call tool.Call) (tool.Result, error) {
			return tool.Result{Text: string(call.Args)}, nil
		}
	}
	return &Tool{name: name, effect: effect, bench: b, do: do}
}

func (t *Tool) Name() string           { return t.name }
func (t *Tool) Description() string    { return "A tool for tests." }
func (t *Tool) Schema() jsontext.Value { return jsontext.Value(`{"type":"object"}`) }
func (t *Tool) Effect() log.Effect     { return t.effect }

func (t *Tool) Run(ctx context.Context, call tool.Call) (tool.Result, error) {
	alone := t.effect != log.EffectRead
	t.bench.enter(alone)
	defer t.bench.leave(alone)
	t.mu.Lock()
	t.calls = append(t.calls, call)
	n := len(t.calls)
	t.mu.Unlock()
	return t.do(ctx, n, call)
}

// Runs is how often the tool ran.
func (t *Tool) Runs() int { return len(t.Calls()) }

// Calls gives the calls that ran, in the order in which they began.
func (t *Tool) Calls() []tool.Call {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]tool.Call(nil), t.calls...)
}
