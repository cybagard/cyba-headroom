package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestDir(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"explicit override wins", map[string]string{"HEADROOM_CONFIG_DIR": "/x", "XDG_CONFIG_HOME": "/y", "HOME": "/h"}, "/x"},
		{"xdg", map[string]string{"XDG_CONFIG_HOME": "/y", "HOME": "/h"}, "/y/headroom"},
		{"home, not Library/Application Support", map[string]string{"HOME": "/h"}, "/h/.config/headroom"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Dir(env(tt.env))
			if err != nil || got != tt.want {
				t.Fatalf("Dir() = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
	if _, err := Dir(env(nil)); err == nil {
		t.Fatal("Dir() with no HOME: want error")
	}
}

func TestLoadMissingFileGivesDefaults(t *testing.T) {
	dir := shortTempDir(t)
	cfg, err := Load(env(map[string]string{"HEADROOM_CONFIG_DIR": dir}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Socket != filepath.Join(dir, "d.sock") || cfg.ShimDir != filepath.Join(dir, "shims") {
		t.Errorf("paths = %q, %q", cfg.Socket, cfg.ShimDir)
	}
	if cfg.Policy.LeaseTimeout.Duration != 2*time.Minute {
		t.Errorf("lease timeout = %v, want 2m (R10)", cfg.Policy.LeaseTimeout)
	}
	if cfg.Policy.DaemonTimeout.Duration != 500*time.Millisecond {
		t.Errorf("daemon timeout = %v, want 500ms (R7)", cfg.Policy.DaemonTimeout)
	}
	if cfg.Policy.WaitTimeout.Duration != 10*time.Minute {
		t.Errorf("wait timeout = %v, want 10m (BUDGET_WAIT, #28)", cfg.Policy.WaitTimeout)
	}
	if cfg.Policy.MinHeadroomGB != 0 || cfg.Policy.PerWorktreeCapGB != 0 {
		t.Error("thresholds must default to 0 (unset) until the baseline (#23)")
	}
}

func TestDockerSocket(t *testing.T) {
	dir := shortTempDir(t)
	cases := []struct {
		name, file string
		env        map[string]string
		want       string
	}{
		{"Docker Desktop default", "", map[string]string{"HOME": "/Users/dev"}, "/Users/dev/.docker/run/docker.sock"},
		{"DOCKER_HOST unix socket", "", map[string]string{"HOME": "/Users/dev", "DOCKER_HOST": "unix:///var/run/docker.sock"}, "/var/run/docker.sock"},
		{"DOCKER_HOST over TCP is not a local engine", "", map[string]string{"HOME": "/Users/dev", "DOCKER_HOST": "tcp://10.0.0.5:2375"}, "/Users/dev/.docker/run/docker.sock"},
		{"config file wins", "[docker]\nsocket = \"/tmp/d.sock\"\n", map[string]string{"HOME": "/Users/dev", "DOCKER_HOST": "unix:///var/run/docker.sock"}, "/tmp/d.sock"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			write(t, dir, tc.file)
			tc.env["HEADROOM_CONFIG_DIR"] = dir
			cfg, err := Load(env(tc.env))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Docker.Socket != tc.want {
				t.Fatalf("docker socket = %q, want %q", cfg.Docker.Socket, tc.want)
			}
		})
	}
}

func TestDockerSocketWithoutHOMEIsLeftUnset(t *testing.T) {
	// Never a relative ".docker/run/docker.sock", which would resolve against
	// the daemon's cwd. Unset makes the docker source report the problem.
	cfg, err := Load(env(map[string]string{"HEADROOM_CONFIG_DIR": shortTempDir(t)}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Docker.Socket != "" {
		t.Fatalf("docker socket = %q, want unset", cfg.Docker.Socket)
	}
}

func TestLoadFile(t *testing.T) {
	dir := shortTempDir(t)
	write(t, dir, `
socket = "/tmp/hr.sock"

[policy]
min_headroom_gb = 6
per_worktree_cap_gb = 12.5
lease_timeout = "90s"

[budget]
host_baseline_gb = 10
`)
	cfg, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Socket != "/tmp/hr.sock" || cfg.Policy.MinHeadroomGB != 6 || cfg.Policy.PerWorktreeCapGB != 12.5 ||
		cfg.Policy.LeaseTimeout.Duration != 90*time.Second || cfg.Budget.HostBaselineGB != 10 {
		t.Errorf("unexpected config: %+v", cfg)
	}
	if cfg.Policy.DaemonTimeout.Duration != 500*time.Millisecond || cfg.Budget.MaxMacOSVMs != 2 {
		t.Error("keys absent from the file must keep their defaults")
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name, file, wantErr string
	}{
		{"typo in key", "[policy]\nmin_headroom = 6\n", "unknown keys: policy.min_headroom"},
		{"negative threshold", "[policy]\nmin_headroom_gb = -1\n", "min_headroom_gb must be >= 0"},
		{"bad duration", "[policy]\nlease_timeout = \"soon\"\n", "lease_timeout"},
		{"source timeout not below interval", "[daemon]\ninterval = \"2s\"\nsource_timeout = \"2s\"\n", "daemon.source_timeout must be > 0 and < daemon.interval"},
		{"trend window too short", "[daemon]\ninterval = \"1m\"\nsource_timeout = \"3s\"\ntrend_window = \"2m\"\n", "daemon.trend_window must be at least 3 x daemon.interval"},
		{"socket too long", "socket = \"/" + strings.Repeat("s", 110) + "\"\n", "socket path is"},
		{"negative docker overhead", "[budget]\ndocker_overhead_gb = -1\n", "budget.docker_overhead_gb must be >= 0"},
		{"negative lmstudio idle", "[budget]\nlmstudio_idle_gb = -0.5\n", "budget.lmstudio_idle_gb must be >= 0"},
		{"negative ollama idle", "[budget]\nollama_idle_gb = -0.5\n", "budget.ollama_idle_gb must be >= 0"},
		{"absurd baseline", "[budget]\nhost_baseline_gb = 1e10\n", "budget.host_baseline_gb must be <= 1024"},
		{"absurd docker overhead", "[budget]\ndocker_overhead_gb = 5000\n", "budget.docker_overhead_gb must be <= 1024"},
		{"negative podman overhead", "[budget]\npodman_overhead_gb = -1\n", "budget.podman_overhead_gb must be >= 0"},
		{"absurd podman overhead", "[budget]\npodman_overhead_gb = 5000\n", "budget.podman_overhead_gb must be <= 1024"},
		{"NaN podman overhead", "[budget]\npodman_overhead_gb = nan\n", "budget.podman_overhead_gb must be a number"},
		{"retention under a day", "[samples]\nretention = \"12h\"\n", "samples.retention must be at least 24h"},
		{"audit retention under a day", "[audit]\nretention = \"12h\"\n", "audit.retention must be at least 24h"},
		{"NaN baseline", "[budget]\nhost_baseline_gb = nan\n", "budget.host_baseline_gb must be a number"},
		{"NaN headroom", "[policy]\nmin_headroom_gb = nan\n", "policy.min_headroom_gb must be >= 0"},
		{"absurd headroom", "[policy]\nmin_headroom_gb = 1e10\n", "policy.min_headroom_gb must be >= 0 and <= 1024"},
		{"absurd worktree cap", "[policy]\nper_worktree_cap_gb = 5000\n", "policy.per_worktree_cap_gb must be >= 0 and <= 1024"},
		{"bad pressure guard", "[policy]\npressure_guard = \"red\"\n", "policy.pressure_guard must be off, warn or critical"},
		{"zero container cost", "[policy]\ndefault_container_gb = 0\n", "policy.default_container_gb must be > 0"},
		{"zero tart cost", "[policy]\ndefault_tart_gb = 0\n", "policy.default_tart_gb must be > 0"},
		{"negative idle grace", "[policy]\nidle_grace = \"-1m\"\n", "policy.idle_grace must be >= 0"},
		{"zero wait timeout", "[policy]\nwait_timeout = \"0s\"\n", "policy.wait_timeout must be > 0"},
		{"malformed toml", "socket = \n", "config:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := shortTempDir(t)
			write(t, dir, tt.file)
			_, err := LoadDir(dir)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestExpandHome(t *testing.T) {
	t.Setenv("HOME", "/h")
	if got := expandHome("~/x/d.sock"); got != "/h/x/d.sock" {
		t.Errorf("expandHome = %q", got)
	}
	if got := expandHome("/abs"); got != "/abs" {
		t.Errorf("expandHome = %q", got)
	}
}

// shortTempDir keeps socket paths under the macOS limit; t.TempDir() can exceed it.
func shortTempDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "hr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

func write(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestBudgetParams(t *testing.T) {
	d := Defaults("/x").Budget
	if d.DockerOverheadGB != 1.6 || d.PodmanOverheadGB != 1.0 || d.LMStudioIdleGB != 0.7 || d.OllamaIdleGB != 0.1 || d.HostBaselineGB != 0 {
		t.Fatalf("defaults = %+v, want docker 1.6, podman 1.0, lmstudio 0.7, ollama 0.1, baseline 0 (docs/baseline.md)", d)
	}
	p := Budget{HostBaselineGB: 10, DockerOverheadGB: 1.5, PodmanOverheadGB: 0.75, LMStudioIdleGB: 0.25, OllamaIdleGB: 0.5}.Params()
	if p.HostBaselineBytes != 10<<30 || p.DockerOverheadBytes != 3<<29 || p.PodmanOverheadBytes != 3<<28 || p.LMStudioIdleBytes != 1<<28 || p.OllamaIdleBytes != 1<<29 {
		t.Fatalf("params = %+v; GB means GiB, as macOS reports memory", p)
	}
}

// The budget reserves a Tart VM of unknown size as the shim charges an
// unknown tart run: [policy] default_tart_gb (#277).
func TestBudgetParamsCarryTheDefaultTartCost(t *testing.T) {
	c := Defaults("/x")
	c.Policy.DefaultTartGB = 6
	if p := c.BudgetParams(); p.DefaultTartBytes != 6<<30 || p.DockerOverheadBytes != c.Budget.Params().DockerOverheadBytes {
		t.Fatalf("params = %+v, want default tart 6 GiB and the [budget] values", p)
	}
}

func TestSamplesSettings(t *testing.T) {
	d := Defaults("/x")
	if !d.Samples.Enabled || d.Samples.Retention.Duration != 30*24*time.Hour || d.SamplesDir() != "/x/samples" {
		t.Fatalf("defaults = %+v dir %q, want enabled, 720h, /x/samples", d.Samples, d.SamplesDir())
	}
	dir := shortTempDir(t)
	write(t, dir, "[samples]\nenabled = false\nretention = \"336h\"\n")
	cfg, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Samples.Enabled || cfg.Samples.Retention.Duration != 14*24*time.Hour {
		t.Fatalf("loaded %+v", cfg.Samples)
	}
	// Retention does not matter while recording is off.
	write(t, dir, "[samples]\nenabled = false\nretention = \"0s\"\n")
	if _, err := LoadDir(dir); err != nil {
		t.Fatalf("disabled samples with short retention: %v", err)
	}
}

func TestAuditSettings(t *testing.T) {
	d := Defaults("/x")
	if !d.Audit.Enabled || d.Audit.Retention.Duration != 90*24*time.Hour || d.AuditDir() != "/x/audit" {
		t.Fatalf("defaults = %+v dir %q, want enabled, 2160h, /x/audit", d.Audit, d.AuditDir())
	}
	dir := shortTempDir(t)
	// Retention does not matter while recording is off.
	write(t, dir, "[audit]\nenabled = false\nretention = \"0s\"\n")
	cfg, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Audit.Enabled || cfg.Audit.Retention.Duration != 0 {
		t.Fatalf("loaded %+v", cfg.Audit)
	}
}

func TestPolicyConfig(t *testing.T) {
	d := Defaults("/x").Policy
	if d.PressureGuard != "critical" || !d.PressureGuardRising || d.DefaultContainerGB != 1 || d.DefaultTartGB != 4 ||
		d.IdleGrace.Duration != 2*time.Minute || d.MinHeadroomGB != 0 || d.PerWorktreeCapGB != 0 {
		t.Fatalf("defaults = %+v", d)
	}
	p := Config{Policy: Policy{MinHeadroomGB: 6, PerWorktreeCapGB: 12, PressureGuard: "warn", DefaultContainerGB: 0.5,
		DefaultTartGB: 8, IdleGrace: Duration{time.Minute}}, Budget: Budget{MaxMacOSVMs: 2}}.PolicyConfig()
	if p.MinHeadroomBytes != 6<<30 || p.PerWorktreeCapBytes != 12<<30 || p.PressureGuard != "warn" ||
		p.GuardRising || p.DefaultContainerBytes != 1<<29 || p.DefaultTartBytes != 8<<30 || p.IdleGrace != time.Minute || p.Now == nil ||
		p.MaxMacOSVMs != 2 {
		t.Fatalf("policy config = %+v", p)
	}
	dir := shortTempDir(t)
	write(t, dir, "[policy]\npressure_guard_rising = false\npressure_guard = \"off\"\n")
	cfg, err := LoadDir(dir)
	if err != nil || cfg.Policy.PressureGuardRising || cfg.Policy.PressureGuard != "off" {
		t.Fatalf("loaded %+v, %v", cfg.Policy, err)
	}
}

func TestPolicyConfigSnapshotAge(t *testing.T) {
	c := Defaults("/x")
	if got := c.PolicyConfig().MaxSnapshotAge; got != 30*time.Second {
		t.Fatalf("5s interval: max snapshot age %v, want the 30s floor", got)
	}
	// Three ticks, each up to an interval plus the source timeout.
	c.Daemon.Interval = Duration{time.Minute}
	if got := c.PolicyConfig().MaxSnapshotAge; got != 3*(time.Minute+3*time.Second) {
		t.Fatalf("1m interval: max snapshot age %v", got)
	}
}

// A relative shim_dir would put a path that depends on the agent's working
// directory first on its PATH.
func TestShimDirMustBeAbsolute(t *testing.T) {
	dir := shortTempDir(t)
	write(t, dir, "shim_dir = \"shims\"\n")
	if _, err := LoadDir(dir); err == nil || !strings.Contains(err.Error(), "shim_dir") {
		t.Fatalf("err = %v", err)
	}
}

// A relative config dir is taken from the working directory once, so the
// shim dir under it is absolute.
func TestRelativeConfigDirIsMadeAbsolute(t *testing.T) {
	root := shortTempDir(t)
	t.Chdir(root)
	cfg, err := Load(env(map[string]string{"HEADROOM_CONFIG_DIR": "cfg"}))
	if err != nil || !filepath.IsAbs(cfg.ShimDir) {
		t.Fatalf("shim dir %q, %v", cfg.ShimDir, err)
	}
}

func TestOllamaSection(t *testing.T) {
	dir := shortTempDir(t)
	write(t, dir, "[ollama]\npath = \"~/bin/ollama\"\nhost = \"127.0.0.1:5000\"\n")
	t.Setenv("HOME", "/Users/dev")
	cfg, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Ollama.Path != "/Users/dev/bin/ollama" || cfg.Ollama.Host != "127.0.0.1:5000" {
		t.Fatalf("ollama = %+v", cfg.Ollama)
	}
}
