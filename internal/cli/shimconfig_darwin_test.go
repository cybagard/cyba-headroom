//go:build darwin

package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A real process, called through a link in <X>/headroom/shims, asks that
// install's daemon under any environment, and runs with one warning when it
// is down (#395). Only macOS keeps the link's path in os.Executable.
func TestShimLinkFindsItsInstallsDaemon(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "hr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	install, bin := filepath.Join(dir, "cfg", "headroom"), filepath.Join(dir, "bin")
	shims := filepath.Join(install, "shims")
	for _, d := range []string{shims, bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(shims, "docker")
	if err := os.Symlink(self, link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho ran\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	touch(t, filepath.Join(install, "config.toml"))
	envs := map[string][]string{
		"XDG_CONFIG_HOME elsewhere": {"XDG_CONFIG_HOME=" + dir + "/none", "HOME=" + dir},
		"HOME elsewhere":            {"HOME=" + dir + "/none"},
		"neither set":               nil,
	}
	call := func(env []string) (stdout, stderr string, err error) {
		var out, errb strings.Builder
		cmd := exec.Command(link, "run", "-m", "64m", "alpine")
		cmd.Env = append([]string{"PATH=" + shims + ":" + bin, "DOCKER_HOST=unix://" + dir + "/docker.sock"}, env...)
		cmd.Stdout, cmd.Stderr = &out, &errb
		err = cmd.Run()
		return out.String(), errb.String(), err
	}
	for name, env := range envs {
		out, stderr, err := call(env)
		if err != nil || out != "ran\n" || strings.Count(stderr, "\n") != 1 || !strings.HasPrefix(stderr, "headroom: not gated (daemon not running)") {
			t.Errorf("%s, daemon down: %v, stdout %q, stderr %q", name, err, out, stderr)
		}
	}
	// This daemon denies, so a call that ran did not reach it.
	serveOnce(t, filepath.Join(install, "d.sock"), `{"v":1,"ok":true,"decision":{"allow":false,"message":"headroom: denied here"}}`, 0)
	for name, env := range envs {
		out, stderr, err := call(env)
		if err == nil || out != "" || !strings.Contains(stderr, "headroom: denied here") {
			t.Errorf("%s: %v, stdout %q, stderr %q", name, err, out, stderr)
		}
	}
}
