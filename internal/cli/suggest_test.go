package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cybagard/cyba-headroom/internal/config"
	"github.com/cybagard/cyba-headroom/internal/protocol"
	"github.com/cybagard/cyba-headroom/internal/samples"
)

// writeSamples writes hours of working samples (5 s apart, 6 GiB in use
// outside every component) for each of the given days before now, each
// changed by edit if given.
func writeSamples(t *testing.T, dir string, daysAgo []int, hours float64, edit ...func(*samples.Sample)) {
	t.Helper()
	sdir := filepath.Join(dir, "samples")
	_ = os.MkdirAll(sdir, 0o700)
	for _, d := range daysAgo {
		start := time.Now().Add(-time.Duration(d) * 24 * time.Hour).Truncate(time.Hour)
		var b strings.Builder
		for i := 0; i < int(hours*720); i++ {
			un := int64(6 << 30)
			hr := int64(50 << 30)
			s := samples.Sample{V: samples.Version, T: start.Add(time.Duration(i) * 5 * time.Second),
				Host:      &samples.Host{TotalBytes: 64 << 30, Pressure: "normal", FreePercent: 70},
				Budget:    &protocol.Budget{TotalBytes: 64 << 30, UnaccountedBytes: &un, HeadroomBytes: &hr},
				Worktrees: []samples.Worktree{{ID: "w", Path: "/Users/dev/w/a", Agents: []string{"working"}}}}
			for _, f := range edit {
				f(&s)
			}
			line, _ := json.Marshal(s)
			b.Write(line)
			b.WriteByte('\n')
		}
		name := start.Format("2006-01-02") + ".jsonl"
		f, err := os.OpenFile(filepath.Join(sdir, name), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(b.String())
		_ = f.Close()
	}
}

func suggestEnv(t *testing.T) (string, map[string]string) {
	t.Helper()
	// Short: the config's default socket path must fit macOS's sun_path.
	dir, err := os.MkdirTemp("/tmp", "hr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir, map[string]string{"HEADROOM_CONFIG_DIR": dir}
}

func TestSuggestWithTooLittleData(t *testing.T) {
	dir, env := suggestEnv(t)
	writeSamples(t, dir, []int{1}, 2)
	code, out, stderr := run(t, env, "headroom", "suggest")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for _, want := range []string{"DAY", "1440 samples", "# host_baseline_gb: not enough data", "[budget]", "[policy]"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// Samples of schema v1 are skipped, and suggest says how many; with no
// others, it says so instead of asking whether the daemon records (#229).
func TestSuggestCountsV1Samples(t *testing.T) {
	dir, env := suggestEnv(t)
	writeSamples(t, dir, []int{2}, 1, func(s *samples.Sample) { s.V = 1 })
	_, out, _ := run(t, env, "headroom", "suggest")
	if !strings.Contains(out, "only v1 samples") || strings.Contains(out, "Is the daemon recording") {
		t.Fatalf("v1 only, out:\n%s", out)
	}
	writeSamples(t, dir, []int{1}, 2)
	_, out, _ = run(t, env, "headroom", "suggest")
	if !strings.Contains(out, "read 1440 samples") || !strings.Contains(out, "720 v1 samples skipped") {
		t.Fatalf("v1 and v2, out:\n%s", out)
	}
}

func TestSuggestAndWrite(t *testing.T) {
	dir, env := suggestEnv(t)
	writeSamples(t, dir, []int{3, 2, 1}, 2)
	orig := "# mine\n[budget]\nhost_baseline_gb = 2 # old guess\n"
	_ = os.WriteFile(filepath.Join(dir, "config.toml"), []byte(orig), 0o600)

	code, out, stderr := run(t, env, "headroom", "suggest")
	if code != 0 || !strings.Contains(out, "\nhost_baseline_gb = 6 ") {
		t.Fatalf("exit %d, stderr %s, out:\n%s", code, stderr, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "config.toml")); string(b) != orig {
		t.Fatal("suggest without --write changed the config")
	}

	code, out, stderr = run(t, env, "headroom", "suggest", "--write")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "config.toml"))
	if !strings.Contains(string(b), "host_baseline_gb = 6 # old guess") || !strings.HasPrefix(string(b), "# mine\n") {
		t.Fatalf("config:\n%s", b)
	}
	baks, _ := filepath.Glob(filepath.Join(dir, "config.toml.bak-*"))
	if len(baks) != 1 {
		t.Fatalf("backups = %v", baks)
	}
	if bak, _ := os.ReadFile(baks[0]); string(bak) != orig {
		t.Fatalf("backup = %q", bak)
	}
	cfg, err := config.LoadDir(dir)
	if err != nil || cfg.Budget.HostBaselineGB != 6 {
		t.Fatalf("config after write: %+v, %v", cfg.Budget, err)
	}
	if !strings.Contains(out, "headroom install") {
		t.Errorf("no restart hint:\n%s", out)
	}
}

func TestSuggestSinceLeavesOutOlderDays(t *testing.T) {
	dir, env := suggestEnv(t)
	writeSamples(t, dir, []int{10, 9, 8}, 2)
	_, out, _ := run(t, env, "headroom", "suggest", "--since", "5d")
	if !strings.Contains(out, "no samples") {
		t.Fatalf("out:\n%s", out)
	}
	_, out, _ = run(t, env, "headroom", "suggest", "--since", "336h")
	if !strings.Contains(out, "host_baseline_gb = 6") {
		t.Fatalf("out:\n%s", out)
	}
}

func TestSuggestArgs(t *testing.T) {
	_, env := suggestEnv(t)
	for _, args := range [][]string{{"--since"}, {"--since", "soon"}, {"--since", "-1d"}, {"--since", "200000d"}, {"--bogus"}} {
		code, _, stderr := run(t, env, append([]string{"headroom", "suggest"}, args...)...)
		if code != 2 {
			t.Errorf("%v: exit %d, %s", args, code, stderr)
		}
	}
}

func TestSecondWriteKeepsTheOriginalBackup(t *testing.T) {
	dir, env := suggestEnv(t)
	writeSamples(t, dir, []int{3, 2, 1}, 2)
	orig := "# hand-written\n"
	_ = os.WriteFile(filepath.Join(dir, "config.toml"), []byte(orig), 0o600)
	for i := 0; i < 2; i++ {
		if code, _, stderr := run(t, env, "headroom", "suggest", "--write"); code != 0 {
			t.Fatalf("run %d: %s", i, stderr)
		}
	}
	baks, _ := filepath.Glob(filepath.Join(dir, "config.toml.bak-*"))
	found := false
	for _, b := range baks {
		if data, _ := os.ReadFile(b); string(data) == orig {
			found = true
		}
	}
	if !found {
		t.Fatalf("the hand-written config is lost; backups %v", baks)
	}
}

// A value above the config's limit is not written; the others are.
func TestWriteLeavesOutAValueAboveTheLimit(t *testing.T) {
	dir, env := suggestEnv(t)
	writeSamples(t, dir, []int{3, 2, 1}, 2, func(s *samples.Sample) {
		if s.T.Minute()%10 == 0 { // at warn, so that it vetoes no value (#338)
			absurd := uint64(1 << 62)
			s.Host.Pressure = "warn"
			s.Ollama = &samples.Ollama{FootprintBytes: &absurd}
		}
	})
	code, out, stderr := run(t, env, "headroom", "suggest", "--write")
	if code != 0 || !strings.Contains(out, "# ollama_idle_gb: not usable") {
		t.Fatalf("exit %d, stderr %s, out:\n%s", code, stderr, out)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "config.toml"))
	if !strings.Contains(string(b), "host_baseline_gb = 6") || strings.Contains(string(b), "ollama_idle_gb") {
		t.Fatalf("config:\n%s", b)
	}
}

// Containers that report 0 bytes never write a cap of 0, which would turn
// off the cap the user set (#273).
func TestWriteKeepsTheCapOverZeroByteContainers(t *testing.T) {
	dir, env := suggestEnv(t)
	writeSamples(t, dir, []int{6, 5, 4, 3, 2, 1}, 2, func(s *samples.Sample) {
		s.Engines = []samples.Engine{{Kind: protocol.EngineDockerDesktop, Running: true,
			Containers: []samples.Container{{Name: "db", Mounts: []string{"/Users/dev/w/a/data"}}}}}
	})
	_ = os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[policy]\nper_worktree_cap_gb = 8\n"), 0o600)
	code, out, stderr := run(t, env, "headroom", "suggest", "--write")
	if code != 0 {
		t.Fatalf("exit %d, stderr %s, out:\n%s", code, stderr, out)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "config.toml"))
	if !strings.Contains(string(b), "host_baseline_gb = 6") || !strings.Contains(string(b), "per_worktree_cap_gb = 8") {
		t.Fatalf("config:\n%s", b)
	}
}

// A [policy] value above the config's limit is not written either.
func TestWriteLeavesOutAPolicyValueAboveTheLimit(t *testing.T) {
	dir, env := suggestEnv(t)
	writeSamples(t, dir, []int{5, 4, 3, 2, 1}, 2, func(s *samples.Sample) {
		s.Host.TotalBytes = 1 << 52 // an absurd host: headroom at the warn onsets too
		if s.T.Minute()%10 == 0 {
			s.Host.Pressure = "warn"
		}
		s.Engines = []samples.Engine{{Kind: protocol.EngineDockerDesktop, Running: true,
			Containers: []samples.Container{{Name: "db", MemoryBytes: 1 << 40, Mounts: []string{"/Users/dev/w/a/data"}}}}}
	})
	code, out, stderr := run(t, env, "headroom", "suggest", "--write")
	if code != 0 || !strings.Contains(out, "# min_headroom_gb: not usable") || !strings.Contains(out, "# per_worktree_cap_gb: not usable") {
		t.Fatalf("exit %d, stderr %s, out:\n%s", code, stderr, out)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "config.toml"))
	if !strings.Contains(string(b), "host_baseline_gb = 6") || strings.Contains(string(b), "min_headroom_gb") || strings.Contains(string(b), "per_worktree_cap_gb") {
		t.Fatalf("config:\n%s", b)
	}
}

// A value that would deny too many starts at normal pressure prints commented
// out, and --write leaves it out and keeps the user's own (#338). The start
// costs the config's default_container_gb.
func TestWriteLeavesOutAVetoedValue(t *testing.T) {
	dir, env := suggestEnv(t)
	writeSamples(t, dir, []int{3, 2, 1}, 2, func(s *samples.Sample) {
		if s.T.Minute()%10 == 0 {
			s.Host.Pressure = "warn"
		}
	})
	// Headroom is 64 − 6 = 58 GB throughout: the baseline leaves room for a
	// start of 8 GB, and a floor of 59 GB never does.
	orig := "[policy]\nmin_headroom_gb = 2\ndefault_container_gb = 8\n"
	_ = os.WriteFile(filepath.Join(dir, "config.toml"), []byte(orig), 0o600)
	code, out, stderr := run(t, env, "headroom", "suggest", "--write")
	if code != 0 || !strings.Contains(out, "\n# min_headroom_gb: not usable: 59 GB would deny a 8 GB start in 100.0% of the working time at normal pressure\n") {
		t.Fatalf("exit %d, stderr %s, out:\n%s", code, stderr, out)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "config.toml"))
	if !strings.Contains(string(b), "host_baseline_gb = 6") || !strings.Contains(string(b), "min_headroom_gb = 2\n") {
		t.Fatalf("config:\n%s", b)
	}
}
