package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/iRavenIO/sleipnir/door"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/policy"
	"github.com/iRavenIO/sleipnir/tool/host"
	"github.com/iRavenIO/sleipnir/tool/mcp"
)

// settings are what the flags of run say. Nothing else says anything: no file in the work folder, no variable.
type settings struct {
	task, message string
	run           string
	door          string
	url, key      string
	model         string
	maxTokens     int
	window        int
	system        []string
	root          string
	read          map[string]string
	logs, state   string
	policy        policy.Policy
	policies      []string // the digest of the policy file
	limits        log.Limits
	restored      bool
	json          bool // items of the inbox come as lines of JSON
	events        bool
	leave         bool // a question ends the program
	answer        *log.Answer
	change        *log.Model // the flags name another model than the run has
	host          []host.Spec
	mcp           []mcp.Server
	points        []string // where the program that starts this one has a say
}

// firstDoor is the door of a new run if the flags name none.
const firstDoor = "anthropic_messages"

// list is a flag that can come several times.
type list []string

func (l *list) String() string     { return strings.Join(*l, " ") }
func (l *list) Set(s string) error { *l = append(*l, s); return nil }

func readFlags(args []string, errs io.Writer) (settings, error) {
	var s settings
	var taskFile, keyFile, policyFile, input, onAsk, answer, words, hostFile, points string
	var system, read, servers list
	f := flag.NewFlagSet("run", flag.ContinueOnError)
	f.SetOutput(errs)
	f.StringVar(&s.task, "task", "", "what the run is to do")
	f.StringVar(&taskFile, "task-file", "", "a file with the task, in place of --task")
	f.StringVar(&s.run, "run", "", "the id of a run that is to go on, or of a new one. Without it a new run gets an id")
	f.StringVar(&s.message, "message", "", "a message to a run that goes on")
	f.StringVar(&s.door, "door", "", "the form of the model's interface: anthropic_messages, openai_responses or openai_chat. A new run has anthropic_messages if it says nothing else")
	f.StringVar(&s.url, "url", "", "the address of that interface, without /v1")
	f.StringVar(&keyFile, "key-file", "", "a file with the key for that address")
	f.StringVar(&s.model, "model", "", "the name of the model. A run that goes on keeps its own without it, and changes to this one with it")
	f.IntVar(&s.maxTokens, "max-tokens", 8192, "the most tokens of one answer")
	f.IntVar(&s.window, "window", 0, "how many tokens the model can hold. Without it a long run is never made shorter, and a run that goes on keeps its own")
	f.Var(&system, "system-file", "a file with a text for the system prompt. It can come several times")
	f.StringVar(&s.root, "root", "", "the folder in which the run works")
	f.Var(&read, "read", "<name>=<folder>: a further folder that the run can read as @<name>. It can come several times")
	f.StringVar(&s.logs, "log", "", "the folder for the logs of runs. It must not lie in a folder that the run can read")
	f.StringVar(&s.state, "state", "", "a file that keeps how far each run has come, outside the folder of the logs")
	f.StringVar(&policyFile, "policy", "", "a JSON file with what the run may do")
	f.IntVar(&s.limits.Turns, "turns", 0, "the most answers of the model to one message: 50, or fewer")
	f.IntVar(&s.limits.Minutes, "minutes", 0, "the most minutes that the run works: 30, or fewer")
	f.IntVar(&s.limits.ModelCalls, "model-calls", 0, "the most calls of the model: 300, or fewer")
	f.BoolVar(&s.restored, "restored", false, "the folder of the logs was put back from a copy")
	f.StringVar(&input, "input", "", "json: the input holds one item on each line, in JSON")
	f.StringVar(&onAsk, "on-ask", "", "leave: a question ends the program and not the run. The exit code is then 5")
	f.StringVar(&answer, "answer", "", "<id>=yes or <id>=no: the answer to the question with which the program left")
	f.StringVar(&words, "words", "", "a text for the model that goes with --answer")
	f.StringVar(&hostFile, "host-tools", "", "a JSON file with tools of the program that starts this one. It needs --input json")
	f.Var(&servers, "mcp", "an MCP server as <name>=<address>, whose tools the run gets. It can come several times")
	f.StringVar(&points, "host-points", "", "where the program that starts this one has a say: before_tool, after_tool, before_end, with commas between. It needs --input json")
	f.BoolVar(&s.events, "events", false, "write each entry of the log to the output")
	if err := f.Parse(args); err != nil {
		return s, err
	}
	s.json, s.leave = input == "json", onAsk == "leave"
	switch {
	case f.NArg() > 0:
		return s, fmt.Errorf("%q belongs to no flag", f.Arg(0))
	case input != "" && !s.json:
		return s, errors.New("--input can only be json")
	case onAsk != "" && !s.leave:
		return s, errors.New("--on-ask can only be leave")
	case s.leave && s.json:
		return s, errors.New("with --on-ask leave nothing is read from the input, so --input has no meaning")
	case answer != "" && s.run == "" || words != "" && answer == "":
		return s, errors.New("--answer needs --run, and --words needs --answer")
	case hostFile != "" && !s.json:
		return s, errors.New("--host-tools needs --input json, because the results come there")
	case points != "" && !s.json:
		return s, errors.New("--host-points needs --input json, because the answers come there")
	case s.model == "" && s.run == "":
		return s, errors.New("a new run needs --model")
	case s.url == "" || s.root == "" || s.logs == "" || s.state == "":
		return s, errors.New("--url, --root, --log and --state are needed")
	case s.task != "" && taskFile != "":
		return s, errors.New("give --task or --task-file")
	case s.run == "" && s.message != "":
		return s, errors.New("--message is for a run that --run names")
	case s.maxTokens < 1:
		return s, errors.New("--max-tokens is at least 1")
	}
	for _, m := range servers {
		name, address, _ := strings.Cut(m, "=")
		server := mcp.Server{Name: name, URL: address}
		if err := server.Check(); err != nil {
			return s, fmt.Errorf("--mcp: %w", err)
		}
		if slices.ContainsFunc(s.mcp, func(other mcp.Server) bool { return other.Name == name }) {
			return s, fmt.Errorf("--mcp: two servers have the name %s", name)
		}
		s.mcp = append(s.mcp, server)
	}
	if points != "" {
		s.points = strings.Split(points, ",")
	}
	for _, name := range s.points {
		if !slices.Contains([]string{beforeTool, afterTool, beforeEnd}, name) {
			return s, fmt.Errorf("--host-points: there is no point %q", name)
		}
	}
	if s.run != "" {
		if err := log.CheckRunID(s.run); err != nil {
			return s, fmt.Errorf("--run: %w", err)
		}
	}
	if answer != "" {
		id, verdict, _ := strings.Cut(answer, "=")
		s.answer = &log.Answer{Ask: id, Verdict: log.Verdict(verdict), By: log.ByPerson, Words: words}
		if _, err := log.MarshalItem(s.answer); err != nil || s.answer.Verdict == log.VerdictYesForRun {
			return s, errors.New("--answer is <id>=yes or <id>=no")
		}
	}
	for _, l := range []struct {
		name        string
		value, most int
	}{{"turns", s.limits.Turns, 50}, {"minutes", s.limits.Minutes, 30}, {"model-calls", s.limits.ModelCalls, 300}} {
		if l.value < 0 || l.value > l.most {
			return s, fmt.Errorf("--%s is 1 to %d", l.name, l.most)
		}
	}
	if u, err := url.Parse(s.url); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" {
		return s, errors.New("--url is an address such as https://example.org, without a key in it")
	}
	if _, err := s.newDoor(cmp.Or(s.door, firstDoor)); err != nil {
		return s, err
	}

	s.read = map[string]string{}
	for _, r := range read {
		name, dir, ok := strings.Cut(r, "=")
		if _, twice := s.read[name]; !ok || name == "" || dir == "" || twice {
			return s, fmt.Errorf("--read %q is not <name>=<folder>, or the name comes twice", r)
		}
		s.read[name] = dir
	}
	// What the run can read it can also give away, and what it can write would be its own rule.
	files := append([]string{s.logs, s.state, keyFile, policyFile, hostFile}, system...)
	for _, dir := range slices.Concat([]string{s.root}, slices.Collect(mapValues(s.read))) {
		for _, file := range files {
			if inside, err := isInside(file, dir); err != nil {
				return s, err
			} else if inside {
				return s, fmt.Errorf("%s lies in %s, where the run can reach it", file, dir)
			}
		}
	}
	if inside, err := isInside(s.state, s.logs); err != nil {
		return s, err
	} else if inside {
		return s, errors.New("--state lies in the folder of the logs. A copy that is put back there would put it back too")
	}

	for _, file := range system {
		text, err := os.ReadFile(file)
		if err != nil {
			return s, err
		}
		s.system = append(s.system, string(text))
	}
	if taskFile != "" {
		text, err := os.ReadFile(taskFile)
		if err != nil {
			return s, err
		}
		s.task = string(text)
	}
	if s.run == "" && strings.TrimSpace(s.task) == "" {
		return s, errors.New("a new run needs --task or --task-file")
	}
	if keyFile != "" {
		text, err := os.ReadFile(keyFile)
		if err != nil {
			return s, err
		}
		if s.key = strings.TrimSpace(string(text)); s.key == "" || strings.ContainsAny(s.key, "\r\n\x00") {
			return s, errors.New("the file of --key-file does not hold one line with a key")
		}
	}
	if policyFile != "" {
		text, err := os.ReadFile(policyFile)
		if err != nil {
			return s, err
		}
		if s.policy, err = readPolicy(text); err != nil {
			return s, fmt.Errorf("--policy: %w", err)
		}
		sum := sha256.Sum256(text)
		s.policies = []string{hex.EncodeToString(sum[:])}
	}
	if hostFile != "" {
		text, err := os.ReadFile(hostFile)
		if err != nil {
			return s, err
		}
		if s.host, err = host.Read(text); err != nil {
			return s, fmt.Errorf("--host-tools: %w", err)
		}
	}
	for _, m := range s.mcp {
		switch {
		case s.policy.MCP.Allow == nil: // whoever gives the flags gives the policy too
			for _, m := range s.mcp {
				s.policy.MCP.Allow = append(s.policy.MCP.Allow, m.Name)
			}
		case !slices.Contains(s.policy.MCP.Allow, m.Name):
			return s, fmt.Errorf("--mcp: agent.mcp.allow does not name the server %s", m.Name)
		}
	}
	return s, nil
}

func mapValues(m map[string]string) func(func(string) bool) {
	return func(yield func(string) bool) {
		for _, v := range m {
			if !yield(v) {
				return
			}
		}
	}
}

func (s *settings) newDoor(name string) (door.Door, error) {
	switch name {
	case "anthropic_messages":
		return door.NewMessages(s.url, s.key), nil
	case "openai_responses":
		return door.NewResponses(s.url, s.key), nil
	case "openai_chat":
		return door.NewChat(s.url, s.key), nil
	}
	return nil, fmt.Errorf("there is no door %q", name)
}

// isInside says whether a file, which need not exist yet, lies in a folder or is that folder. It compares the folders
// themselves and not their names, because a link or another case of letters gives one folder two names.
func isInside(file, dir string) (bool, error) {
	if file == "" {
		return false, nil
	}
	folder, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil // nothing lies in it yet
	}
	if err != nil {
		return false, err
	}
	at, err := filepath.Abs(file)
	if err != nil {
		return false, err
	}
	for { // the part that exists
		real, err := filepath.EvalSymlinks(at)
		if err == nil {
			at = real
			break
		}
		if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(at) == at {
			return false, err
		}
		if _, err := os.Lstat(at); err == nil {
			return false, fmt.Errorf("%s is a link to nothing", at)
		}
		at = filepath.Dir(at)
	}
	for {
		info, err := os.Stat(at)
		if err != nil {
			return false, err
		}
		if os.SameFile(info, folder) {
			return true, nil
		}
		if filepath.Dir(at) == at {
			return false, nil
		}
		at = filepath.Dir(at)
	}
}

// readPolicy reads a policy from JSON. Its members have the names of the keys: agent.tools.deny is {"agent":{"tools":
// {"deny":[]}}}. An unknown member is refused, because it may be a rule with a mistake in its name.
func readPolicy(text []byte) (policy.Policy, error) {
	var v struct {
		Agent struct {
			Tools struct {
				Deny  []string `json:"deny"`
				Ask   []string `json:"ask"`
				Allow []string `json:"allow"`
			} `json:"tools"`
			Fetch struct {
				Allow []string `json:"allow"`
			} `json:"fetch"`
			MCP struct {
				Allow []string `json:"allow"`
				Read  []string `json:"read"`
			} `json:"mcp"`
			Paths struct {
				Deny     []string `json:"deny"`
				ReadOnly []string `json:"readonly"`
				Stranger []string `json:"stranger"`
			} `json:"paths"`
			Model struct {
				Allow []string `json:"allow"`
			} `json:"model"`
			Limits struct {
				Turns      int `json:"turns"`
				Minutes    int `json:"minutes"`
				ModelCalls int `json:"model_calls"`
				InnerCalls int `json:"inner_calls"`
			} `json:"limits"`
			Ask struct {
				TimeoutMinutes int `json:"timeout_minutes"`
				Max            int `json:"max"`
			} `json:"ask"`
			Subagents struct {
				Depth int `json:"depth"`
				Max   int `json:"max"`
			} `json:"subagents"`
			Tainted policy.Decision `json:"tainted"`
			Script  bool            `json:"script"`
		} `json:"agent"`
	}
	if err := json.Unmarshal(text, &v, json.RejectUnknownMembers(true)); err != nil {
		return policy.Policy{}, err
	}
	a := v.Agent
	for _, n := range []int{a.Limits.Turns, a.Limits.Minutes, a.Limits.ModelCalls, a.Limits.InnerCalls, a.Ask.TimeoutMinutes, a.Ask.Max, a.Subagents.Depth, a.Subagents.Max} {
		if n < 0 {
			return policy.Policy{}, errors.New("a number is under 0")
		}
	}
	if a.Subagents.Depth > policy.MostDepth || a.Subagents.Max > policy.MostSubagents {
		return policy.Policy{}, fmt.Errorf("agent.subagents.depth is at most %d, and agent.subagents.max at most %d", policy.MostDepth, policy.MostSubagents)
	}
	if !slices.Contains([]policy.Decision{"", policy.Deny, policy.Ask, policy.Allow}, a.Tainted) {
		return policy.Policy{}, errors.New("agent.tainted is deny, ask or allow")
	}
	return policy.Policy{
		Tools:     policy.Tools(a.Tools),
		Fetch:     policy.Fetch(a.Fetch),
		MCP:       policy.MCP(a.MCP),
		Paths:     policy.Paths(a.Paths),
		Model:     policy.Model(a.Model),
		Limits:    policy.Limits(a.Limits),
		Questions: policy.Questions(a.Ask),
		Subagents: policy.Subagents(a.Subagents),
		Tainted:   a.Tainted,
		Script:    a.Script,
	}, nil
}
