package main

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/host"
)

// desk takes what comes from the person, or from the program in their place, and puts it into the inbox of the run.
type desk struct {
	ctx   context.Context
	store log.Store
	look  func() // tells the run that something has come
	leave func() // tells the run that nobody is there any more
	show  *show
	host  *parent
	json  bool

	order       sync.Mutex // held while an item is put, so that the items stand in the order of what they change here
	mu          sync.Mutex
	open        bool      // whether the input can still bring something
	asked       *log.Ask  // the question that waits. There is one at a time
	until       time.Time // when its time is over
	interrupted bool      // an interrupt came, and no message after it
	stopped     bool
	changed     chan struct{}
}

const maxLine = log.MaxLine

// read takes the lines of the input until it ends.
func (d *desk) read(in io.Reader) {
	lines := bufio.NewScanner(in)
	lines.Buffer(make([]byte, 0, 64<<10), maxLine)
	for lines.Scan() {
		if line := lines.Text(); strings.TrimSpace(line) != "" {
			if err := d.take(line); err != nil {
				d.show.refused(err)
			}
		}
	}
	if err := lines.Err(); err != nil {
		d.show.refused(err)
	}
	d.mu.Lock()
	d.open = false
	stop := d.interrupted && !d.stopped // no message can come that it waits for
	d.mu.Unlock()
	if stop {
		if err := d.signal(log.SignalStop); err != nil {
			d.show.refused(err)
		}
	}
	d.host.lose(true)
	d.leave()
	d.change()
}

func (d *desk) take(line string) error {
	if !d.json {
		return d.takeText(line)
	}
	var v struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal([]byte(line), &v); err != nil {
		d.host.lose(false) // this may have been the answer of the host
		return err
	}
	read := func(item any) error { return json.Unmarshal([]byte(line), item, json.RejectUnknownMembers(true)) }
	switch v.Type {
	case "message":
		var m struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := read(&m); err != nil {
			return err
		}
		return d.message(&log.User{Text: m.Text})
	case "reset":
		var m struct {
			Type string `json:"type"`
			Note string `json:"note"`
		}
		if err := read(&m); err != nil {
			return err
		}
		return d.message(&log.Compact{Summary: m.Note, Reset: true})
	case "model":
		var m struct {
			Type   string `json:"type"`
			Model  string `json:"model"`
			Door   string `json:"door"`
			Window int    `json:"window"`
		}
		if err := read(&m); err != nil {
			return err
		}
		return d.put(&log.Model{Model: m.Model, Door: m.Door, Window: m.Window})
	case "answer":
		var a struct {
			Type   string      `json:"type"`
			Ask    string      `json:"ask"`
			Answer log.Verdict `json:"answer"`
			Words  string      `json:"words"`
		}
		if err := read(&a); err != nil {
			return err
		}
		return d.put(&log.Answer{Ask: a.Ask, Verdict: a.Answer, By: log.ByPerson, Words: a.Words})
	case "host_answer":
		var a struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			host.Answer
		}
		if err := read(&a); err != nil {
			a.Outcome = "" // it has come, and nobody can read it
			return errors.Join(err, d.host.answer(a.ID, a.Answer))
		}
		return d.host.answer(a.ID, a.Answer)
	case "interrupt", "stop":
		if err := read(&v); err != nil {
			return err
		}
		return d.signal(log.SignalType(v.Type))
	}
	return errors.New("the type of an item is message, reset, model, answer, host_answer, interrupt or stop")
}

const howToAnswer = "Answer yes, always (yes for the rest of this run) or no. Words behind the no go to the model."

// takeText takes a line from a terminal: an answer if a question waits, else a message.
func (d *desk) takeText(line string) error {
	d.mu.Lock()
	ask := d.asked
	if time.Now().After(d.until) {
		ask = nil
	}
	d.mu.Unlock()
	if ask == nil {
		return d.message(&log.User{Text: line})
	}
	answer := &log.Answer{Ask: ask.Ask, By: log.ByPerson}
	word, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
	switch word = strings.ToLower(word); {
	case ask.Tool == tool.AskName:
		answer.Verdict, answer.Words = log.VerdictYes, line
	case (word == "yes" || word == "y") && rest == "":
		answer.Verdict = log.VerdictYes
	case word == "always" && rest == "":
		answer.Verdict = log.VerdictYesForRun
	case word == "no" || word == "n":
		answer.Verdict, answer.Words = log.VerdictNo, strings.TrimSpace(rest)
	default:
		d.show.say(howToAnswer)
		return nil
	}
	if err := d.put(answer); err != nil {
		return err
	}
	d.mu.Lock()
	if d.asked == ask {
		d.asked = nil
	}
	d.mu.Unlock()
	return nil
}

// message puts words of the person: a message, or the note of a reset.
func (d *desk) message(body log.Body) error {
	d.order.Lock()
	defer d.order.Unlock()
	if err := d.put(body); err != nil {
		return err
	}
	d.mu.Lock()
	d.interrupted = false
	d.mu.Unlock()
	d.change()
	return nil
}

func (d *desk) put(body log.Body) error {
	data, err := log.MarshalItem(body)
	if err != nil {
		return err
	}
	if err := d.store.PutItem(d.ctx, log.NewItemID(), data); err != nil {
		return err
	}
	d.look()
	return nil
}

func (d *desk) signal(s log.SignalType) error {
	d.order.Lock()
	defer d.order.Unlock()
	d.mu.Lock()
	if s == log.SignalStop {
		d.stopped = true
	} else {
		d.interrupted = true
	}
	d.asked = nil // the signal closes it
	d.mu.Unlock()
	err := d.put(&log.Signal{Signal: s})
	d.change()
	return err
}

// press is an interrupt signal of the system. The second one in a row stops the run, and so does the first one when
// nobody can send a message after it.
func (d *desk) press() {
	d.mu.Lock()
	s := log.SignalInterrupt
	if d.interrupted || !d.open {
		s = log.SignalStop
	}
	d.mu.Unlock()
	if err := d.signal(s); err != nil {
		d.show.refused(err)
	}
}

func (d *desk) ask(a log.Ask, until time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.asked, d.until = &a, until
}

func (d *desk) change() {
	select {
	case d.changed <- struct{}{}:
	default:
	}
}

// waits says whether the run goes on after its end: a message has come, or after an interrupt one still can. It comes
// back when that is known.
func (d *desk) waits() (bool, error) {
	for {
		// This is read before the inbox, because a message stands there before it ends the pause.
		d.mu.Lock()
		paused := d.interrupted && !d.stopped && d.open
		d.mu.Unlock()
		items, err := d.store.Items(d.ctx)
		if err != nil {
			return false, err
		}
		for _, it := range items {
			if body, err := log.ParseItem(it); err == nil && (body.Kind() == log.KindUser || body.Kind() == log.KindCompact) {
				return true, nil
			}
		}
		if !paused {
			return false, nil
		}
		select {
		case <-d.changed:
		case <-d.ctx.Done():
			return false, d.ctx.Err()
		}
	}
}

// plain makes a text safe to show. A terminal obeys some characters, and others show a text in another order, so a
// model could hide what it asks for.
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || unicode.IsPrint(r) {
			return r
		}
		return '\ufffd'
	}, s)
}
