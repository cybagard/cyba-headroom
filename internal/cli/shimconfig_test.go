package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cybagard/cyba-headroom/internal/config"
	"github.com/cybagard/cyba-headroom/internal/lease"
	"github.com/cybagard/cyba-headroom/internal/protocol"
)

// touch makes an empty file at path, and its directory.
func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A shim in an install's own shims dir asks that install's daemon, wherever
// the call's environment points (#395).
func TestShimFindsItsInstallsConfig(t *testing.T) {
	for name, c := range map[string]struct {
		self string   // the shim's own path, under the rig's dir
		file string   // the file that exists, under the rig's dir
		env  []string // $D is the rig's dir
		want string   // the config dir asked, under the rig's dir
	}{
		"XDG_CONFIG_HOME elsewhere":   {"cfg/headroom/shims/docker", "cfg/headroom/d.sock", []string{"XDG_CONFIG_HOME=$D/none", "HOME=$D/home"}, "cfg/headroom"},
		"HOME elsewhere":              {"home/.config/headroom/shims/docker", "home/.config/headroom/d.sock", []string{"HOME=$D/none"}, "home/.config/headroom"},
		"neither set":                 {"home/.config/headroom/shims/docker", "home/.config/headroom/d.sock", nil, "home/.config/headroom"},
		"only config.toml":            {"cfg/headroom/shims/docker", "cfg/headroom/config.toml", []string{"XDG_CONFIG_HOME=$D/none"}, "cfg/headroom"},
		"a path not cleaned":          {"cfg/headroom/..//headroom/shims/docker", "cfg/headroom/d.sock", []string{"XDG_CONFIG_HOME=$D/none"}, "cfg/headroom"},
		"an install in XDG's dir":     {"cfg/headroom/shims/docker", "cfg/headroom/d.sock", []string{"XDG_CONFIG_HOME=$D/cfg", "HOME=$D/home"}, "cfg/headroom"},
		"HEADROOM_CONFIG_DIR wins":    {"cfg/headroom/shims/docker", "cfg/headroom/d.sock", []string{"HEADROOM_CONFIG_DIR=$D/set", "XDG_CONFIG_HOME=$D/none"}, "set"},
		"HEADROOM_CONFIG_DIR empty":   {"cfg/headroom/shims/docker", "cfg/headroom/d.sock", []string{"HEADROOM_CONFIG_DIR=", "XDG_CONFIG_HOME=$D/none"}, "cfg/headroom"},
		"custom shim_dir":             {"tools/docker", "d.sock", []string{"XDG_CONFIG_HOME=$D/xdg"}, "xdg/headroom"},
		"custom shim_dir, other name": {"tools/shims/docker", "tools/d.sock", []string{"XDG_CONFIG_HOME=$D/xdg"}, "xdg/headroom"},
		"custom dir, headroom/shims":  {"tools/headroom/shims/docker", "", []string{"XDG_CONFIG_HOME=$D/xdg"}, "xdg/headroom"},
		"the binary itself":           {"cfg/headroom/headroom", "cfg/headroom/d.sock", []string{"HOME=$D/home"}, "home/.config/headroom"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newShimRig(t)
			r.ask = allow
			in := func(key string) string {
				if key == "D" {
					return r.dir
				}
				return ""
			}
			r.env = []string{"PATH=" + r.dir}
			for _, kv := range c.env {
				r.env = append(r.env, os.Expand(kv, in))
			}
			if c.file != "" {
				touch(t, filepath.Join(r.dir, c.file))
			}
			self := r.dir + "/" + c.self // not cleaned, as os.Executable gives it
			touch(t, filepath.Clean(self))
			r.executable = func() (string, error) { return self, nil }
			code, stderr := r.run("docker", "run", "-m", "64m", "alpine")
			if want := filepath.Join(r.dir, c.want); code != 0 || stderr != "" || len(r.asked) != 1 || r.askedDir != want {
				t.Fatalf("exit %d, stderr %q, asked %d in %q, want %q", code, stderr, len(r.asked), r.askedDir, want)
			}
		})
	}
}

// homeRig is a rig whose account home, $dir/home, holds body at file, and
// whose HOME is as env says ($D is the rig's dir).
func homeRig(t *testing.T, file, body string, env ...string) *shimRig {
	t.Helper()
	r := newShimRig(t)
	home := filepath.Join(r.dir, "home")
	was := accountHome
	accountHome = func() string { return home }
	t.Cleanup(func() { accountHome = was })
	path := filepath.Join(home, file)
	touch(t, path)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, kv := range env {
		r.env = append(r.env, os.Expand(kv, func(string) string { return r.dir }))
	}
	return r
}

// tart finds its VMs in the account's home, whatever HOME says: a Linux VM
// is not counted as macOS, and starts with both macOS slots taken (#395).
func TestShimGateFindsTartVMsInTheAccountsHome(t *testing.T) {
	for name, env := range map[string][]string{
		"own HOME": {"HOME=$D/home"}, "HOME elsewhere": {"HOME=$D/none"}, "HOME empty": {"HOME="}, "HOME unset": nil,
	} {
		t.Run(name, func(t *testing.T) {
			r := homeRig(t, ".tart/vms/lin/config.json", `{"os":"linux","memorySize":8589934592}`, append(env, "HEADROOM_WORKTREE=w")...)
			check := gateCheckOn(lease.New(time.Minute, time.Now, discardLog()), config.Defaults("/x").PolicyConfig(), nil, "")
			room := int64(64 << 30)
			snap := &protocol.Snapshot{Budget: &protocol.Budget{HeadroomBytes: &room},
				Tart: &protocol.Tart{Installed: true, MacOSRunning: 2, VMs: []protocol.TartVM{{Name: "a-mac", OS: "darwin"}, {Name: "b-mac", OS: "darwin"}}}}
			r.ask = func(q protocol.CheckRequest) (*protocol.Decision, error) {
				d := check(&q, snap)
				return &d, nil
			}
			code, stderr := r.run("tart", "run", "lin")
			if code != 0 || len(r.asked) != 1 || r.asked[0].MacOS || r.asked[0].VMUnknown || r.asked[0].CostBytes != 8<<30 {
				t.Fatalf("exit %d, asked %+v, stderr %q", code, r.asked, stderr)
			}
		})
	}
}

// docker and podman find their own config in the account's home when HOME is
// empty or unset, and in HOME otherwise: a call to a remote engine is not
// gated by this Mac's daemon (#395).
func TestShimGateFindsRemoteEnginesInTheAccountsHome(t *testing.T) {
	const podmanFile = ".config/containers/podman-connections.json"
	sum := sha256.Sum256([]byte("far"))
	contextFile := filepath.Join(".docker/contexts/meta", hex.EncodeToString(sum[:]), "meta.json")
	for name, c := range map[string]struct {
		cli   string
		env   []string
		gated bool
	}{
		"docker, own HOME":       {"docker", []string{"HOME=$D/home"}, false},
		"docker, HOME elsewhere": {"docker", []string{"HOME=$D/none"}, true},
		"docker, HOME empty":     {"docker", []string{"HOME="}, false},
		"docker, HOME unset":     {"docker", nil, false},
		"podman, own HOME":       {"podman", []string{"HOME=$D/home"}, false},
		"podman, HOME elsewhere": {"podman", []string{"HOME=$D/none"}, true},
		"podman, HOME empty":     {"podman", []string{"HOME="}, false},
		"podman, HOME unset":     {"podman", nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			file, body := podmanFile, podmanConnections("remote-a")
			if c.cli == "docker" {
				file, body = contextFile, `{"Name":"far","Endpoints":{"docker":{"Host":"tcp://203.0.113.9:2376"}}}`
			}
			r := homeRig(t, file, body, c.env...)
			if c.cli == "docker" {
				if err := os.WriteFile(filepath.Join(r.dir, "home/.docker/config.json"), []byte(`{"currentContext":"far"}`), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			r.ask = allow
			code, stderr := r.run(c.cli, "run", "alpine")
			if code != 0 || r.execed == "" || (len(r.asked) == 1) != c.gated {
				t.Fatalf("exit %d, asked %+v, want gated %v, stderr %q", code, r.asked, c.gated, stderr)
			}
		})
	}
}

// The account's home comes from the account database, not from HOME.
func TestAccountHomeIgnoresHOME(t *testing.T) {
	want := accountHomeDir()
	if want == "" {
		t.Skip("this user is not in the account database")
	}
	t.Setenv("HOME", "/none")
	if got := accountHomeDir(); got != want || !filepath.IsAbs(got) || got == "/none" {
		t.Fatalf("%q, want %q", got, want)
	}
}
