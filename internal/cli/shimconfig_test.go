package cli

import (
	"os"
	"path/filepath"
	"testing"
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
