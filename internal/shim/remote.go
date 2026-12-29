package shim

import (
	"context"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/cybagard/cyba-headroom/internal/binpath"
)

// Remote reports whether a container call goes to an engine on another
// machine, whose memory is not this Mac's: a tcp:// or ssh:// endpoint on
// a host other than this one. The endpoint is the one the CLI talks to, its
// contexts, connections and variables already resolved by the caller; ""
// is not remote. Podman machine's ssh://…@127.0.0.1 counts as local, and so
// does any host thisMac finds here. The host is the one the client dials
// (see dialed), by client, "docker" or "podman": on ssh://, the one the
// ssh config names (see sshDialed), for docker that of the ssh on the
// call's PATH, for podman the account's ~/.ssh/config. podman 6.1.3
// dials that one or the URL's own host, as its connections file goes
// (measured), so it is remote only when both are.
func Remote(client, endpoint string, getenv func(string) string) bool {
	return RemoteVia(nil, client, endpoint, getenv)
}

// RemoteVia is Remote with ssh as the function that runs "ssh -G", called
// as SSHConfig is; nil means the package's own.
func RemoteVia(ssh func(ctx context.Context, path string, args ...string) ([]byte, error), client, endpoint string, getenv func(string) string) bool {
	if ssh == nil {
		ssh = sshConfig
	}
	if !strings.Contains(endpoint, "://") && strings.Contains(endpoint, ":") {
		endpoint = "tcp://" + endpoint // docker reads a bare host:port as TCP
	}
	host, tcp, ok := dialed(endpoint)
	if !ok {
		return false
	}
	if !tcp {
		raw := host
		var proxied bool
		if host, proxied, ok = sshDialed(ssh, endpoint, getenv); !ok {
			return false // gated, rather than a local call skipped as remote
		}
		if client == "podman" {
			return !thisMac(raw) && !thisMac(host)
		}
		if proxied {
			return true
		}
	}
	return !thisMac(host)
}

// sshConfig is SSHConfig; a test replaces it.
var sshConfig = SSHConfig

// SSHConfig runs "ssh args…" with the ssh at path, "" when there is none,
// and returns what it prints. A child that inherits stdout is not waited
// for past WaitDelay (#277).
func SSHConfig(ctx context.Context, path string, args ...string) ([]byte, error) {
	if path == "" {
		return nil, exec.ErrNotFound
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.WaitDelay = 50 * time.Millisecond
	return cmd.Output()
}

// sshDialed is the hostname "ssh -G" gives for an ssh:// endpoint's host,
// asked of the ssh first on the call's PATH with the user and port the
// docker CLI hands it (see dialed), and whether a ProxyJump or ProxyCommand
// reaches it. Both clients read this config: docker's ssh binary, proxies
// included, and podman's Go client, which may read the account's
// ~/.ssh/config for Hostname, Port and User but ignores proxies
// (sshClient in podman 6.1.3's pkg/bindings/connection.go). ok is false
// when ssh -G fails, does not answer within resolveTimeout, or names no
// hostname.
func sshDialed(ssh func(ctx context.Context, path string, args ...string) ([]byte, error), endpoint string, getenv func(string) string) (host string, proxied, ok bool) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", false, false
	}
	args := []string{"-G"}
	if user := u.User.Username(); user != "" {
		args = append(args, "-l", user)
	}
	if port := u.Port(); port != "" {
		args = append(args, "-p", port)
	}
	ctx, cancel := context.WithTimeout(context.Background(), resolveTimeout)
	defer cancel()
	out, err := ssh(ctx, binpath.Search("ssh", getenv, nil, nil), append(args, "--", u.Hostname())...)
	if err != nil {
		return "", false, false
	}
	for _, line := range strings.Split(string(out), "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch key {
		case "hostname":
			host = value
		case "proxyjump", "proxycommand":
			proxied = proxied || value != "none"
		}
	}
	return host, proxied, host != ""
}

// dialed is the host the client dials for endpoint, read per scheme as the
// docker CLI reads it. A tcp:// host is split from its port as ParseTCPAddr
// in docker/cli v29.0.0's opts/hosts.go splits it, with port 2375 when it
// names none, so an unbracketed ::1 is the host ::1 and ::1:2375 the host
// ::1:2375; an empty one is localhost. An ssh:// host is url.Hostname, which
// the CLI hands to ssh as "ssh -p PORT -- HOST" (getConnectionHelper in
// cli/connhelper/connhelper.go, and Spec in its ssh package): ssh://u@::1:22
// is ::1 on port 22. ok is false for any other scheme, or a host the CLI
// cannot read.
func dialed(endpoint string) (host string, tcp, ok bool) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", false, false
	}
	switch u.Scheme {
	case "tcp":
		host, _, err := net.SplitHostPort(u.Host)
		if err != nil {
			host, _, err = net.SplitHostPort(net.JoinHostPort(u.Host, "2375"))
		}
		if err != nil {
			return "", false, false
		}
		if host == "" {
			host = "localhost"
		}
		return host, true, true
	case "ssh":
		return u.Hostname(), false, u.Hostname() != ""
	}
	return "", false, false
}

// lookupIP resolves a host name; a test replaces it.
var lookupIP = net.DefaultResolver.LookupIPAddr

// resolveTimeout bounds how long a call waits for lookupIP, and for ssh -G
// (see sshDialed).
const resolveTimeout = 200 * time.Millisecond

// ownAddress reports whether ip is one of this machine's interface addresses.
func ownAddress(ip net.IP) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// ownIP reports whether ip is this machine's.
func ownIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsUnspecified() || ownAddress(ip)
}

// thisMac reports whether host, as the client dials it (see dialed and
// sshDialed), is this machine. The rule, on either scheme:
//
//  1. An address is this Mac's when it is a loopback, unspecified or own
//     address (see ownIP).
//  2. A number (see numeric) goes to the system resolver, which reads it as
//     getaddrinfo and ssh do.
//  3. localhost, host.docker.internal and this Mac's hostname are this
//     Mac's, with or without a trailing dot or .local.
//  4. Any other name goes to the resolver, as the docker CLI dials it on
//     tcp: with a net.Dialer (ConfigureTransport in docker/go-connections
//     v0.6.0's sockets/sockets.go), so Go's resolver, which on macOS is
//     getaddrinfo even without cgo. On ssh, ssh resolves it with
//     getaddrinfo, and podman with Go's resolver.
//
// A host the resolver does not answer within resolveTimeout is this Mac's.
func thisMac(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return ownIP(ip)
	}
	if numeric(host) {
		return resolvesHere(host)
	}
	name := strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(host), "."), ".local")
	if name == "localhost" || name == "host.docker.internal" {
		return true
	}
	if me, err := os.Hostname(); err == nil && name == strings.TrimSuffix(strings.ToLower(me), ".local") {
		return true
	}
	return resolvesHere(host)
}

// resolvesHere reports whether host resolves to this machine, or does not
// resolve within resolveTimeout.
func resolvesHere(host string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), resolveTimeout)
	defer cancel()
	addrs, err := lookupIP(ctx, host)
	if err != nil {
		return true // gated, rather than a local call skipped as remote
	}
	for _, a := range addrs {
		if ownIP(a.IP) {
			return true
		}
	}
	return false
}

// numeric reports whether host is an address rather than a name: an IPv6
// address, which has a colon, or what inet_aton may read, digits, dots and
// hex, starting with a digit and not ending with a dot (0127.0.0.1,
// 6425673729, 127.0x.1). On macOS the resolver parses these itself, with
// getaddrinfo, without DNS.
func numeric(host string) bool {
	if strings.Contains(host, ":") {
		return true
	}
	if host == "" || host[0] < '0' || host[0] > '9' || strings.HasSuffix(host, ".") {
		return false
	}
	return strings.Trim(strings.ToLower(host), "0123456789abcdefx.") == ""
}
