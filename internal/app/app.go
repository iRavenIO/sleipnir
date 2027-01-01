// Package app starts the services of Sleipnir.
package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iRavenIO/odin/pkg/authz"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/install"
	"github.com/iRavenIO/odin/pkg/instance"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/migrate"
	"github.com/iRavenIO/odin/pkg/once"
	"github.com/iRavenIO/odin/pkg/queue"
	"github.com/iRavenIO/odin/pkg/rq"
	"github.com/iRavenIO/odin/pkg/sealer"
	"github.com/iRavenIO/odin/pkg/settings"
	"github.com/iRavenIO/odin/pkg/version"

	root "github.com/iRavenIO/sleipnir"
	service "github.com/iRavenIO/sleipnir/internal/api"
	"github.com/iRavenIO/sleipnir/internal/runs"
	"github.com/iRavenIO/sleipnir/internal/trace"
	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/policy"
	"github.com/iRavenIO/sleipnir/tool"
	"github.com/iRavenIO/sleipnir/tool/dial"
	"github.com/iRavenIO/sleipnir/tool/mcp"
)

const (
	product = "sleipnir"
	// Migrate is the command that brings the tables up to date.
	Migrate = "migrate"

	// API is the service that answers requests, Work the one that holds runs.
	API  = "api"
	Work = "work"

	checkEvery = 5 * time.Second
	drainFor   = 5 * time.Second
	finishIn   = 25 * time.Second
)

// Services are the run modes of the program.
var Services = []string{API, Work}

// ErrRefused says that the installed release does not let this one start.
var ErrRefused = errors.New("the installed release refuses this one")

// The tenant names what the installation owns in the shared stores.
var tenantForm = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// boot holds the boot settings: what the program reads from its environment.
type boot struct {
	name                                       instance.Name
	baseURL, tenant, dbURL, cacheURL, queueURL string
	keyURL, keyRole, keyTokenFile              string
	httpAddr, internalAddr                     string
	proxies                                    int
	debug                                      bool
}

func readBoot(get func(string) string) (boot, error) {
	b := boot{
		keyTokenFile: get("ODIN_KEYSERVICE_TOKEN_FILE"),
		httpAddr:     ":8080",
		internalAddr: ":8081",
		proxies:      1,
		debug:        get("ODIN_LOG_LEVEL") == "debug",
	}
	var name string
	needed := map[string]*string{
		"ODIN_NAME":     &name,
		"ODIN_BASE_URL": &b.baseURL, "ODIN_TENANT_ID": &b.tenant, "ODIN_SLEIPNIR_DB_URL": &b.dbURL,
		"ODIN_CACHE_URL": &b.cacheURL, "ODIN_QUEUE_URL": &b.queueURL, "ODIN_KEYSERVICE_URL": &b.keyURL,
	}
	if b.keyTokenFile == "" {
		needed["ODIN_KEYSERVICE_ROLE"] = &b.keyRole
	}
	var missing []string
	for name, to := range needed {
		if *to = get(name); *to == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return b, fmt.Errorf("missing boot settings: %s", strings.Join(missing, ", "))
	}
	var err error
	if b.name, err = instance.Parse(name); err != nil {
		return b, err
	}
	if !tenantForm.MatchString(b.tenant) {
		return b, errors.New("ODIN_TENANT_ID is not an id")
	}
	if v := get("ODIN_HTTP_ADDR"); v != "" {
		b.httpAddr = v
	}
	if v := get("ODIN_INTERNAL_ADDR"); v != "" {
		b.internalAddr = v
	}
	if v := get("ODIN_TRUSTED_PROXIES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return b, errors.New("ODIN_TRUSTED_PROXIES is not a count")
		}
		b.proxies = n
	}
	return b, nil
}

type program struct {
	boot
	service  string
	db       *rq.DB
	cache    cache.Client
	queue    *queue.Conn
	sealer   *sealer.Sealer
	install  *install.Reader
	files    fs.FS
	settings *settings.Set
	objects  *objects
	keys     *once.Keeper
	saga     *trace.Saga // where the worker sends the spans of its runs
}

// open makes the connections. The caller closes the program also when open fails.
func (p *program) open() (err error) {
	if p.db, err = rq.Open(p.dbURL); err != nil {
		return err
	}
	if p.cache, err = cache.Open(p.cacheURL, p.name); err != nil {
		return err
	}
	if p.queue, err = queue.Open(p.queueURL, p.tenant); err != nil {
		return err
	}
	if p.keyTokenFile != "" {
		p.sealer, err = sealer.OpenWithTokenFile(p.keyURL, p.keyTokenFile, p.name)
	} else {
		p.sealer, err = sealer.Open(p.keyURL, p.keyRole, p.name)
	}
	if err != nil {
		return err
	}
	p.settings = root.Settings().OpenWith(p.sealer)
	p.install = install.NewReader(p.cache, clock.System{})
	p.files = root.Migrations
	p.objects = p.newObjects()
	p.keys, err = once.Open(p.db, "sleipnir_", clock.System{})
	return err
}

func (p *program) close() {
	if p.queue != nil {
		p.queue.Close()
	}
	if p.cache != nil {
		_ = p.cache.Close()
	}
}

// Run does what the first argument of the program names: a service until ctx ends, or `migrate`.
func Run(ctx context.Context, command string) error {
	return run(ctx, command, func(p *program) error {
		if command == Migrate {
			return p.migrate(ctx)
		}
		return p.serve(ctx)
	})
}

// Restored tells the workers that the stores were put back from a copy at this time.
func Restored(ctx context.Context, at time.Time) error {
	return run(ctx, "restored", func(p *program) error { return p.table().Restored(ctx, at) })
}

func run(ctx context.Context, command string, do func(p *program) error) error {
	b, err := readBoot(os.Getenv)
	if err != nil {
		return err
	}
	logx.Setup(os.Stdout, logx.Word(command), b.debug)
	p := &program{boot: b, service: command}
	defer p.close()
	if err := p.open(); err != nil {
		return err
	}
	state, err := p.install.State(ctx)
	if err != nil {
		return err
	}
	if err := version.CheckStart(state.Version, state.UpgradingTo); err != nil {
		return fmt.Errorf("%w: %w", ErrRefused, err)
	}
	return do(p)
}

// migrate makes the tables and the streams of the queue. What is there stays.
func (p *program) migrate(ctx context.Context) error {
	applied, err := migrate.RQLite(ctx, p.db, product, p.files)
	if err != nil {
		return err
	}
	logx.Event(ctx, "migrate.rqlite", logx.Count(len(applied)))
	return p.queue.EnsureStreams(ctx, product)
}

// tablesReady tells whether the migrations are applied and rqlite answers.
func (p *program) tablesReady(ctx context.Context) bool {
	behind, err := migrate.Behind(ctx, p.db, product, p.files)
	return err == nil && !behind && p.db.Ping(ctx) == nil
}

func (p *program) ready(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, checkEvery)
	defer cancel()
	return p.settings.Ready() && p.tablesReady(ctx) && p.cache.Ping(ctx) == nil && p.queue.Ping(ctx) == nil && p.objects.ready(ctx)
}

func (p *program) table() *runs.Table {
	return &runs.Table{DB: p.db, Tenant: p.tenant, Clock: clock.System{}}
}

func (p *program) logs() *runs.Logs {
	return &runs.Logs{Objects: p.objects.get, Keys: p.sealer, Tenant: p.tenant}
}

// newService makes what the routes need.
func (p *program) newService(stopping <-chan struct{}) *service.Service {
	return &service.Service{
		Table:    p.table(),
		Logs:     p.logs(),
		Keys:     p.keys,
		Queue:    p.queue,
		Live:     p.queue,
		Stopping: stopping,
		Defaults: p.defaults,
		Tools:    tools,
		Creds:    p.credentials(),
		Program:  version.Release,
	}
}

// defaults reads the settings as they are now.
func (p *program) defaults() service.Defaults {
	number := func(name string) int { return int(p.settings.Int(name)) }
	return service.Defaults{
		Model: p.settings.Text(root.SettingModel), Door: p.settings.Text(root.SettingDoor), Window: number(root.SettingWindow),
		Servers: p.settings.Map(root.SettingServers), Products: p.settings.Map(root.SettingOrigins), Policy: p.settings.Text(root.SettingPolicy),
		Limits: log.Limits{Turns: number(root.SettingTurns), Minutes: number(root.SettingMinutes),
			ModelCalls: number(root.SettingModelCalls)},
	}
}

// tools asks MCP servers for their tools. No policy says yet which of them only read, so each counts as one that acts.
func tools(ctx context.Context, servers map[string]string) ([]tool.Tool, error) {
	var list []mcp.Server
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		list = append(list, mcp.Server{Name: name, URL: servers[name]})
	}
	if len(list) == 0 {
		return nil, nil
	}
	return mcp.Open(ctx, list, options(ctx))
}

func options(ctx context.Context) mcp.Options {
	return mcp.Options{Client: (&dial.Dialer{}).Client(), Reads: (&policy.Policy{}).Reads,
		// The text can hold anything that the server says.
		Report: func(string) { logx.Event(ctx, "run.tool_left_out") }}
}

// router registers the routes of the service.
func (p *program) router(s *service.Service) *authz.Router {
	rt := authz.NewRouter(authz.Deps{
		Limits:       httpx.Limits{Product: product, Cache: p.cache, Clock: clock.System{}, Proxies: p.proxies, Keys: p.keys},
		BaseURL:      p.baseURL,
		InstallState: p.install.Phase,
		Verifier:     credential.NewVerifier(credential.Config{BaseURL: p.baseURL, Tenant: p.tenant}, p.cache, clock.System{}),
	})
	s.Register(rt)
	return rt
}

// health adds the two health routes to the internal port.
func health(next http.Handler, ready func() bool) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", next)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

// serve answers on its ports until ctx ends, then drains.
func (p *program) serve(ctx context.Context) error {
	// Background work outlives ctx: it is stopped only after the running requests have ended.
	background, stopBackground := context.WithCancel(context.WithoutCancel(ctx))
	var work sync.WaitGroup
	defer func() {
		stopBackground()
		work.Wait()
	}()
	if err := p.settings.Start(background, p.cache, p.queue); err != nil {
		return err
	}
	id := ids.New("cpy")
	var ready, stopping atomic.Bool
	serving := func() bool { return ready.Load() && !stopping.Load() }
	work.Go(func() {
		// An upgrade counts this copy only while it is ready.
		version.Report(background, p.cache, product, p.service, id, serving)
	})

	check := func() {
		now := p.ready(ctx)
		if !ready.Swap(now) && now {
			logx.Event(ctx, "service.ready")
		}
	}
	metrics := &httpx.Metrics{}
	internal := http.NewServeMux()
	internal.Handle("GET /metrics", metrics)
	failed := make(chan error, 2)
	var servers []*http.Server
	defer func() {
		for _, s := range servers {
			_ = s.Close()
		}
	}()
	listen := func(address string, h http.Handler) error {
		l, err := net.Listen("tcp", address)
		if err != nil {
			return err
		}
		s := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
		servers = append(servers, s)
		work.Go(func() {
			if err := s.Serve(l); !errors.Is(err, http.ErrServerClosed) {
				failed <- err
			}
		})
		return nil
	}
	if p.service == Work {
		w := p.newWorker()
		metrics.Gauge("sleipnir_spans_dropped_total", func() float64 { return float64(p.saga.Dropped.Load()) })
		// Each run is given back when ctx ends, and not only after the drain.
		work.Go(func() {
			for !ready.Load() && ctx.Err() == nil {
				time.Sleep(100 * time.Millisecond)
			}
			w.Run(ctx)
		})
	} else {
		s := p.newService(ctx.Done())
		work.Go(func() { s.Keep(background) })
		work.Go(func() { p.keys.Run(background) })
		work.Go(func() {
			for ctx.Err() == nil {
				if err := p.queue.ConsumeEach(ctx, "EVENTS", service.Listening, []string{service.UserDeleted}, 2, s.RemoveUser); err != nil {
					logx.Event(ctx, "user.events_not_heard", logx.ErrorKind("queue"))
				}
				select {
				case <-ctx.Done():
				case <-time.After(checkEvery):
				}
			}
		})
		rt := p.router(s)
		internal.Handle("/", metrics.Count(rt.Internal()))
		if err := listen(p.httpAddr, metrics.Count(rt.Public())); err != nil {
			return err
		}
	}
	if err := listen(p.internalAddr, health(internal, serving)); err != nil {
		return err
	}

	tick := time.NewTicker(checkEvery)
	defer tick.Stop()
	for check(); ctx.Err() == nil; {
		select {
		case <-tick.C:
			check()
		case err := <-failed:
			return err
		case <-ctx.Done():
		}
	}

	stopping.Store(true)
	<-time.After(drainFor) // the entry stops sending requests here once /readyz fails
	end, cancel := context.WithTimeout(background, finishIn)
	defer cancel()
	ended := make([]error, len(servers))
	var closing sync.WaitGroup
	for i, s := range servers {
		closing.Go(func() { ended[i] = s.Shutdown(end) })
	}
	closing.Wait()
	return errors.Join(ended...)
}
