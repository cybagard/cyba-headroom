package docker_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cybagard/cyba-headroom/internal/protocol"
	"github.com/cybagard/cyba-headroom/internal/source/docker"
	"github.com/cybagard/cyba-headroom/internal/vmproc"
)

// fakeVMs returns a fixed VM list.
type fakeVMs []vmproc.VM

func (f fakeVMs) List(context.Context) ([]vmproc.VM, error) { return f, nil }

// brokenVMs fails to list VMs.
type brokenVMs struct{}

func (brokenVMs) List(context.Context) ([]vmproc.VM, error) {
	return nil, errors.New("kern.proc.all: operation not permitted")
}

// shortDir is a temp dir short enough for a Unix socket path on macOS.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// engine serves the Docker Engine API on a Unix socket. routes maps a request
// path (with query) to a testdata file or inline JSON. It returns the socket
// and a function to change a route between collections.
func engine(t *testing.T, routes map[string]string) (string, func(path, body string)) {
	t.Helper()
	sock, set, _ := loggedEngine(t, routes)
	return sock, set
}

// loggedEngine is engine, and a function that returns the requests it
// served so far, in order.
func loggedEngine(t *testing.T, routes map[string]string) (string, func(path, body string), func() []string) {
	t.Helper()
	var served []string
	sock := filepath.Join(shortDir(t), "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := routes["/version"]; !ok {
		routes["/version"] = "version-desktop.json" // info.json is Docker Desktop's too
	}
	var mu sync.Mutex
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		body, ok := routes[r.URL.RequestURI()]
		served = append(served, r.URL.RequestURI())
		mu.Unlock()
		if !ok {
			msg := `{"message":"no route"}`
			if strings.HasPrefix(r.URL.Path, "/containers/") && r.URL.Path != "/containers/json" {
				msg = `{"message":"No such container: x"}` // as Docker answers
			}
			http.Error(w, msg, http.StatusNotFound)
			return
		}
		if code, ok := strings.CutPrefix(body, "!"); ok { // "!409": reply with that status
			status, _ := strconv.Atoi(code)
			http.Error(w, `{"message":"container is marked for removal"}`, status)
			return
		}
		if !strings.HasPrefix(body, "{") && !strings.HasPrefix(body, "[") {
			b, err := os.ReadFile("testdata/" + body)
			if err != nil {
				t.Error(err)
			}
			body = string(b)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return sock, func(path, body string) {
			mu.Lock()
			defer mu.Unlock()
			routes[path] = body
		}, func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(served)
		}
}

// collect returns the one engine src finds.
func collect(t *testing.T, src *docker.Source) protocol.Engine {
	t.Helper()
	r, err := src.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	var snap protocol.Snapshot
	r.Apply(&snap)
	if len(snap.Engines) != 1 {
		t.Fatalf("engines = %+v, want one", snap.Engines)
	}
	return snap.Engines[0]
}

// No socket is no engine: a reading, not a failure.
func TestDockerNotThereIsAReading(t *testing.T) {
	for _, sock := range []string{filepath.Join(shortDir(t), "docker.sock"), ""} {
		r, err := docker.New(sock, fakeVMs{}).Collect(context.Background())
		if err != nil {
			t.Fatalf("%q: Collect: %v", sock, err)
		}
		var snap protocol.Snapshot
		r.Apply(&snap)
		if snap.Engines == nil || len(snap.Engines) != 0 {
			t.Fatalf("%q: engines = %+v, want an empty (not null) list", sock, snap.Engines)
		}
	}
}

// fixtureID is the container in testdata/containers.json and stats.json.
const fixtureID = "585f8ebeefcc32175f161d005a37cf22651c0b9ee7e4d46496a19be28943e4e0"

func runningEngine(t *testing.T) string {
	sock, _ := engine(t, map[string]string{
		"/info":            "info.json",
		"/containers/json": "containers.json",
		"/containers/" + fixtureID + "/stats?stream=false&one-shot=true": "stats.json",
	})
	return sock
}

func TestReportsContainersAndVMCost(t *testing.T) {
	swapped := uint64(1116258304)
	vms := fakeVMs{
		{PID: 1, Kind: vmproc.Tart, Name: "macos-a", FootprintBytes: 4 << 30},
		{PID: 2, Kind: vmproc.Docker, FootprintBytes: 1709280520, SwappedBytes: &swapped},
	}
	d := collect(t, docker.New(runningEngine(t), vms))

	if !d.Running || d.VMLimitBytes != 33333952512 || !d.VMRunning || d.VMFootprintBytes != 1709280520 {
		t.Fatalf("got running=%v limit=%d vm=%v footprint=%d", d.Running, d.VMLimitBytes, d.VMRunning, d.VMFootprintBytes)
	}
	if d.VMSwappedBytes == nil || *d.VMSwappedBytes != swapped {
		t.Fatalf("swapped = %v, want the VM process's %d", d.VMSwappedBytes, swapped)
	}
	if len(d.Containers) != 1 {
		t.Fatalf("containers = %+v, want 1", d.Containers)
	}
	c := d.Containers[0]
	// memory = usage - inactive_file, what docker stats shows (spike #9).
	if c.ID != fixtureID || c.Name != "hr-fixture" || c.Image != "alpine" || c.MemoryBytes != 69210112 {
		t.Fatalf("container = %+v", c)
	}
	if c.Labels["com.docker.compose.project"] != "fix-login" {
		t.Fatalf("labels = %v", c.Labels)
	}
}

func TestDockerVMAsleepCostsNothing(t *testing.T) {
	// Resource Saver: the API answers, no container runs, and the VM
	// process is gone.
	sock, _ := engine(t, map[string]string{"/info": "info.json", "/containers/json": `[]`})
	d := collect(t, docker.New(sock, fakeVMs{}))
	if !d.Running || d.VMRunning || d.VMFootprintBytes != 0 || d.VMError != "" {
		t.Fatalf("got %+v, want running API with no VM cost", d)
	}
	// Containers run, so the VM must: one not found is unknown (#268).
	d = collect(t, docker.New(runningEngine(t), fakeVMs{}))
	if d.VMRunning || d.VMError == "" {
		t.Fatalf("with containers: got %+v, want its VM unknown", d)
	}
}

func TestBindMountsAreHostPaths(t *testing.T) {
	const plain = "plain1"
	sock, _ := engine(t, map[string]string{
		"/info": "info.json",
		// A container started without Docker Desktop's binds labels.
		"/containers/json": `[{"Id":"` + plain + `","Names":["/plain"],"Image":"alpine",
			"Mounts":[{"Type":"bind","Source":"/host_mnt/Users/dev/wt/fix-login"},{"Type":"volume","Source":"/var/lib/docker/volumes/x/_data"}]}]`,
		"/containers/" + plain + "/stats?stream=false&one-shot=true": "stats.json",
	})
	d := collect(t, docker.New(sock, fakeVMs{}))
	if got := d.Containers[0].Mounts; len(got) != 1 || got[0] != "/Users/dev/wt/fix-login" {
		t.Fatalf("mounts = %v, want the bind's host path only", got)
	}

	// Docker Desktop records the path the user gave in a label; prefer it.
	d = collect(t, docker.New(runningEngine(t), fakeVMs{}))
	if got := d.Containers[0].Mounts; len(got) != 1 || got[0] != "/tmp/hr-fixture" {
		t.Fatalf("mounts = %v, want [/tmp/hr-fixture]", got)
	}
}

// cpuStats is a one-shot stats body with the given cumulative CPU counters (ns).
func cpuStats(container, system uint64) string {
	return fmt.Sprintf(`{"memory_stats":{"usage":1048576,"stats":{"inactive_file":0}},
		"cpu_stats":{"cpu_usage":{"total_usage":%d},"system_cpu_usage":%d,"online_cpus":16}}`, container, system)
}

func TestCPUPercentFromConsecutiveTicks(t *testing.T) {
	stats := "/containers/" + fixtureID + "/stats?stream=false&one-shot=true"
	sock, set := engine(t, map[string]string{
		"/info":            "info.json",
		"/containers/json": "containers.json",
		stats:              cpuStats(5e9, 1000e9),
	})
	src := docker.New(sock, fakeVMs{})

	if c := collect(t, src).Containers[0]; c.CPUPercent != nil {
		t.Fatalf("first tick cpu = %v, want none", *c.CPUPercent)
	}
	// 2 s of container CPU over 8 s of host CPU on 16 cores: a quarter of
	// the machine, 400% in docker stats terms (100% = one core).
	set(stats, cpuStats(7e9, 1008e9))
	c := collect(t, src).Containers[0]
	if c.CPUPercent == nil || *c.CPUPercent != 400 {
		t.Fatalf("cpu = %v, want 400", c.CPUPercent)
	}
}

func TestContainerGoneBeforeStatsIsSkipped(t *testing.T) {
	list, err := os.ReadFile("testdata/containers.json")
	if err != nil {
		t.Fatal(err)
	}
	// Prepend a container whose stats 404: it exited after the list call.
	withGone := `[{"Id":"gone1","Names":["/gone"],"Image":"alpine"},` + strings.TrimPrefix(strings.TrimSpace(string(list)), "[")
	sock, _ := engine(t, map[string]string{
		"/info":            "info.json",
		"/containers/json": withGone,
		"/containers/" + fixtureID + "/stats?stream=false&one-shot=true": "stats.json",
	})
	d := collect(t, docker.New(sock, fakeVMs{}))
	if len(d.Containers) != 1 || d.Containers[0].ID != fixtureID {
		t.Fatalf("containers = %+v, want only the live one", d.Containers)
	}
}

// Collect finds its candidates under its own context: one that blocks
// ends when Collect's does, and the reading is taken without them (#238).
func TestCollectFindsItsCandidatesUnderItsContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var got context.Context
	src := docker.Discover(func(ctx context.Context) []docker.Candidate {
		got = ctx
		<-ctx.Done()
		return nil
	}, fakeVMs{})
	start := time.Now()
	if _, err := src.Collect(ctx); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("Collect took %v, want it to end with its context", took)
	}
	want, _ := ctx.Deadline()
	if d, ok := got.Deadline(); !ok || !d.Equal(want) {
		t.Fatalf("candidates' deadline = %v, %v; want Collect's, %v", d, ok, want)
	}
}

func TestAPIFailureIsAnError(t *testing.T) {
	sock, _ := engine(t, map[string]string{"/info": "info.json"}) // /containers/json 404s
	if _, err := docker.New(sock, fakeVMs{}).Collect(context.Background()); err == nil {
		t.Fatal("want error")
	}
}

// pad pads the JSON in testdata file name with trailing spaces to n bytes.
func pad(t *testing.T, name string, n int) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.TrimSpace(string(b))
	return body + strings.Repeat(" ", n-len(body))
}

// An Engine API reply is read up to 16 MiB: a longer one is an error, so a
// broken or hostile engine cannot make headroom read without end (#275).
func TestAnOversizedReplyIsAnError(t *testing.T) {
	sock, _ := engine(t, map[string]string{"/info": "info.json", "/containers/json": pad(t, "containers.json", 16<<20+1)})
	_, err := docker.New(sock, fakeVMs{}).Collect(context.Background())
	if err == nil || !strings.Contains(err.Error(), "GET /containers/json: response over 16 MiB") {
		t.Fatalf("Collect: %v, want a response over 16 MiB", err)
	}
	sock, _ = engine(t, map[string]string{
		"/info":            "info.json",
		"/containers/json": pad(t, "containers.json", 16<<20),
		"/containers/" + fixtureID + "/stats?stream=false&one-shot=true": "stats.json",
	})
	if d := collect(t, docker.New(sock, fakeVMs{})); len(d.Containers) != 1 || d.Containers[0].MemoryBytes != 69210112 {
		t.Fatalf("a reply of 16 MiB: containers = %+v", d.Containers)
	}
}

// An oversized stats reply drops only that container's stats, as a failed
// stats call does.
func TestAnOversizedStatsReplyKeepsTheContainer(t *testing.T) {
	list, err := os.ReadFile("testdata/containers.json")
	if err != nil {
		t.Fatal(err)
	}
	withHuge := `[{"Id":"huge1","Names":["/huge"],"Image":"alpine"},` + strings.TrimPrefix(strings.TrimSpace(string(list)), "[")
	sock, _ := engine(t, map[string]string{
		"/info":            "info.json",
		"/containers/json": withHuge,
		"/containers/" + fixtureID + "/stats?stream=false&one-shot=true": "stats.json",
		"/containers/huge1/stats?stream=false&one-shot=true":             pad(t, "stats.json", 16<<20+1),
	})
	d := collect(t, docker.New(sock, fakeVMs{}))
	if len(d.Containers) != 2 {
		t.Fatalf("containers = %+v, want both", d.Containers)
	}
	if huge := d.Containers[0]; huge.ID != "huge1" || huge.MemoryBytes != 0 || huge.CPUPercent != nil {
		t.Errorf("oversized container = %+v, want it listed with no memory", huge)
	}
	if healthy := d.Containers[1]; healthy.ID != fixtureID || healthy.MemoryBytes != 69210112 {
		t.Errorf("healthy container = %+v", healthy)
	}
}

// A container whose stats fail with anything but Docker's 404 is still
// running: it stays listed, attributed, with no memory when it has no
// earlier reading (#267). The others are unaffected.
func TestContainerStatsErrorKeepsTheContainer(t *testing.T) {
	list, err := os.ReadFile("testdata/containers.json")
	if err != nil {
		t.Fatal(err)
	}
	withDying := `[{"Id":"dying1","Names":["/dying"],"Image":"alpine"},` + strings.TrimPrefix(strings.TrimSpace(string(list)), "[")
	for _, status := range []string{"!500", "!409"} {
		sock, _ := engine(t, map[string]string{
			"/info":            "info.json",
			"/containers/json": withDying,
			"/containers/" + fixtureID + "/stats?stream=false&one-shot=true": "stats.json",
			"/containers/dying1/stats?stream=false&one-shot=true":            status,
		})
		d := collect(t, docker.New(sock, fakeVMs{}))
		if len(d.Containers) != 2 {
			t.Fatalf("%s: containers = %+v, want both", status, d.Containers)
		}
		dying, healthy := d.Containers[0], d.Containers[1]
		if dying.ID != "dying1" || dying.Name != "dying" || dying.MemoryBytes != 0 || dying.CPUPercent != nil {
			t.Errorf("%s: failing container = %+v, want it listed with no memory", status, dying)
		}
		if healthy.ID != fixtureID || healthy.MemoryBytes != 69210112 {
			t.Errorf("%s: healthy container = %+v", status, healthy)
		}
	}
}

// withHealthy is testdata/containers.json with a second container,
// healthy1, whose stats answer: a failure of the fixture's is partial.
func withHealthy(t *testing.T) string {
	t.Helper()
	list, err := os.ReadFile("testdata/containers.json")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(strings.TrimSpace(string(list)), "]") + `,{"Id":"healthy1","Names":["/healthy"],"Image":"alpine"}]`
}

// A container whose stats fail keeps its previous memory, tick after
// tick, until a stats call answers again (#267). Its CPU is unknown.
func TestContainerStatsErrorKeepsThePreviousReading(t *testing.T) {
	stats := "/containers/" + fixtureID + "/stats?stream=false&one-shot=true"
	sock, set := engine(t, map[string]string{
		"/info":            "info.json",
		"/containers/json": withHealthy(t),
		stats:              "stats.json",
		"/containers/healthy1/stats?stream=false&one-shot=true": cpuStats(1, 1),
	})
	src := docker.New(sock, fakeVMs{})
	if c := collect(t, src).Containers[0]; c.MemoryBytes != 69210112 {
		t.Fatalf("first tick = %+v", c)
	}
	set(stats, "!500")
	for tick := 2; tick <= 3; tick++ {
		d := collect(t, src)
		if len(d.Containers) != 2 {
			t.Fatalf("tick %d: containers = %+v, want both", tick, d.Containers)
		}
		if c := d.Containers[0]; c.ID != fixtureID || c.MemoryBytes != 69210112 || c.CPUPercent != nil {
			t.Fatalf("tick %d: container = %+v, want the first tick's memory and no CPU", tick, c)
		}
		if c := d.Containers[1]; c.ID != "healthy1" || c.MemoryBytes != 1048576 {
			t.Fatalf("tick %d: healthy container = %+v", tick, c)
		}
	}
	set(stats, cpuStats(1, 1))
	if c := collect(t, src).Containers[0]; c.MemoryBytes != 1048576 {
		t.Fatalf("stats back: container = %+v, want the new reading", c)
	}
}

// An engine whose every stats call fails is likely broken itself: its
// reading fails, so the source goes stale and says so (#267, review 1).
func TestEveryStatsCallFailingIsAnError(t *testing.T) {
	stats := "/containers/" + fixtureID + "/stats?stream=false&one-shot=true"
	sock, set := engine(t, map[string]string{
		"/info":            "info.json",
		"/containers/json": withHealthy(t),
		stats:              "stats.json",
		"/containers/healthy1/stats?stream=false&one-shot=true": cpuStats(1, 1),
	})
	src := docker.New(sock, fakeVMs{})
	collect(t, src)
	set(stats, "!500")
	set("/containers/healthy1/stats?stream=false&one-shot=true", "!500")
	if _, err := src.Collect(context.Background()); err == nil {
		t.Fatal("every stats call returned 500: want a Collect error")
	}
}

// A stats call still out at the reading's deadline is a failed one: that
// container keeps its previous memory, and the others are read (#267).
func TestContainerStatsDeadlineKeepsThePreviousReading(t *testing.T) {
	sock := filepath.Join(shortDir(t), "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var slow atomic.Bool
	release := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info":
			_, _ = w.Write([]byte(`{"MemTotal":1}`))
		case "/version":
			_, _ = w.Write([]byte(`{}`))
		case "/containers/json":
			_, _ = w.Write([]byte(`[{"Id":"slow1","Names":["/slow"]},{"Id":"fast1","Names":["/fast"]}]`))
		case "/containers/slow1/stats":
			if slow.Load() {
				<-release
			}
			_, _ = w.Write([]byte(cpuStats(1, 1)))
		default:
			_, _ = w.Write([]byte(`{"memory_stats":{"usage":2097152}}`))
		}
	}))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	src := docker.New(sock, fakeVMs{})
	collect(t, src)
	slow.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	r, err := src.Collect(ctx)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	var snap protocol.Snapshot
	r.Apply(&snap)
	if cs := snap.Engines[0].Containers; len(cs) != 2 || cs[0].MemoryBytes != 1048576 || cs[1].MemoryBytes != 2097152 {
		t.Fatalf("containers = %+v, want the slow one's first memory and the fast one's", cs)
	}
}

// The previous readings are of the containers in the last list only: one
// that left it and came back with failing stats has no memory (#267).
func TestPreviousReadingLeavesWithTheContainer(t *testing.T) {
	stats := "/containers/" + fixtureID + "/stats?stream=false&one-shot=true"
	sock, set := engine(t, map[string]string{
		"/info":            "info.json",
		"/containers/json": "containers.json",
		stats:              "stats.json",
		"/containers/healthy1/stats?stream=false&one-shot=true": cpuStats(1, 1),
	})
	src := docker.New(sock, fakeVMs{})
	collect(t, src)
	set("/containers/json", "[]")
	if d := collect(t, src); len(d.Containers) != 0 {
		t.Fatalf("containers = %+v, want none", d.Containers)
	}
	set("/containers/json", withHealthy(t))
	set(stats, "!500")
	d := collect(t, src)
	if len(d.Containers) != 2 || d.Containers[0].ID != fixtureID || d.Containers[0].MemoryBytes != 0 {
		t.Fatalf("containers = %+v, want the fixture with no memory", d.Containers)
	}
}

func TestVMListingFailureKeepsContainers(t *testing.T) {
	d := collect(t, docker.New(runningEngine(t), brokenVMs{}))
	if len(d.Containers) != 1 || d.VMRunning || d.VMError == "" {
		t.Fatalf("got %+v, want containers plus a VM error", d)
	}
}

func TestStatsFetchedConcurrently(t *testing.T) {
	const n = 10
	var inFlight, peak atomic.Int32
	sock := filepath.Join(shortDir(t), "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var list []string
	for i := range n {
		list = append(list, fmt.Sprintf(`{"Id":"c%d","Names":["/c%d"],"Image":"alpine"}`, i, i))
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info":
			_, _ = w.Write([]byte(`{"MemTotal":1}`))
		case "/containers/json":
			_, _ = w.Write([]byte("[" + strings.Join(list, ",") + "]"))
		default: // stats: slow, as under memory pressure
			cur := inFlight.Add(1)
			for {
				p := peak.Load()
				if cur <= p || peak.CompareAndSwap(p, cur) {
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
			inFlight.Add(-1)
			_, _ = w.Write([]byte(cpuStats(1, 1)))
		}
	}))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)

	d := collect(t, docker.New(sock, fakeVMs{}))
	if len(d.Containers) != n {
		t.Fatalf("got %d containers, want %d", len(d.Containers), n)
	}
	if peak.Load() < 2 {
		t.Fatalf("stats requests were sequential (peak %d in flight)", peak.Load())
	}
}

func TestInspectResolvesAContainer(t *testing.T) {
	sock, _ := engine(t, map[string]string{
		"/containers/db/json": `{"Id":"abc123","Config":{"Labels":{"dev.headroom.lease":"lease-1-2"}},"State":{"Running":true}}`,
	})
	s := docker.New(sock, nil)
	id, labels, running, err := s.Inspect(context.Background(), "db")
	if err != nil || id != "abc123" || labels["dev.headroom.lease"] != "lease-1-2" || !running {
		t.Fatalf("Inspect = %q, %v, %v, %v", id, labels, running, err)
	}
	if _, _, _, err := s.Inspect(context.Background(), "gone"); err == nil {
		t.Fatal("want an error for no such container")
	}
	for _, ref := range []string{"", "../images/json", "db?x=1", "a/b"} {
		if _, _, _, err := s.Inspect(context.Background(), ref); err == nil {
			t.Errorf("Inspect(%q): want an error, not a request", ref)
		}
	}
}

// A Docker engine is asked for removals too, and one comes with the
// container's labels (#376).
func TestEventsStreamsRemovals(t *testing.T) {
	u, err := url.Parse(docker.EventsPath)
	if err != nil {
		t.Fatal(err)
	}
	if f := u.Query().Get("filters"); !strings.Contains(f, `"destroy"`) {
		t.Errorf("filters = %s, want destroy asked for", f)
	}
	sock, _ := engine(t, map[string]string{
		docker.EventsPath: `{"Type":"container","Action":"destroy","Actor":{"ID":"abc","Attributes":{"name":"quick","dev.headroom.lease":"lease-1-2"}},"time":1700000000,"timeNano":1700000000000000001}
`,
	})
	var got []string
	_ = docker.New(sock, nil).Events(context.Background(), 0, 0, func(action, id string, timeNano int64, attrs map[string]string) {
		got = append(got, fmt.Sprint(action, " ", id, " ", attrs["dev.headroom.lease"], " ", timeNano))
	})
	if want := []string{"destroy abc lease-1-2 1700000000000000001"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events = %q, want %q", got, want)
	}
}

func TestEventsStreamsContainerStartsAndExits(t *testing.T) {
	sock, _ := engine(t, map[string]string{
		docker.EventsPath: `{"Type":"container","Action":"start","Actor":{"ID":"abc","Attributes":{"name":"quick","dev.headroom.lease":"lease-1-2"}},"time":1700000000,"timeNano":1700000000000000001}
{"Type":"container","Action":"die","Actor":{"ID":"abc","Attributes":{"name":"quick","exitCode":"0"}},"time":1700000002}
{"Type":"container","Action":"die","Actor":{"ID":"def","Attributes":{"name":"old"}}}
`,
	})
	var got []string
	err := docker.New(sock, nil).Events(context.Background(), 0, 0, func(action, id string, timeNano int64, attrs map[string]string) {
		got = append(got, fmt.Sprint(action, " ", id, " ", attrs["name"], " ", attrs["dev.headroom.lease"], " ", timeNano))
	})
	// A first stream asks for no since; an event's time is its timeNano,
	// else its time in seconds, else 0 (#146).
	want := []string{"start abc quick lease-1-2 1700000000000000001", "die abc quick  1700000002000000000", "die def old  0"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events = %q, want %q", got, want)
	}
	if err == nil {
		t.Fatal("a stream that ends must say so: the caller reconnects")
	}
}

// Podman's compat /events, recorded from 6.1 around podman run --rm alpine
// true and podman run -d --name x, then podman stop x: it takes Docker's
// filter, names the actions as Docker does, and keeps the labels and name
// in Actor.Attributes (#67). Its rows after those are a compose stop then
// up (db), a restart policy's restart (crashy) and an API restart (api),
// in the order Podman 6.1 sends them (#335). Read as Docker's, the stream
// is delivered as it comes: no stop is made up.
func TestEventsReadPodmansStream(t *testing.T) {
	sock, _ := engine(t, map[string]string{docker.EventsPath: "events-podman.jsonl"})
	var got []string
	_ = docker.New(sock, nil).Events(context.Background(), 0, 0, func(action, id string, timeNano int64, attrs map[string]string) {
		got = append(got, fmt.Sprint(action, " ", id[len(id)-1:], " ", attrs["name"], " ", attrs["dev.headroom.lease"], " ", timeNano))
	})
	want := []string{
		"start 1 quick lease-1-2 1794208345991668809", "die 1 quick lease-1-2 1794208345993222684",
		"start 2 x lease-3-4 1794208346170808303", "die 2 x lease-3-4 1794208357292843244",
		"die 3 db  1794208360100000000", "start 3 db  1794208361200000000",
		"die 4 crashy  1794208362100000000", "start 4 crashy  1794208362400000000",
		"die 5 api  1794208363200000000", "start 5 api  1794208363300000000",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events = %q, want %q", got, want)
	}
}

// Podman sends no stop (#335): a Podman engine's stream asks for its
// restarts too, and a die then a start with no restart between is a stop
// then a start, the stop dated at the die and carrying the start's
// attributes: the container's labels and name, as its die's. A
// restart policy's restart (die, restart, start) and the API's (restart,
// die, start) make up none, and no restart is delivered.
func TestEventsMakeUpPodmansStops(t *testing.T) {
	sock, _ := engine(t, map[string]string{docker.PodmanEventsPath: "events-podman.jsonl"})
	var got []string
	_ = docker.NewKind(sock, protocol.EnginePodman).Events(context.Background(), 0, 0, func(action, id string, timeNano int64, attrs map[string]string) {
		got = append(got, fmt.Sprint(action, " ", id[len(id)-1:], " ", attrs["name"], " ", attrs["exitCode"], " ", timeNano))
	})
	want := []string{
		"start 1 quick  1794208345991668809", "die 1 quick 0 1794208345993222684",
		"start 2 x  1794208346170808303", "die 2 x 137 1794208357292843244",
		"die 3 db 137 1794208360100000000", "stop 3 db  1794208360100000000", "start 3 db  1794208361200000000",
		"die 4 crashy 1 1794208362100000000", "start 4 crashy  1794208362400000000",
		"die 5 api 137 1794208363200000000", "start 5 api  1794208363300000000",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events = %q, want %q", got, want)
	}
}

// Podman names a removal remove, and sends no destroy, nor anything for a
// filter that asks for one: recorded from 6.1 around podman create then rm,
// and podman run --rm. It is delivered as Docker's destroy, with the
// container's labels (#376).
func TestEventsReadPodmansRemovals(t *testing.T) {
	u, err := url.Parse(docker.PodmanEventsPath)
	if err != nil {
		t.Fatal(err)
	}
	if f := u.Query().Get("filters"); !strings.Contains(f, `"remove"`) {
		t.Errorf("filters = %s, want remove asked for", f)
	}
	sock, _ := engine(t, map[string]string{docker.PodmanEventsPath: "events-podman-remove.jsonl"})
	var got []string
	_ = docker.NewKind(sock, protocol.EnginePodman).Events(context.Background(), 0, 0, func(action, id string, timeNano int64, attrs map[string]string) {
		got = append(got, fmt.Sprint(action, " ", id[len(id)-1:], " ", attrs["name"], " ", attrs["dev.headroom.lease"], " ", timeNano))
	})
	want := []string{
		"destroy 1 made lease-1-2 1794208400000000001",
		"start 2 quick lease-3-4 1794208401000000001", "die 2 quick lease-3-4 1794208401000000002",
		"destroy 2 quick lease-3-4 1794208401000000003",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events = %q, want %q", got, want)
	}
}

// A Podman die is remembered for a minute (#335): a start within it makes
// up a stop, and one after it none, the readings having seen the container
// exit by then.
func TestEventsMakeUpNoStopForAnOldDie(t *testing.T) {
	const t0 = 1794208360000000000
	ev := func(action, id string, at int64) string {
		return fmt.Sprintf(`{"Type":"container","Action":%q,"Actor":{"ID":%q,"Attributes":{"name":%q}},"timeNano":%d}`, action, id, id, at)
	}
	sock, _ := engine(t, map[string]string{docker.PodmanEventsPath: strings.Join([]string{
		ev("die", "old", t0), ev("die", "new", t0+2e9),
		ev("start", "new", t0+59e9), ev("start", "old", t0+61e9),
	}, "\n") + "\n"})
	var got []string
	_ = docker.NewKind(sock, protocol.EnginePodman).Events(context.Background(), 0, 0, func(action, id string, timeNano int64, _ map[string]string) {
		got = append(got, fmt.Sprint(action, " ", id, " ", (timeNano-t0)/1e9))
	})
	want := []string{"die old 0", "die new 2", "stop new 2", "start new 59", "start old 61"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events = %q, want %q", got, want)
	}
}

// Containers that die and never start again (run --rm, compose down) are
// forgotten a minute after their die, so a stream that lives for days
// holds a minute's dies, not every one since it opened (#335).
func TestEventsForgetPodmansOldDies(t *testing.T) {
	ids := make([]string, 1000)
	for i := range ids {
		ids[i] = fmt.Sprint("c", i)
	}
	peak, last := docker.RememberedDies(ids, 1794208360000000000, 61e9)
	if peak > 61 || last != 0 {
		t.Fatalf("dies held: at most %d, then %d; want at most a minute's (61), then none", peak, last)
	}
}

// A reconnect asks for the events since a time, as Docker reads it:
// seconds, and nine digits of nanoseconds (#146).
func TestEventsAskForThoseSinceATime(t *testing.T) {
	sock, _ := engine(t, map[string]string{
		docker.EventsPath + "&since=1700000000.050000007": `{"Type":"container","Action":"start","Actor":{"ID":"abc"},"timeNano":1700000000050000007}
`,
	})
	var got []string
	_ = docker.New(sock, nil).Events(context.Background(), 1700000000050000007, 0, func(action, id string, _ int64, _ map[string]string) {
		got = append(got, action+" "+id)
	})
	if fmt.Sprint(got) != "[start abc]" {
		t.Fatalf("events = %q, want the stream since 1700000000.050000007", got)
	}
}

// Docker refusing the since is ErrBadSince, for the caller to ask again
// without it; a refusal of a stream with no since is not (#146).
func TestEventsSinceRefusedIsErrBadSince(t *testing.T) {
	sock, _ := engine(t, map[string]string{
		docker.EventsPath + "&since=1700000000.000000000": "!400",
		docker.EventsPath: "!400",
	})
	src := docker.New(sock, nil)
	noop := func(string, string, int64, map[string]string) {}
	if err := src.Events(context.Background(), 1700000000000000000, 0, noop); !errors.Is(err, docker.ErrBadSince) {
		t.Fatalf("err = %v, want ErrBadSince", err)
	}
	if err := src.Events(context.Background(), 0, 0, noop); err == nil || errors.Is(err, docker.ErrBadSince) {
		t.Fatalf("err = %v, want an error that is not ErrBadSince", err)
	}
}

// A replay bounded by until asks for it as Docker reads it, and ends,
// with no error, once Docker has sent the events up to it (#170).
func TestEventsUntilEndsWithTheReplay(t *testing.T) {
	sock, _ := engine(t, map[string]string{
		docker.EventsPath + "&since=1700000000.050000007&until=1700000002.000000009": `{"Type":"container","Action":"die","Actor":{"ID":"abc"},"timeNano":1700000001000000000}
`,
	})
	var got []string
	err := docker.New(sock, nil).Events(context.Background(), 1700000000050000007, 1700000002000000009, func(action, id string, _ int64, _ map[string]string) {
		got = append(got, action+" "+id)
	})
	if fmt.Sprint(got) != "[die abc]" || err != nil {
		t.Fatalf("events = %q, err = %v: want the replay to 1700000002.000000009, then nil", got, err)
	}
}

// The Docker VM's clock is /info's SystemTime, to the nanosecond (#170).
func TestClockReadsSystemTime(t *testing.T) {
	sock, _ := engine(t, map[string]string{"/info": `{"SystemTime":"2026-10-10T19:35:00.141843009Z"}`})
	got, err := docker.New(sock, nil).Clock(context.Background())
	if want := time.Date(2026, 10, 10, 19, 35, 0, 141843009, time.UTC).UnixNano(); got != want || err != nil {
		t.Fatalf("Clock = %d, %v, want %d", got, err, want)
	}
	if _, err := docker.New(filepath.Join(shortDir(t), "none.sock"), nil).Clock(context.Background()); err == nil {
		t.Fatal("no engine: want an error")
	}
}

// Docker's word that no such container exists is told apart from a
// failed lookup: a start of it starts nothing.
func TestInspectSaysNoSuchContainer(t *testing.T) {
	sock, _ := engine(t, map[string]string{})
	s := docker.New(sock, nil)
	if _, _, _, err := s.Inspect(context.Background(), "gone"); !errors.Is(err, docker.ErrNoSuchContainer) {
		t.Errorf("Inspect(gone) = %v, want ErrNoSuchContainer", err)
	}
	// Only a well-formed name or ID is known missing: anything Docker
	// might read otherwise is unknown, and costs.
	for _, ref := range []string{"x%", "a/b", "/db", "a b", "-x"} {
		if _, _, _, err := s.Inspect(context.Background(), ref); err == nil || errors.Is(err, docker.ErrNoSuchContainer) {
			t.Errorf("Inspect(%q) = %v, want an error that is not ErrNoSuchContainer", ref, err)
		}
	}
	if _, _, _, err := docker.New(filepath.Join(shortDir(t), "none.sock"), nil).Inspect(context.Background(), "db"); errors.Is(err, docker.ErrNoSuchContainer) {
		t.Fatal("no engine is not no such container")
	}
}

// A 404 that is not Docker's "No such container" (a proxy's) is unknown.
func TestInspectTrustsOnlyDockersNotFound(t *testing.T) {
	sock, _ := engine(t, map[string]string{"/containers/db/json": "!404"})
	if _, _, _, err := docker.New(sock, nil).Inspect(context.Background(), "db"); err == nil || errors.Is(err, docker.ErrNoSuchContainer) {
		t.Fatalf("err = %v", err)
	}
}

// The containers labelled with a lease are asked for by that label, in any
// state; none is an answer, and no answer an error (#397).
func TestLeaseStatesAsksByLabel(t *testing.T) {
	path := func(lease string) string {
		return "/containers/json?all=1&filters=" + url.QueryEscape(`{"label":["dev.headroom.lease=`+lease+`"]}`)
	}
	sock, _ := engine(t, map[string]string{
		path("lease-1-1"):    `[{"Id":"a","State":"created","Status":"Created"}]`,
		"/containers/a/json": `{"Id":"a","State":{"Status":"created"}}`,
		path("lease-1-2"):    `[]`,
	})
	s := docker.New(sock, nil)
	if got, err := s.LeaseStates(context.Background(), "lease-1-1"); err != nil || !slices.Equal(got, []string{"created"}) {
		t.Errorf("created: %q, %v", got, err)
	}
	if got, err := s.LeaseStates(context.Background(), "lease-1-2"); err != nil || len(got) != 0 {
		t.Errorf("none: %q, %v", got, err)
	}
	if _, err := s.LeaseStates(context.Background(), "lease-1-3"); err == nil {
		t.Error("the engine failed: want an error")
	}
	if _, err := docker.New(filepath.Join(shortDir(t), "none.sock"), nil).LeaseStates(context.Background(), "lease-1-1"); err == nil {
		t.Error("no engine: want an error")
	}
	if _, err := docker.New("", nil).LeaseStates(context.Background(), "lease-1-1"); err == nil {
		t.Error("no socket: want an error")
	}
}

// The list can say running a while after a container exited, so it only
// names the containers: each one's state is as inspect says. Without an
// answer for one of them there is none for the lease (#406).
func TestLeaseStatesAreAsInspected(t *testing.T) {
	list := "/containers/json?all=1&filters=" + url.QueryEscape(`{"label":["dev.headroom.lease=lease-1-1"]}`)
	const a, b = `{"Id":"a","State":"running"}`, `{"Id":"b","State":"running"}`
	for _, tc := range []struct {
		name   string
		routes map[string]string
		want   []string
		fails  bool
		asks   int
	}{
		{"exited since", map[string]string{list: "[" + a + "]", "/containers/a/json": `{"State":{"Status":"exited"}}`}, []string{"exited"}, false, 2},
		{"removed since", map[string]string{list: "[" + a + "]"}, nil, false, 2},
		{"two", map[string]string{list: "[" + a + "," + b + "]", "/containers/a/json": `{"State":{"Status":"exited"}}`,
			"/containers/b/json": `{"State":{"Status":"running"}}`}, []string{"exited", "running"}, false, 3},
		{"one of two fails", map[string]string{list: "[" + a + "," + b + "]", "/containers/a/json": `{"State":{"Status":"exited"}}`,
			"/containers/b/json": "!500"}, nil, true, 3},
		{"a proxy's 404", map[string]string{list: "[" + a + "]", "/containers/a/json": "!404"}, nil, true, 2},
		{"none", map[string]string{list: "[]"}, nil, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sock, _, served := loggedEngine(t, tc.routes)
			got, err := docker.New(sock, nil).LeaseStates(context.Background(), "lease-1-1")
			if !slices.Equal(got, tc.want) || (err != nil) != tc.fails {
				t.Errorf("states %q, err %v, want %q, an error %v", got, err, tc.want, tc.fails)
			}
			if n := len(served()); n != tc.asks {
				t.Errorf("asked %q, want %d requests", served(), tc.asks)
			}
		})
	}
	t.Run("no time left", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sock := filepath.Join(shortDir(t), "docker.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/containers/json":
				_, _ = io.WriteString(w, "["+a+","+b+"]")
			case "/containers/a/json":
				_, _ = io.WriteString(w, `{"State":{"Status":"exited"}}`)
			default:
				cancel() // the time runs out in b's inspect
				<-r.Context().Done()
			}
		}))
		srv.Listener = ln
		srv.Start()
		defer srv.Close()
		if got, err := docker.New(sock, nil).LeaseStates(ctx, "lease-1-1"); err == nil || got != nil {
			t.Errorf("states %q, err %v, want an error and none", got, err)
		}
	})
}
