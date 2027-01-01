package main

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/iRavenIO/sleipnir/tool/host"
)

// parent asks the program that started this one. Each request is a line of the output, and the answer is a line of the
// input with the same id.
type parent struct {
	show *show

	mu    sync.Mutex
	gone  bool
	last  int
	waits map[string]chan host.Answer // closed without an answer when none can come
}

func (p *parent) ask(ctx context.Context, r host.Request) (host.Answer, error) {
	p.mu.Lock()
	if p.gone {
		p.mu.Unlock()
		return host.Answer{}, host.ErrNotSent
	}
	p.last++
	id, answer := fmt.Sprintf("h%d", p.last), make(chan host.Answer, 1)
	if p.waits == nil {
		p.waits = map[string]chan host.Answer{}
	}
	p.waits[id] = answer
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		delete(p.waits, id)
	}()

	p.show.line(struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		host.Request
	}{"host", id, r})
	select {
	case a, ok := <-answer:
		if !ok {
			return a, errors.New("the answer was lost")
		}
		return a, nil
	case <-ctx.Done():
		return host.Answer{}, context.Cause(ctx)
	}
}

func (p *parent) answer(id string, a host.Answer) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	answer, ok := p.waits[id]
	if !ok {
		return fmt.Errorf("no call waits for the host answer %.80q", id)
	}
	delete(p.waits, id)
	switch a.Outcome {
	case host.Done, host.Failed, host.Unknown:
		answer <- a
		return nil
	}
	close(answer)
	return errors.New("the outcome of a host answer is done, error or unknown")
}

// lose ends the wait of every request: one of their answers may have been in a line that nobody can read, or the input
// has ended.
func (p *parent) lose(gone bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gone = p.gone || gone
	for id, answer := range p.waits {
		close(answer)
		delete(p.waits, id)
	}
}
