// Package protocol defines the wire format between the headroom daemon and its
// clients: one JSON line in, one JSON line out, then the connection closes.
// The shim imports this package on every docker/podman/tart call, so it must
// stay dependency-free (ADR 0001).
package protocol

import (
	"cmp"
	"time"
)

// Version is the protocol version every request and reply carries.
const Version = 1

// Ops understood by the daemon.
const (
	OpPing   = "ping"
	OpStatus = "status"
	// OpCheck asks the policy (#24) whether a resource-creating call may go
	// ahead.
	OpCheck = "check"
	// OpRelease ends a check's lease when its call did not start (#28).
	OpRelease = "release"
)

// MaxLine bounds a single request or reply line.
const MaxLine = 1 << 20

// Request is one client call.
type Request struct {
	V  int    `json:"v"`
	Op string `json:"op"`
	// Check is the call to decide, for OpCheck.
	Check *CheckRequest `json:"check,omitempty"`
	// Release is the lease to end, for OpRelease.
	Release string `json:"release,omitempty"`
}

// CheckRequest describes a resource-creating call (#24).
type CheckRequest struct {
	// Worktree is the Orca worktree ID; empty for a manual call.
	Worktree string `json:"worktree,omitempty"`
	// Kind is container, compose, tart, pod (podman pod start, kube play)
	// or machine (podman machine start).
	Kind    string `json:"kind"`
	Command string `json:"command"`
	// CostBytes is the caller's estimate; 0 means the policy's default.
	CostBytes uint64 `json:"cost_bytes,omitempty"`
	// Cwd and Ancestors identify the caller when Worktree is empty (#28):
	// its working directory, and its parent PIDs, nearest first.
	Cwd       string `json:"cwd,omitempty"`
	Ancestors []int  `json:"ancestors,omitempty"`
	// MacOS is set for a tart run of a macOS VM, which takes one of the
	// macOS VM slots (R6, #29).
	MacOS bool `json:"macos,omitempty"`
	// VMUnknown is set when the VM's config was not found: it is counted as
	// macOS rather than let a third macOS VM by.
	VMUnknown bool `json:"vm_unknown,omitempty"`
	// PID is the calling process, for tart run: it becomes tart, so its exit
	// before its VM appears means the run failed (#29). For a run or create
	// it becomes the CLI: once it exits, the daemon asks Docker whether the
	// call started anything (#397).
	PID int `json:"pid,omitempty"`
	// RealCwd is Cwd with symlinks resolved, when that differs: a worktree
	// may be known by either spelling.
	RealCwd string `json:"real_cwd,omitempty"`
	// Target and Name are what the call starts: the image, container,
	// compose project or VM, and a run's --name. The lease uses them to
	// bind its own container (#33); they are never shown or logged.
	Target string `json:"target,omitempty"`
	Name   string `json:"name,omitempty"`
	// Labelled is set when the shim adds the lease's ID to the container
	// as LeaseLabel (a run or create): its lease binds that container only.
	Labelled bool `json:"labelled,omitempty"`
	// Op is the call's subcommand (run, create, start, restart, up, ...).
	Op string `json:"op,omitempty"`
	// Engine is the endpoint a docker call talks to, as its CLI resolves
	// it (DOCKER_HOST, else the context's): the daemon looks a start's
	// container up only when that is its own socket. "" when unknown.
	Engine string `json:"engine,omitempty"`
	// MultiTarget is set for a start or restart of several containers.
	MultiTarget bool `json:"multi_target,omitempty"`
	// Targets are all the containers a start or restart names, as given.
	Targets []string `json:"targets,omitempty"`
	// Idle is set for a compose call Compose's own dry run (--dry-run)
	// said creates, recreates and starts nothing.
	Idle bool `json:"idle,omitempty"`
	// Guessed is set when a compose call's Target is the name Compose
	// gives by default, guessed because its config failed (#84).
	Guessed bool `json:"guessed,omitempty"`
	// ComposeDir is the working dir Compose will label a compose call's
	// project with, absolute, or "" when the shim cannot be sure of it
	// (#158). An older daemon ignores it; an older shim sends none.
	ComposeDir string `json:"compose_dir,omitempty"`
	// Unnamed is set for a compose call whose project name the shim cannot
	// know (a file on stdin, #122): ComposeDir, which is then set, keys its
	// lease, and Target, the dir's name, is ignored. An older daemon keys it
	// by Target, as before.
	Unnamed bool `json:"unnamed,omitempty"`
	// Wait is set for a call that waits for room (BUDGET_WAIT=1): denied
	// only for what waiting may fix, it is queued, and the decision gives
	// it a ticket (#72). Ticket is the one its last ask was given: it keeps
	// its place. An older daemon ignores both, and gives none.
	Wait   bool   `json:"wait,omitempty"`
	Ticket string `json:"ticket,omitempty"`
}

// WaitPoll is how often a waiting call asks again (#72).
const WaitPoll = 2 * time.Second

// ComposeTimeout bounds each docker compose command the shim runs before
// it asks (its config, its dry run), and ComposeWaitDelay the wait for its
// output after that. A waiting compose call runs the dry run before each
// ask, so the daemon sizes a ticket's life by them (#72).
const (
	ComposeTimeout   = 2 * time.Second
	ComposeWaitDelay = 500 * time.Millisecond
)

// LeaseLabel carries a gated run's lease ID on its container, so the
// daemon tells it from one started past the shim (#33).
const LeaseLabel = "dev.headroom.lease"

// LeaseOf is the lease a container's labels name: none for a container
// Compose made (its config hash), as the shim labels only a run or create,
// so a service's labels cannot name another worktree's lease.
func LeaseOf(labels map[string]string) string {
	if labels[ComposeConfigHashLabel] != "" {
		return ""
	}
	return labels[LeaseLabel]
}

// How a check's worktree was found (Decision.IdentifiedBy).
const (
	IdentifiedByCaller  = "caller"  // named by the caller: HEADROOM_WORKTREE, ORCA_WORKTREE_ID or --worktree
	IdentifiedByCwd     = "cwd"     // the working directory is in the worktree
	IdentifiedByProcess = "process" // the caller descends from its terminal
)

// Decision is the policy's answer to a CheckRequest.
type Decision struct {
	Allow bool `json:"allow"`
	// Worktree is the worktree the call was decided for, "" for a manual
	// call, and IdentifiedBy how it was found.
	Worktree     string `json:"worktree,omitempty"`
	IdentifiedBy string `json:"identified_by,omitempty"`
	// Retry is true when waiting may let the call through.
	Retry   bool     `json:"retry,omitempty"`
	Reasons []Reason `json:"reasons,omitempty"`
	// Message explains the decision to an agent.
	Message       string `json:"message"`
	HeadroomBytes *int64 `json:"headroom_bytes,omitempty"`
	CostBytes     uint64 `json:"cost_bytes"`
	// Holding is the worktree's own containers and VMs.
	Holding []Held `json:"holding,omitempty"`
	// LeaseID names the reservation an allow made (#25).
	LeaseID string `json:"lease_id,omitempty"`
	// LeasedBytes is what earlier allows had reserved, and not yet shown up,
	// when this decision was made.
	LeasedBytes uint64 `json:"leased_bytes,omitempty"`
	// Ticket is a waiting call's place in the queue, when it was denied and
	// queued (#72): its next ask sends it back.
	Ticket string `json:"ticket,omitempty"`
}

// Waiter is a waiting call queued for room (#72): until it is allowed,
// what it would cost, and its macOS slot, are held for it against every
// call that came later.
type Waiter struct {
	Ticket   string    `json:"ticket"`
	Worktree string    `json:"worktree"`
	Command  string    `json:"command"`
	Bytes    uint64    `json:"bytes"`
	MacOS    bool      `json:"macos,omitempty"`
	Since    time.Time `json:"since"`
}

// Lease reserves an allowed call's cost until its container or VM appears,
// or until it expires (R10, #25).
type Lease struct {
	ID       string    `json:"id"`
	Worktree string    `json:"worktree,omitempty"`
	Kind     string    `json:"kind"`
	Command  string    `json:"command"`
	Bytes    uint64    `json:"bytes"`
	Created  time.Time `json:"created"`
	Expires  time.Time `json:"expires"`
}

// Ungated is a container or VM that appeared without a check through the
// shim, so no lease was taken for it (R4, #33): started through the socket
// or an SDK, by a login shell that put the real binary first, by an agent
// not launched through headroom run, or while the daemon was down.
type Ungated struct {
	Key  string `json:"key"` // container:<id>, vm:<name> or machine:<name>
	Name string `json:"name"`
	Kind string `json:"kind"` // container, compose, vm (Tart's) or machine (a Podman machine's VM)
	// Worktree is the worktree it is attributed to; "" when none.
	Worktree string    `json:"worktree,omitempty"`
	Since    time.Time `json:"since"`
}

// Reason is one policy rule's verdict.
type Reason struct {
	Code  string `json:"code"`
	Text  string `json:"text"`
	Retry bool   `json:"retry,omitempty"`
}

// Held is one of a worktree's containers or VMs.
type Held struct {
	Name  string `json:"name"`
	Bytes uint64 `json:"bytes"`
}

// Reply is the daemon's answer to one Request.
type Reply struct {
	V        int       `json:"v"`
	OK       bool      `json:"ok"`
	Error    string    `json:"error,omitempty"`
	Snapshot *Snapshot `json:"snapshot,omitempty"`
	// Decision answers OpCheck.
	Decision *Decision `json:"decision,omitempty"`
	// PID is the daemon's process ID, on ping: install uses it to tell the
	// launchd daemon from one started in a terminal.
	PID int `json:"pid,omitempty"`
}

// Snapshot is the daemon's current view of every source. It is immutable once
// published. Collectors (#14–#18) add their typed sections here.
type Snapshot struct {
	// Seq counts completed collection ticks; 0 means nothing collected yet.
	Seq         uint64                  `json:"seq"`
	CollectedAt time.Time               `json:"collected_at"`
	Sources     map[string]SourceStatus `json:"sources"`

	Host *Host `json:"host,omitempty"`
	// Engines are the container engines that speak the Docker API, in
	// candidate order (#227): nil before a reading, empty when none is there.
	Engines []Engine `json:"engines"`
	Tart    *Tart    `json:"tart,omitempty"`
	// Podman is absent while no Podman machine runs.
	Podman *Podman `json:"podman,omitempty"`
	// VMs is absent while every VM process has a known owner.
	VMs      *VMs      `json:"vms,omitempty"`
	Orca     *Orca     `json:"orca,omitempty"`
	LMStudio *LMStudio `json:"lmstudio,omitempty"`
	Ollama   *Ollama   `json:"ollama,omitempty"`

	// Budget is derived from the sections above once per tick (R2).
	Budget *Budget `json:"budget,omitempty"`
	// Attribution assigns containers and Tart VMs to worktrees, derived once
	// per tick (R3).
	Attribution *Attribution `json:"attribution,omitempty"`
	// Leases are the open reservations, oldest first (#25).
	Leases []Lease `json:"leases,omitempty"`
	// Ungated are containers and VMs that appeared without a check (R4,
	// #33), oldest first.
	Ungated []Ungated `json:"ungated,omitempty"`
	// Waiting are the calls queued for room, first come first (#72).
	Waiting []Waiter `json:"waiting,omitempty"`
}

// Attribution is what each worktree runs (R3).
type Attribution struct {
	// Worktrees are Orca's live worktrees, in Orca's order, including those
	// that run nothing.
	Worktrees []WorktreeUsage `json:"worktrees"`
	// Unattributed holds what matched no live worktree, or several.
	Unattributed Usage `json:"unattributed"`
	// OrcaStale means Orca's latest read failed: worktrees are the last
	// ones seen, and may have changed since.
	OrcaStale bool `json:"orca_stale,omitempty"`
}

// ComposeWorkingDirLabel is the label Docker Compose sets on a container to
// its project directory.
const ComposeWorkingDirLabel = "com.docker.compose.project.working_dir"

// ComposeProjectLabel is the label Docker Compose sets on a container to its
// project name.
const ComposeProjectLabel = "com.docker.compose.project"

// Other labels Docker Compose sets on each container it makes: its
// config's hash, whether it is a compose run's one-off ("True"), and its
// service.
const (
	ComposeConfigHashLabel = "com.docker.compose.config-hash"
	ComposeOneoffLabel     = "com.docker.compose.oneoff"
	ComposeServiceLabel    = "com.docker.compose.service"
)

// WorktreeUsage is one worktree and what it runs.
type WorktreeUsage struct {
	ID      string `json:"id"`
	Path    string `json:"path"`
	Name    string `json:"name"`
	Project string `json:"project,omitempty"`
	Usage
	// The agents' own processes, from Orca (RSS); absent when Orca's memory
	// diagnostics failed.
	AgentMemoryBytes *uint64  `json:"agent_memory_bytes,omitempty"`
	AgentCPUPercent  *float64 `json:"agent_cpu_percent,omitempty"`
}

// Usage is a set of containers and Tart VMs, with totals.
type Usage struct {
	Containers           []AttributedContainer `json:"containers"`
	ContainerMemoryBytes uint64                `json:"container_memory_bytes"`
	// ContainerCPUPercent is absent while any container's CPU is unknown
	// (its first tick).
	ContainerCPUPercent *float64       `json:"container_cpu_percent,omitempty"`
	TartVMs             []AttributedVM `json:"tart_vms"`
	// TartMemoryBytes is the VMs' configured memory, what they reserve.
	TartMemoryBytes uint64 `json:"tart_memory_bytes"`
	// TartFootprintBytes is absent when a VM's footprint is unknown.
	TartFootprintBytes *uint64 `json:"tart_footprint_bytes,omitempty"`
	// TartCPUPercent is absent while any VM's CPU is unknown.
	TartCPUPercent *float64 `json:"tart_cpu_percent,omitempty"`
}

// AttributedContainer is a container and how it was matched (By), or why it
// was not (Reason).
type AttributedContainer struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	MemoryBytes uint64   `json:"memory_bytes"`
	CPUPercent  *float64 `json:"cpu_percent,omitempty"`
	By          string   `json:"by,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	// Engine is the container's engine, as Container.Engine (#227).
	Engine string `json:"engine,omitempty"`
}

// AttributedVM is a Tart VM and how it was matched (By), or why it was not
// (Reason).
type AttributedVM struct {
	Name           string   `json:"name"`
	MemoryBytes    uint64   `json:"memory_bytes"`
	FootprintBytes *uint64  `json:"footprint_bytes,omitempty"`
	CPUPercent     *float64 `json:"cpu_percent,omitempty"`
	By             string   `json:"by,omitempty"`
	Reason         string   `json:"reason,omitempty"`
}

// Budget is reserved vs. used vs. headroom (R2). Reserved is what running
// workloads hold or may grow into; headroom is what is left to admit more.
type Budget struct {
	// TotalBytes is the host's physical memory.
	TotalBytes    uint64 `json:"total_bytes"`
	ReservedBytes uint64 `json:"reserved_bytes"`
	// HeadroomBytes is total minus reserved; negative when over-committed,
	// absent while the host's total is unknown. Used memory is Host.UsedBytes.
	HeadroomBytes *int64 `json:"headroom_bytes,omitempty"`
	// UnaccountedBytes is memory in use that no component explains: macOS,
	// Orca, the agents and everything else, which the host baseline reserves
	// for. It is what #23 learns host_baseline_gb from. Signed, because its
	// inputs are read at slightly different instants. Compressed memory is
	// counted at full size on both sides, as footprints count it, except a
	// VM's compressed share, counted at compressed size on both sides (#311),
	// so the figure holds under compression; pages swapped out to disk are
	// not (#23). Absent when host used, compressed or a component's footprint is
	// unknown.
	UnaccountedBytes *int64 `json:"unaccounted_bytes,omitempty"`
	// Components are docker, tart, podman (while a Podman machine runs),
	// other_vms (while a VM no known owner claims runs), lmstudio, ollama and
	// host_baseline, in that order.
	Components []BudgetComponent `json:"components"`
	// Unknown names sources with no reading yet. They count as 0, so headroom
	// is then an upper bound.
	Unknown []string `json:"unknown,omitempty"`
	// Stale names budget inputs whose latest read failed; their last good
	// reading is used, so the budget may lag what is running now.
	Stale []string `json:"stale,omitempty"`
}

// BudgetComponent is one part of the reservation.
type BudgetComponent struct {
	Name          string `json:"name"`
	ReservedBytes uint64 `json:"reserved_bytes"`
	// UsedBytes is what it costs the host now; absent when unknown.
	UsedBytes *uint64 `json:"used_bytes,omitempty"`
}

// LMStudio is LM Studio's loaded models and what they cost (R1).
type LMStudio struct {
	Installed bool `json:"installed"`
	// Running is false when LM Studio's backend is not running. headroom
	// never starts it: the lms CLI would wake it.
	Running bool          `json:"running"`
	Models  []LoadedModel `json:"models"`
	// FootprintBytes is what LM Studio's backend and every process under it
	// cost the host (phys_footprint). A loaded model's worker costs about its
	// file size plus context and runtime: the real figure, which LM Studio
	// itself does not report. Absent when it could not be read.
	FootprintBytes *uint64 `json:"footprint_bytes,omitempty"`
	FootprintError string  `json:"footprint_error,omitempty"`
}

// LoadedModel is one model loaded in LM Studio, as lms ps reports it.
type LoadedModel struct {
	Key  string `json:"key"`
	Type string `json:"type"` // llm or embedding
	// Format is the weights format: gguf (llama.cpp) or safetensors (MLX).
	Format string `json:"format"`
	// SizeBytes is the model's file size; it stays reserved while loaded,
	// even when idle (R2).
	SizeBytes     uint64     `json:"size_bytes"`
	ContextLength int        `json:"context_length"`
	Status        string     `json:"status"`
	LastUsedAt    *time.Time `json:"last_used_at,omitempty"`
	// TTL is the idle time after which LM Studio unloads the model; absent
	// when it stays loaded until unloaded by hand.
	TTL *time.Duration `json:"ttl_ns,omitempty"`
}

// Ollama is Ollama's loaded models and what they cost (R1).
type Ollama struct {
	// Installed is true when the ollama binary or Ollama.app was found.
	Installed bool `json:"installed"`
	// Running is false when no Ollama server is running. headroom never
	// starts it, and asks its API only once it runs.
	Running bool          `json:"running"`
	Models  []OllamaModel `json:"models"`
	// ModelsError says why the model list is unknown while the server runs.
	ModelsError string `json:"models_error,omitempty"`
	// FootprintBytes is what the Ollama server and its runners (one per
	// loaded model) cost the host (phys_footprint). Absent when it could not
	// be read.
	FootprintBytes *uint64 `json:"footprint_bytes,omitempty"`
	FootprintError string  `json:"footprint_error,omitempty"`
}

// OllamaModel is one model loaded in Ollama, as /api/ps reports it.
type OllamaModel struct {
	Name string `json:"name"`
	// SizeBytes is the model's size in memory, weights and context; it stays
	// reserved while loaded, even when idle (R2).
	SizeBytes uint64 `json:"size_bytes"`
	// VRAMBytes is the part of SizeBytes on the GPU.
	VRAMBytes     uint64 `json:"vram_bytes"`
	ContextLength int    `json:"context_length"`
	// ExpiresAt is when Ollama unloads the model if it stays idle; absent
	// when it stays loaded until unloaded by hand (keep_alive < 0).
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// Orca is the state of Orca's worktrees and agents (R1).
type Orca struct {
	// Installed is false when no orca CLI was found.
	Installed bool `json:"installed"`
	// Running is false when the Orca app is not running.
	Running bool `json:"running"`
	// AppMemoryBytes is Orca's own memory (main, renderer, helpers), RSS.
	AppMemoryBytes uint64     `json:"app_memory_bytes"`
	Worktrees      []Worktree `json:"worktrees"`
	// MemoryError is set when Orca's memory diagnostics could not be read;
	// memory, CPU and session PIDs are then unknown, not zero.
	MemoryError string `json:"memory_error,omitempty"`
}

// Worktree is one local, unarchived Orca worktree.
type Worktree struct {
	// ID is <repoId>::<path>, the same value as ORCA_WORKTREE_ID.
	ID   string `json:"id"`
	Path string `json:"path"`
	Name string `json:"name"`
	// Project is Orca's repo name; empty from an Orca that sends none.
	Project string `json:"project,omitempty"`
	Branch  string `json:"branch"`
	// Status is Orca's worktree status: working, active or inactive.
	Status         string    `json:"status"`
	LiveTerminals  int       `json:"live_terminals"`
	LastActivityAt time.Time `json:"last_activity_at"`
	Agents         []Agent   `json:"agents"`

	// The agents' own processes in this worktree, from Orca's memory
	// diagnostics. Memory is RSS, which overcounts shared pages.
	MemoryBytes uint64  `json:"memory_bytes"`
	CPUPercent  float64 `json:"cpu_percent"`
	// SessionPIDs are the root processes of the worktree's terminals, for
	// attribution by process tree (R3).
	SessionPIDs []int `json:"session_pids,omitempty"`
}

// Agent is one coding agent in a worktree. State is set by Orca's agent
// status hooks: working, waiting, done, ...
type Agent struct {
	PaneKey    string    `json:"pane_key"`
	Type       string    `json:"type"`
	State      string    `json:"state"`
	StateSince time.Time `json:"state_since"`
}

// Tart is the state of Tart VMs (R1).
type Tart struct {
	// Installed is false when no tart binary was found.
	Installed bool `json:"installed"`
	// VMs are the running VMs.
	VMs []TartVM `json:"vms"`
	// MacOSRunning counts running macOS VMs: Apple's licence allows two (R6).
	MacOSRunning int `json:"macos_running"`
	// VMError is set when VM processes could not be read; footprints are
	// then unknown, not zero.
	VMError string `json:"vm_error,omitempty"`
	// LaunchError is set when tart run processes could not be read; launch
	// details (attribution only) are then missing.
	LaunchError string `json:"launch_error,omitempty"`
}

// Podman is the running Podman machines' VMs (R1), read from their VM
// processes (internal/vmproc).
type Podman struct {
	VMs []PodmanVM `json:"vms"`
	// Warnings are about what runs beside them: Docker Desktop's VM.
	Warnings []string `json:"warnings,omitempty"`
}

// PodmanVM is one running Podman machine's VM process.
type PodmanVM struct {
	Machine string `json:"machine"`
	PID     int    `json:"pid"`
	// FootprintBytes is what the VM process costs the host (phys_footprint).
	FootprintBytes uint64 `json:"footprint_bytes"`
	// SwappedBytes is the part of the footprint macOS has compressed, at
	// full size (footprint --swapped); absent when it could not be read.
	SwappedBytes *uint64 `json:"swapped_bytes,omitempty"`
}

// VMs is the VM processes no known owner (Docker Desktop, Tart, Podman)
// claims, read from the VM process listing (internal/vmproc).
type VMs struct {
	Other []OtherVM `json:"other"`
}

// OtherVM is one VM process no known owner claims.
type OtherVM struct {
	PID int `json:"pid"`
	// Name is the process's command name.
	Name string `json:"name"`
	// FootprintBytes is what the VM process costs the host (phys_footprint).
	FootprintBytes uint64 `json:"footprint_bytes"`
	// SwappedBytes is the part of the footprint macOS has compressed, at
	// full size (footprint --swapped); absent when it could not be read.
	SwappedBytes *uint64 `json:"swapped_bytes,omitempty"`
}

// TartVM is one running Tart VM.
type TartVM struct {
	Name string `json:"name"`
	// OS is darwin or linux.
	OS   string `json:"os"`
	CPUs int    `json:"cpus"`
	// MemoryBytes is the configured memory: what the VM reserves (R2).
	MemoryBytes uint64 `json:"memory_bytes"`
	// FootprintBytes is what the VM process costs the host now
	// (phys_footprint); absent if its process was not found (e.g. booting),
	// which means unknown, not free.
	FootprintBytes *uint64 `json:"footprint_bytes,omitempty"`
	// SwappedBytes is the part of the footprint macOS has compressed, at
	// full size (footprint --swapped); absent when it could not be read.
	SwappedBytes *uint64 `json:"swapped_bytes,omitempty"`
	// CPUPercent is the VM process's CPU use since the previous reading,
	// 100 = one core; absent on its first reading or if it could not be
	// read.
	CPUPercent *float64 `json:"cpu_percent,omitempty"`

	// How the VM was launched, for attribution (R3). tart run changes its own
	// cwd to the VM bundle, so the launching shell is its parent.
	RunPID int `json:"run_pid,omitempty"`
	// RunPIDs are the PIDs of every live tart run of this VM, RunPID among
	// them: a refused or duplicate run may list beside the one that runs it,
	// in no stable order (#205).
	RunPIDs []int `json:"run_pids,omitempty"`
	// LaunchCwd is the cwd of tart run's parent; empty if it has exited.
	LaunchCwd string `json:"launch_cwd,omitempty"`
	// SharedDirs are the host paths of --dir shares.
	SharedDirs []string `json:"shared_dirs,omitempty"`
}

// SizeBytes is what the VM holds: its configured memory, or, while its
// config is unknown, the larger of its footprint (nil counts as 0) and
// defaultBytes, the cost of an unknown tart run (#277).
func (vm TartVM) SizeBytes(defaultBytes uint64) uint64 {
	if vm.MemoryBytes > 0 {
		return vm.MemoryBytes
	}
	var fp uint64
	if vm.FootprintBytes != nil {
		fp = *vm.FootprintBytes
	}
	return max(fp, defaultBytes)
}

// Engine kinds, read from an engine's /version (#227).
const (
	EngineDockerDesktop = "docker-desktop"
	EngineDocker        = "docker"
	EnginePodman        = "podman"
)

// Engine is one container engine's state (R1, #227): Docker Desktop, or
// another engine that speaks the Docker API on a Unix socket.
type Engine struct {
	// Kind is docker-desktop, docker or podman; empty while it does not
	// answer.
	Kind string `json:"kind,omitempty"`
	// Socket is the first socket it was found on.
	Socket string `json:"socket"`
	// ID is /info's ID: sockets that answer with one ID are one engine. A
	// Podman engine's /info ID changes on every request, so its ID is
	// podman:<machine>, or its socket's resolved path (#228).
	ID string `json:"id,omitempty"`
	// Machine is the Podman machine whose socket reaches it (#228): its VM
	// is that machine's.
	Machine string `json:"machine,omitempty"`
	// Running is false when nothing answers on the socket.
	Running bool `json:"running"`
	// Error is why an untrusted candidate (a Docker context's socket) could
	// not be read: it is then not running (#227, amendment 4).
	Error string `json:"error,omitempty"`
	// VMLimitBytes is the VM's configured memory (/info MemTotal): the
	// ceiling it grows to, which the budget reserves (#311).
	VMLimitBytes uint64 `json:"vm_limit_bytes"`
	// VMRunning is false while Resource Saver has stopped the VM, even though
	// the API still answers.
	VMRunning bool `json:"vm_running"`
	// VMFootprintBytes is what the VM process costs the host (phys_footprint):
	// overhead plus the guest's high-water mark, which it does not give back.
	VMFootprintBytes uint64 `json:"vm_footprint_bytes"`
	// VMSwappedBytes is the part of VMFootprintBytes macOS has compressed,
	// at full size (footprint --swapped); absent when it could not be read.
	VMSwappedBytes *uint64 `json:"vm_swapped_bytes,omitempty"`
	// VMError is set when the VM process could not be read, is not known
	// for the engine's kind, or is not found while containers run (#268);
	// VMRunning and VMFootprintBytes are then unknown, not zero.
	VMError    string      `json:"vm_error,omitempty"`
	Containers []Container `json:"containers"`
	// Pods is a Podman engine's pods, running or not, from its libpod pod
	// list (#294); absent when that list fails, and for other engines.
	Pods []Pod `json:"pods,omitempty"`
}

// Pod is one Podman pod: how many containers it has, the infra included,
// and how many of them run.
type Pod struct {
	Name       string `json:"name"`
	ID         string `json:"id"`
	Containers int    `json:"containers"`
	Running    int    `json:"running"`
}

// RunningEngines is how many of engines answer.
func RunningEngines(engines []Engine) int {
	n := 0
	for _, e := range engines {
		if e.Running {
			n++
		}
	}
	return n
}

// Containers returns every engine's containers in engine order, each with
// its engine. A container is named by its own ID whatever the number of
// engines: Docker's and Podman's IDs are random 256-bit values, unique
// across engines (#227).
func (s *Snapshot) Containers() []Container {
	var out []Container
	for _, e := range s.Engines {
		for _, c := range e.Containers {
			c.Engine = cmp.Or(e.ID, e.Socket)
			out = append(out, c)
		}
	}
	return out
}

// Container is one running container.
type Container struct {
	ID     string            `json:"id"`
	Name   string            `json:"name"`
	Image  string            `json:"image"`
	Labels map[string]string `json:"labels,omitempty"`
	// Mounts are the host paths of bind mounts, for worktree attribution (R3).
	Mounts []string `json:"mounts,omitempty"`
	// MemoryBytes is usage minus inactive file cache, as docker stats shows.
	MemoryBytes uint64 `json:"memory_bytes"`
	// CPUPercent is CPU use since the previous tick, 100 = one core, as
	// docker stats shows; absent on a container's first tick.
	CPUPercent *float64 `json:"cpu_percent,omitempty"`
	// Engine is the ID of the engine it runs on (its socket if the engine
	// gave none), set by Snapshot.Containers (#227).
	Engine string `json:"engine,omitempty"`
	// Pod and PodID are the name and ID of the Podman pod it is in, from
	// the Podman engine's libpod API: Podman labels no pod's containers
	// (#230). A pod start's or kube play's lease binds them by the pod.
	Pod   string `json:"pod,omitempty"`
	PodID string `json:"pod_id,omitempty"`
}

// Host is the host's memory state (R1, R4 top line).
type Host struct {
	TotalBytes uint64 `json:"total_bytes"`
	// CPUs is the logical core count (hw.logicalcpu); 0 when unknown.
	CPUs int `json:"cpus"`
	// Load1 and Load5 are the 1- and 5-minute load averages (vm.loadavg);
	// absent when unknown.
	Load1 *float64 `json:"load1,omitempty"`
	Load5 *float64 `json:"load5,omitempty"`
	// Pressure is the kernel's level: normal, warn or critical (Activity
	// Monitor's green, yellow, red), or unknown for a level this build does
	// not recognise.
	Pressure string `json:"pressure"`
	// FreePercent is the kernel's free-memory percentage, the signal
	// `memory_pressure` reports.
	FreePercent int `json:"free_percent"`
	// UsedBytes is Activity Monitor's "Memory Used": app memory, wired and
	// compressed. Absent where the kernel lacks one of its counters.
	UsedBytes *uint64 `json:"used_bytes,omitempty"`
	// CompressorBytes is what the compressor occupies, a part of UsedBytes.
	CompressorBytes *uint64 `json:"compressor_bytes,omitempty"`
	// CompressedBytes is what the compressor holds, at its uncompressed size:
	// the size process footprints count compressed pages at. Absent on
	// macOS 15.
	CompressedBytes *uint64 `json:"compressed_bytes,omitempty"`

	SwapTotalBytes uint64 `json:"swap_total_bytes"`
	SwapUsedBytes  uint64 `json:"swap_used_bytes"`
	// Swap-in/out events per second since the previous sample, in the unit
	// the kernel's vm.compressor.swapper totals count (unverified; see #23).
	// Absent on the first sample and where the kernel lacks the counters.
	SwapinsPerSec  *float64 `json:"swapins_per_sec,omitempty"`
	SwapoutsPerSec *float64 `json:"swapouts_per_sec,omitempty"`

	Trend Trend `json:"trend"`
}

// Trend summarises pressure over the trailing window (5 minutes by default).
type Trend struct {
	Samples int `json:"samples"`
	// Worst is the highest pressure level seen in the window.
	Worst string `json:"worst"`
	// Seconds spent at warn and at critical; each sample's level covers the
	// interval leading up to it.
	WarnSeconds     float64 `json:"warn_seconds"`
	CriticalSeconds float64 `json:"critical_seconds"`
	MinFreePercent  int     `json:"min_free_percent"`
	// FreeSlopePerMin is the least-squares slope of free % per minute.
	FreeSlopePerMin float64 `json:"free_slope_per_min"`
	// Direction of pressure: rising (free memory falling), steady, falling,
	// or unknown until a minute of history exists.
	Direction string `json:"direction"`
}

// SourceStatus is the health of one source as of the latest tick.
type SourceStatus struct {
	// At is when the source last succeeded; zero if it never has.
	At time.Time `json:"at"`
	// Took is how long the latest attempt ran.
	Took time.Duration `json:"took_ns"`
	// Began is when the last good reading's attempt began: a change after
	// it may be missing from the reading.
	Began time.Time `json:"began,omitzero"`
	// Err is the latest attempt's error, if it failed.
	Err string `json:"error,omitempty"`
	// Stale means the latest attempt failed and the snapshot holds the last
	// good reading, if any.
	Stale bool `json:"stale"`
	// StaleSince is the first failed tick since the last good reading, or
	// since the daemon started; zero while the source is not stale.
	StaleSince time.Time `json:"stale_since,omitzero"`
}
