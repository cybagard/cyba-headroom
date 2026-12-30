// Package docker collects the containers and VM cost (R1) of each engine
// that speaks the Docker Engine API on a Unix socket: Docker Desktop's, and
// those DOCKER_HOST and the Docker contexts name (#227). It uses net/http directly rather
// than the Docker SDK, which would bloat the binary the shim also runs from.
package docker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cybagard/cyba-headroom/internal/daemon"
	"github.com/cybagard/cyba-headroom/internal/protocol"
	"github.com/cybagard/cyba-headroom/internal/vmproc"
)

// statsWorkers bounds concurrent stats requests: sequential round trips for
// a large compose project would overrun the source timeout under pressure.
const statsWorkers = 8

// Source is the Docker source: every engine that speaks the Docker API on
// a Unix socket (#227).
type Source struct {
	// socket is the engine Inspect, LeaseStates, Clock and Events ask,
	// through one: New's. They may run concurrently with each other and
	// with Collect.
	socket     string
	one        *http.Client
	candidates func(context.Context) []Candidate
	vms        vmproc.Lister
	clients    map[string]*http.Client
	podman     bool // Events makes up Podman's stops (NewKind)

	// prev holds each engine's containers' last good stats, by engine ID
	// and container ID, of the containers in the last list only (#267).
	// Collect is never called concurrently (daemon.Tick), so no lock.
	prev map[string]map[string]sample
}

// sample is a container's last good stats: its CPU counters and memory.
type sample struct {
	cpu    cpuCounters
	memory uint64
}

type cpuCounters struct{ container, system uint64 }

// New returns a source for the Engine API at socket alone.
func New(socket string, vms vmproc.Lister) *Source {
	s := Discover(func(context.Context) []Candidate {
		return Candidates(socket, func(string) string { return "" }, slog.New(slog.DiscardHandler))
	}, vms)
	s.socket, s.one = socket, dial(socket)
	return s
}

// NewKind is New for an engine of kind: a Podman engine's Events make up
// the stops Podman does not send (#335).
func NewKind(socket, kind string) *Source {
	s := New(socket, nil)
	s.podman = kind == protocol.EnginePodman
	return s
}

// Discover returns a source for the engines on the sockets candidates
// returns, asked afresh each tick under Collect's context: Candidates, for
// the daemon.
func Discover(candidates func(context.Context) []Candidate, vms vmproc.Lister) *Source {
	return &Source{candidates: candidates, vms: vms, clients: map[string]*http.Client{}, prev: map[string]map[string]sample{}}
}

// untrustedBudget bounds the reading of every untrusted candidate, all
// together (#227, amendment 4): however many there are, and however slow,
// they must not hold up the reading.
const untrustedBudget = time.Second

// client returns Collect's HTTP client for socket, made once and kept
// while socket is a candidate (prune).
func (s *Source) client(socket string) *http.Client {
	h, ok := s.clients[socket]
	if !ok {
		h = dial(socket)
		s.clients[socket] = h
	}
	return h
}

// prune drops the client of each socket not among cands, and closes its
// idle connections: a context may name a new socket each tick (#236).
func (s *Source) prune(cands []Candidate) {
	for socket, h := range s.clients {
		if !slices.ContainsFunc(cands, func(c Candidate) bool { return c.Socket == socket }) {
			h.CloseIdleConnections()
			delete(s.clients, socket)
		}
	}
}

// dial returns an HTTP client for the engine at socket.
func dial(socket string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}}
}

// Name implements daemon.Source.
func (s *Source) Name() string { return "docker" }

// errSeen is a candidate whose engine an earlier candidate reached.
var errSeen = errors.New("docker: engine seen already")

// Collect implements daemon.Source. Each candidate socket answers /info;
// those that answer with one ID are one engine, by the first of them, a
// trusted one before any other. A socket that is missing or refuses is an
// engine that is not running. Any other failure of a trusted one fails the
// reading: the last good one stands, rather than one missing an engine's
// containers. The untrusted ones (a context's: a file anything may write)
// are read after, all at once, within untrustedBudget; one that fails in
// any way, or is not done by then, is an engine not running, with its
// error, so it cannot hide or hold up the others (amendments 3 and 4).
// Then the clients of sockets no longer candidates are dropped (prune).
func (s *Source) Collect(ctx context.Context) (daemon.Reading, error) {
	cands := s.candidates(ctx)
	defer s.prune(cands)
	type result struct {
		e       protocol.Engine
		samples map[string]sample
		err     error
	}
	res := make([]result, len(cands))
	seen := map[string]bool{}
	for i, cand := range cands {
		if !cand.Trusted {
			continue
		}
		r := &res[i]
		r.e, r.samples, r.err = s.read(ctx, s.client(cand.Socket), cand, seen)
		switch {
		case r.err == nil:
			seen[cmp.Or(r.e.ID, r.e.Socket)] = true
		case errors.Is(r.err, errSeen):
		case notRunning(r.err):
			r.e, r.err = protocol.Engine{Socket: cand.Socket, Containers: []protocol.Container{}}, nil
		default:
			return nil, r.err
		}
	}
	// seen is only read from here on.
	uctx, cancel := context.WithTimeout(ctx, untrustedBudget)
	var wg sync.WaitGroup
	for i, cand := range cands {
		if cand.Trusted {
			continue
		}
		c := s.client(cand.Socket)
		wg.Go(func() {
			r := &res[i]
			r.e, r.samples, r.err = s.read(uctx, c, cand, seen)
			if r.err != nil && !errors.Is(r.err, errSeen) {
				r.e = protocol.Engine{Socket: cand.Socket, Error: r.err.Error(), Containers: []protocol.Container{}}
			}
		})
	}
	wg.Wait()
	cancel()

	engines := []protocol.Engine{}
	prev := map[string]map[string]sample{}
	for i, cand := range cands {
		r := res[i]
		if errors.Is(r.err, errSeen) {
			continue
		}
		if r.e.Running {
			id := cmp.Or(r.e.ID, r.e.Socket)
			if !cand.Trusted && prev[id] != nil {
				continue // an earlier untrusted one reached it
			}
			prev[id] = r.samples
		}
		engines = append(engines, r.e)
	}
	s.prev = prev // engines and containers that are gone drop out
	s.vmCost(ctx, engines)
	return reading{engines}, nil
}

// read reads the engine c reaches at cand's socket, unless an engine in
// seen answers there.
func (s *Source) read(ctx context.Context, c *http.Client, cand Candidate, seen map[string]bool) (protocol.Engine, map[string]sample, error) {
	socket := cand.Socket
	var info struct {
		ID       string
		MemTotal uint64
	}
	if err := get(ctx, c, "/info", &info); err != nil {
		return protocol.Engine{}, nil, err
	}
	var version apiVersion
	if err := get(ctx, c, "/version", &version); err != nil {
		return protocol.Engine{}, nil, err
	}
	kind := version.kind()
	id := info.ID
	if kind == protocol.EnginePodman {
		id = podmanID(cand)
	}
	key := cmp.Or(id, socket)
	if seen[key] {
		return protocol.Engine{}, nil, errSeen
	}
	e := protocol.Engine{Kind: kind, Socket: socket, ID: id, Machine: cand.Machine, Running: true, VMLimitBytes: info.MemTotal}
	var samples map[string]sample
	var err error
	e.Containers, samples, err = containers(ctx, c, s.prev[key])
	if err == nil && kind == protocol.EnginePodman {
		e.Pods = pods(ctx, c, e.Containers)
	}
	return e, samples, err
}

// pods reads a Podman engine's pods from its libpod pod list, every one,
// running or not, with each pod's containers and their status (#294). It
// sets the pod each of cs is in: Podman labels no pod's containers (#230).
// A list that fails leaves them unknown, and the pods nil: a pod's lease
// then holds its cost. The libpod API answers only under a version
// (Podman 6.1 404s /libpod/pods/json).
func pods(ctx context.Context, c *http.Client, cs []protocol.Container) []protocol.Pod {
	var list []struct {
		ID         string `json:"Id"`
		Name       string
		Containers []struct {
			ID     string `json:"Id"`
			Status string
		}
	}
	if get(ctx, c, "/v4.0.0/libpod/pods/json", &list) != nil {
		return nil
	}
	out := []protocol.Pod{}
	for _, l := range list {
		p := protocol.Pod{Name: l.Name, ID: l.ID, Containers: len(l.Containers)}
		for _, lc := range l.Containers {
			if lc.Status == "running" {
				p.Running++
			}
			for i := range cs {
				if cs[i].ID == lc.ID {
					cs[i].Pod, cs[i].PodID = l.Name, l.ID
				}
			}
		}
		out = append(out, p)
	}
	return out
}

// podmanID is a Podman engine's ID: Podman's /info answers with a new
// random one on every request (#228, plan amendment 2). It is
// podman:<machine> for a machine's socket, from podman machine inspect,
// else its socket's resolved path. It is also the key the events followers
// go by, and the first socket that reports it is followed for the
// daemon's life: a socket that forges it on purpose is out of the threat
// model (SPEC, "Not a security boundary"; #238).
func podmanID(cand Candidate) string {
	if cand.Machine != "" {
		return "podman:" + cand.Machine
	}
	if p, err := filepath.EvalSymlinks(cand.Socket); err == nil {
		return p
	}
	return cand.Socket
}

// vmCost fills in each running engine's VM. Docker Desktop's VM process
// is known (vmproc), and so is a Podman machine's, by its name (#228);
// another engine's is not, so its cost is unknown, not zero. So is a known
// engine's whose VM is not found while its containers run (#268). A VM read
// failure leaves the containers valid; it is reported alongside.
func (s *Source) vmCost(ctx context.Context, engines []protocol.Engine) {
	var known []*protocol.Engine
	desktop := false
	for i := range engines {
		e := &engines[i]
		switch {
		case !e.Running:
		case e.Kind == protocol.EngineDockerDesktop && !desktop:
			desktop = true
			known = append(known, e)
		case e.Machine != "":
			known = append(known, e)
		default:
			e.VMError = "the VM of a " + e.Kind + " engine is not known"
		}
	}
	if len(known) == 0 {
		return
	}
	vms, err := s.vms.List(ctx)
	for _, e := range known {
		if err != nil {
			e.VMError = err.Error()
		}
		for _, vm := range vms {
			if e.Machine == "" && vm.Kind == vmproc.Docker || e.Machine != "" && vm.Kind == vmproc.Podman && vm.Name == e.Machine {
				e.VMRunning = true
				e.VMFootprintBytes, e.VMSwappedBytes = vm.FootprintBytes, vm.SwappedBytes
			}
		}
		if err == nil && !e.VMRunning && len(e.Containers) > 0 {
			e.VMError = "no VM process found"
		}
	}
}

// apiVersion is the part of GET /version headroom reads.
type apiVersion struct {
	Platform   struct{ Name string }
	Components []struct{ Name string }
}

// kind tells the engine apart (spike #49, P3): Podman names itself among
// the components, Docker Desktop in the platform's name.
func (v apiVersion) kind() string {
	for _, c := range v.Components {
		if c.Name == "Podman Engine" {
			return protocol.EnginePodman
		}
	}
	if strings.HasPrefix(v.Platform.Name, "Docker Desktop") {
		return protocol.EngineDockerDesktop
	}
	return protocol.EngineDocker
}

// containers lists an engine's running containers with their memory, and
// CPU since prev; it returns their samples for the next tick. A container
// whose stats Docker says do not exist has exited since the list call, and
// is left out. One whose stats fail otherwise (a 5xx, a timeout, a 409 while
// it restarts) still runs: it keeps its sample in prev, else it has no
// memory, and its CPU is unknown (#267). Only when every one fails is that
// an error, as allStats says.
func containers(ctx context.Context, c *http.Client, prev map[string]sample) ([]protocol.Container, map[string]sample, error) {
	var list []apiContainer
	if err := get(ctx, c, "/containers/json", &list); err != nil {
		return nil, nil, err
	}
	stats, errs, err := allStats(ctx, c, list)
	if err != nil {
		return nil, nil, err
	}
	out := []protocol.Container{}
	next := make(map[string]sample, len(list))
	for i, ct := range list {
		p, had := prev[ct.ID]
		var mem uint64
		var pct *float64
		switch st := stats[i]; {
		case st != nil:
			cur := sample{cpuCounters{st.CPUStats.CPUUsage.TotalUsage, st.CPUStats.SystemCPUUsage}, st.memory()}
			next[ct.ID], mem = cur, cur.memory
			if had {
				pct = cpuPercent(p.cpu, cur.cpu, st.CPUStats.OnlineCPUs)
			}
		case errors.Is(errs[i], ErrNoSuchContainer):
			continue
		case had:
			next[ct.ID], mem = p, p.memory
		}
		out = append(out, protocol.Container{
			ID:          ct.ID,
			Name:        strings.TrimPrefix(firstOr(ct.Names, ""), "/"),
			Image:       ct.Image,
			Labels:      ct.Labels,
			Mounts:      ct.bindSources(),
			MemoryBytes: mem,
			CPUPercent:  pct,
		})
	}
	return out, next, nil
}

// allStats fetches each container's one-shot stats concurrently. A container
// whose stats fail gets nil, and its error; only when every one fails is
// that an error, since the engine itself is then likely broken.
func allStats(ctx context.Context, c *http.Client, list []apiContainer) ([]*apiStats, []error, error) {
	out := make([]*apiStats, len(list))
	errs := make([]error, len(list))
	sem := make(chan struct{}, statsWorkers)
	var wg sync.WaitGroup
	for i, ct := range list {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			var st apiStats
			if errs[i] = get(ctx, c, "/containers/"+ct.ID+"/stats?stream=false&one-shot=true", &st); errs[i] == nil {
				out[i] = &st
			}
		})
	}
	wg.Wait()
	if len(list) > 0 && !slices.ContainsFunc(out, func(st *apiStats) bool { return st != nil }) {
		return nil, nil, fmt.Errorf("docker: stats for all %d containers failed: %w", len(list), errs[0])
	}
	return out, errs, nil
}

// apiContainer is the part of GET /containers/json headroom reads.
type apiContainer struct {
	ID     string `json:"Id"`
	Names  []string
	Image  string
	Labels map[string]string
	Mounts []struct {
		Type   string
		Source string
	}
}

// bindSources returns the host paths of bind mounts. The API reports Docker
// Desktop binds as paths inside its VM (/host_mnt/...); Desktop records the
// path the user gave in desktop.docker.io/binds/<n>/Source labels, so those
// win, and /host_mnt is stripped otherwise.
func (c apiContainer) bindSources() []string {
	var out []string
	for i := 0; ; i++ {
		src, ok := c.Labels[fmt.Sprintf("desktop.docker.io/binds/%d/Source", i)]
		if !ok {
			break
		}
		out = append(out, src)
	}
	if len(out) > 0 {
		return out
	}
	for _, m := range c.Mounts {
		if m.Type == "bind" {
			out = append(out, strings.TrimPrefix(m.Source, "/host_mnt"))
		}
	}
	return out
}

// apiStats is the part of a one-shot stats response headroom reads.
type apiStats struct {
	MemoryStats struct {
		Usage uint64 `json:"usage"`
		Stats struct {
			InactiveFile uint64 `json:"inactive_file"`
		} `json:"stats"`
	} `json:"memory_stats"`
	CPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		SystemCPUUsage uint64 `json:"system_cpu_usage"`
		OnlineCPUs     uint32 `json:"online_cpus"`
	} `json:"cpu_stats"`
}

// cpuPercent is docker stats' formula over two samples: container CPU time
// as a share of host CPU time, times the core count (100 = one core).
func cpuPercent(prev, cur cpuCounters, cpus uint32) *float64 {
	p := 0.0
	if cur.container >= prev.container && cur.system > prev.system {
		p = float64(cur.container-prev.container) / float64(cur.system-prev.system) * float64(cpus) * 100
	}
	return &p
}

// memory is usage minus inactive file cache: what docker stats shows.
func (s apiStats) memory() uint64 {
	m := s.MemoryStats
	if m.Stats.InactiveFile > m.Usage {
		return 0
	}
	return m.Usage - m.Stats.InactiveFile
}

func firstOr(xs []string, def string) string {
	if len(xs) == 0 {
		return def
	}
	return xs[0]
}

// notRunning reports a socket that is missing or not accepting: Docker
// Desktop is quit, which is a state to report, not a failure.
func notRunning(err error) bool {
	return errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)
}

// maxAPI bounds an Engine API reply: far above any real one (a /info is
// ~10 KB), so a broken or hostile engine cannot make headroom read without
// end (#275).
const maxAPI = 16 << 20

// get decodes the answer to GET path on the engine c reaches into v. A reply
// over maxAPI is an error.
func get(ctx context.Context, c *http.Client, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound && strings.HasPrefix(path, "/containers/") {
		// Docker's own answer, not any proxy's 404.
		var e struct{ Message string }
		if json.NewDecoder(io.LimitReader(resp.Body, maxAPI)).Decode(&e) == nil && strings.Contains(strings.ToLower(e.Message), "no such container") {
			return fmt.Errorf("docker: GET %s: %w", path, ErrNoSuchContainer)
		}
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("docker: GET %s: %s", path, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAPI+1))
	if err != nil {
		return fmt.Errorf("docker: GET %s: %w", path, err)
	}
	if len(b) > maxAPI {
		return fmt.Errorf("docker: GET %s: response over %d MiB", path, maxAPI>>20)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("docker: GET %s: %w", path, err)
	}
	return nil
}

type reading struct{ engines []protocol.Engine }

func (r reading) Apply(s *protocol.Snapshot) { s.Engines = r.engines }

// ErrNoSuchContainer is Docker's word that a container does not exist: a
// start of it starts nothing.
var ErrNoSuchContainer = errors.New("no such container")

// containerRef is a container name or ID as Docker forms them: only such a
// reference that Docker does not find is known missing.
var containerRef = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// Inspect resolves a container name, ID or ID prefix to its full ID, its
// labels and whether it runs, as Docker resolves the target of a docker
// start (#33). ref is taken as given: the caller trims it as the docker CLI
// does, and anything but a plain name or ID is an error that is not
// ErrNoSuchContainer.
func (s *Source) Inspect(ctx context.Context, ref string) (string, map[string]string, bool, error) {
	if !containerRef.MatchString(ref) {
		// Unknown, not missing: Docker may read it otherwise, and a start
		// of it costs.
		return "", nil, false, fmt.Errorf("docker: not a container reference: %q", ref)
	}
	var c struct {
		ID     string `json:"Id"`
		Config struct {
			Labels map[string]string
		}
		State struct {
			Running bool
		}
	}
	if s.socket == "" {
		return "", nil, false, errors.New("docker: socket unknown")
	}
	if err := get(ctx, s.one, "/containers/"+ref+"/json", &c); err != nil {
		return "", nil, false, err
	}
	return c.ID, c.Config.Labels, c.State.Running, nil
}

// LeaseStates are the states (created, running, exited, ...) of the
// containers labelled with lease (protocol.LeaseLabel): none when the
// engine has none (#397). The list only names them: it can say running for
// some 10 ms after a container exited, when inspect does not (#406). One
// removed since is left out; without an answer for one of them, there is
// none for the lease.
func (s *Source) LeaseStates(ctx context.Context, lease string) ([]string, error) {
	if s.socket == "" {
		return nil, errors.New("docker: socket unknown")
	}
	filters, err := json.Marshal(map[string][]string{"label": {protocol.LeaseLabel + "=" + lease}})
	if err != nil {
		return nil, err
	}
	var list []struct {
		ID string `json:"Id"`
	}
	if err := get(ctx, s.one, "/containers/json?"+url.Values{"all": {"1"}, "filters": {string(filters)}}.Encode(), &list); err != nil {
		return nil, err
	}
	var states []string
	for _, l := range list {
		var c struct{ State struct{ Status string } }
		switch err := get(ctx, s.one, "/containers/"+l.ID+"/json", &c); {
		case errors.Is(err, ErrNoSuchContainer):
		case err != nil:
			return nil, err
		default:
			states = append(states, c.State.Status)
		}
	}
	return states, nil
}

// Clock is the time on the Docker VM's clock, in Unix nanoseconds: /info's
// SystemTime, the clock Docker dates its events by (#170).
func (s *Source) Clock(ctx context.Context) (int64, error) {
	if s.socket == "" {
		return 0, errors.New("docker: socket unknown")
	}
	var info struct{ SystemTime string }
	if err := get(ctx, s.one, "/info", &info); err != nil {
		return 0, err
	}
	t, err := time.Parse(time.RFC3339Nano, info.SystemTime)
	if err != nil {
		return 0, fmt.Errorf("docker: /info SystemTime: %w", err)
	}
	return t.UnixNano(), nil
}

// EventsPath streams container starts, stops, exits (#67) and removals
// (#376).
var EventsPath = "/events?" + url.Values{"filters": {`{"event":["start","stop","kill","die","destroy"],"type":["container"]}`}}.Encode()

// PodmanEventsPath is EventsPath with restarts as well: a Podman engine
// sends no stop, and a restart tells its restarts from them (#335). It
// names a removal remove (#376).
var PodmanEventsPath = "/events?" + url.Values{"filters": {`{"event":["start","stop","kill","die","restart","remove"],"type":["container"]}`}}.Encode()

// ErrBadSince is Docker refusing an events stream's since: the caller asks
// again without it (#146).
var ErrBadSince = errors.New("docker: events: since refused")

// Events streams Docker's container start, stop, kill, die and destroy
// (removal, #376) events to fn, with the container's ID, the event's time
// in Unix nanoseconds (0 if Docker gave none) and the container's
// attributes (its labels, and name), until ctx
// ends or the stream drops: it always returns an error, and the caller
// reconnects. Events are what a 5 s reading misses: a container that lives
// between two readings. With since > 0, Docker first replays the events
// from since on, that one included, from the few it keeps (#146). With
// until > 0 as well, the stream ends after the events up to until, that
// one included, and a stream that ends so returns nil (#170). A Podman
// engine sends no stop: its die then start with no restart between is
// delivered as a die, a stop dated at it, then the start (#335), and its
// remove is delivered as a destroy.
func (s *Source) Events(ctx context.Context, since, until int64, fn func(action, id string, timeNano int64, attrs map[string]string)) error {
	if s.socket == "" {
		return errors.New("docker: socket unknown")
	}
	path := EventsPath
	if s.podman {
		path = PodmanEventsPath
	}
	if since > 0 {
		path += "&since=" + unixNano(since)
	}
	if until > 0 {
		path += "&until=" + unixNano(until)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return err
	}
	resp, err := s.one.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusBadRequest && since > 0 {
		return fmt.Errorf("%w: %s", ErrBadSince, resp.Status)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("docker: GET /events: %s", resp.Status)
	}
	dec := json.NewDecoder(resp.Body)
	stops := newPodmanStops()
	for {
		var ev struct {
			Type   string
			Action string
			Actor  struct {
				ID         string
				Attributes map[string]string
			}
			Time     int64 `json:"time"`
			TimeNano int64 `json:"timeNano"`
		}
		if err := dec.Decode(&ev); err != nil {
			if until > 0 && errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("docker: events: %w", err)
		}
		if ev.Type != "container" || ev.Actor.ID == "" {
			continue
		}
		id, at := ev.Actor.ID, cmp.Or(ev.TimeNano, ev.Time*1e9)
		if s.podman {
			if stopAt, ok := stops.see(ev.Action, id, at); ok {
				fn("stop", id, stopAt, ev.Actor.Attributes)
			}
			if ev.Action == "remove" {
				ev.Action = "destroy"
			}
		}
		if ev.Action == "start" || ev.Action == "stop" || ev.Action == "kill" || ev.Action == "die" || ev.Action == "destroy" {
			fn(ev.Action, id, at, ev.Actor.Attributes)
		}
	}
}

// dieHorizon is how long podmanStops remembers a die, by the engine's
// clock. A made-up stop matters only to a start within a reading or two of
// its die (5 s each): later, the readings have seen the container exit. A
// minute covers those with room, and bounds what a stream that lives for
// days holds: containers that die and never start again (run --rm,
// compose down) are forgotten (#335).
const dieHorizon = int64(time.Minute)

// podmanStops makes up the stops a Podman engine does not send (#335): a
// die then a start with no restart between is a stop. It holds the
// containers that died within dieHorizon and have not started since, by
// their die's time, and those restarting (a restart, its start not yet).
type podmanStops struct {
	dies       map[string]int64
	restarting map[string]bool
}

func newPodmanStops() *podmanStops {
	return &podmanStops{dies: map[string]int64{}, restarting: map[string]bool{}}
}

// see takes a Podman event of container id at time at, and returns the
// time of the stop to make up before it, if any: its die's.
func (p *podmanStops) see(action, id string, at int64) (stopAt int64, ok bool) {
	if at > 0 {
		for k, died := range p.dies {
			if died < at-dieHorizon {
				delete(p.dies, k)
			}
		}
	}
	switch action {
	case "restart":
		delete(p.dies, id)
		p.restarting[id] = true
	case "die":
		if !p.restarting[id] {
			p.dies[id] = at
		}
	case "stop":
		delete(p.dies, id)
	case "start":
		stopAt, ok = p.dies[id]
		delete(p.dies, id)
		delete(p.restarting, id)
	}
	return stopAt, ok
}

// unixNano is a Unix time in ns as Docker reads one: seconds, and nine
// digits of nanoseconds.
func unixNano(ns int64) string { return fmt.Sprintf("%d.%09d", ns/1e9, ns%1e9) }
