// Package route gets a target reachable: an ssh tunnel through its hops, or the command line of
// a remote client, and, when that fails, finds out why in words the person can act on.
// It uses the system ssh so ~/.ssh/config, keys, the agent and ProxyJump work as they do in a
// terminal; one master connection per hop chain is shared by every later call.
package route

import (
	"bytes"
	"context"
	"fmt"
	"hash/fnv"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/marcosfons/dbmap/internal/config"
	"github.com/marcosfons/dbmap/internal/engine"
)

// Default ports per engine, used when the config gives none.
var defaultPort = map[string]int{"postgres": 5432, "sqlserver": 1433, "mysql": 3306}

// Prepare returns the address an engine opens for t, opening the tunnel when t has ssh hops.
func Prepare(ctx context.Context, t *config.Target) (engine.Addr, error) {
	if t.Conn.Path != "" {
		return engine.Addr{Path: t.Conn.Path}, nil
	}
	if t.Exec != "" {
		if len(t.SSH) == 0 {
			return engine.Addr{Exec: []string{"sh", "-c", "cd " + Quote(t.Dir) + " && " + t.Exec}}, nil
		}
		return engine.Addr{Exec: append(sshArgs(t.SSH), last(t.SSH), t.Exec)}, nil
	}
	host, port := t.Conn.Host, t.Conn.Port
	if port == 0 {
		port = defaultPort[t.Engine]
	}
	if len(t.SSH) == 0 {
		if host == "" {
			host = "localhost"
		}
		return engine.Addr{Host: host, Port: port}, nil
	}
	if host == "" {
		host = "localhost" // as seen from the last hop
	}
	lport, err := tunnel(ctx, t.SSH, host, port)
	if err != nil {
		return engine.Addr{}, err
	}
	return engine.Addr{Host: "127.0.0.1", Port: lport}, nil
}

func last(hops []string) string { return hops[len(hops)-1] }

// controlDir holds the ssh master sockets. A socket path must stay under 104 bytes, so it is a
// short private folder in /tmp rather than the cache (which may live anywhere).
func controlDir() string { return fmt.Sprintf("/tmp/dbmap-%d", os.Getuid()) }

// sshArgs are the options of every ssh call: shared master, no prompts, short connect timeout,
// earlier hops as ProxyJump.
func sshArgs(hops []string) []string {
	_ = os.MkdirAll(controlDir(), 0o700)
	args := []string{"ssh",
		"-o", "BatchMode=yes", "-o", "ConnectTimeout=5",
		"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3",
		"-o", "ControlMaster=auto", "-o", "ControlPersist=30m",
		"-o", "ControlPath=" + filepath.Join(controlDir(), "%C"),
	}
	if len(hops) > 1 {
		args = append(args, "-J", strings.Join(hops[:len(hops)-1], ","))
	}
	return args
}

// tunnel makes sure the master for hops is up and forwards a local port to host:port behind
// it. The port is derived from the destination, so later calls find the same forward; asking
// the master for a forward it already has succeeds without a new one.
func tunnel(ctx context.Context, hops []string, host string, port int) (int, error) {
	base := sshArgs(hops)
	dest := last(hops)
	if _, err := run(ctx, append(base, "-O", "check", dest)...); err != nil {
		if out, err := run(ctx, append(base, dest, "true")...); err != nil {
			return 0, sshFailure(hops, out, err)
		}
	}
	h := fnv.New32a()
	fmt.Fprintf(h, "%s|%s|%d", strings.Join(hops, ","), host, port)
	start := 42000 + int(h.Sum32()%9000)
	var lastOut string
	for p := start; p < start+5; p++ {
		fwd := fmt.Sprintf("127.0.0.1:%d:%s:%d", p, host, port)
		out, err := run(ctx, append(base, "-O", "forward", "-L", fwd, dest)...)
		if err == nil {
			return p, nil
		}
		lastOut = out
	}
	return 0, &Blocked{What: "the ssh tunnel through " + dest + " could not forward a local port", Why: strings.TrimSpace(lastOut), Fix: "close what holds ports " + strconv.Itoa(start) + "-" + strconv.Itoa(start+4), Code: "tunnel"}
}

// run executes argv and returns its combined output.
func run(ctx context.Context, argv ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

// Quote quotes s for a POSIX shell.
func Quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// Blocked is a route that is down. It is written for the person: what is down, why the database
// needs it, and what to run. The agent is told to stop instead of retrying.
type Blocked struct {
	Target string
	What   string
	Why    string
	Fix    string
	Run    string // a command that fixes it, which the alert offers to run; empty when none is safe
	Code   string // vpn, hop, ssh-auth, server, tunnel, host-key, dns, auth, nodb

	// Person is what the person did with the alert, when one was shown; Answered says they chose
	// (rather than letting it close by itself), so the agent must not ask them again.
	Person   string
	Answered bool
}

func (b *Blocked) Error() string {
	var s strings.Builder
	fmt.Fprintf(&s, "dbmap: CANNOT REACH %s - %s.\n", b.Target, b.What)
	if b.Why != "" {
		fmt.Fprintf(&s, "  why: %s\n", b.Why)
	}
	if b.Fix != "" {
		fmt.Fprintf(&s, "  fix (person): %s\n", b.Fix)
	}
	if b.Person != "" {
		fmt.Fprintf(&s, "  person: %s\n", b.Person)
	}
	if b.Answered {
		s.WriteString("  agent: the person has seen this and chose to stop; do not retry. Follow what they wrote, or carry on without this database.")
	} else {
		s.WriteString("  agent: stop here and ask the person to fix the connection; retrying will not help.")
	}
	return s.String()
}

// sshFailure turns ssh's stderr into a Blocked, or a plain error when it says nothing known.
func sshFailure(hops []string, out string, err error) error {
	o := strings.ToLower(out)
	dest := strings.Join(hops, " -> ")
	switch {
	case strings.Contains(o, "permission denied"):
		return &Blocked{What: "ssh refused the login to " + dest, Why: firstLine(out), Fix: "check the key for it (ssh-add -l; ssh " + last(hops) + " works in a terminal?)", Code: "ssh-auth"}
	case strings.Contains(o, "host key verification failed"), strings.Contains(o, "remote host identification has changed"):
		return &Blocked{What: "the host key of " + dest + " is unknown or changed", Why: firstLine(out), Fix: "ssh " + last(hops) + " once in a terminal to accept or review the key", Code: "host-key"}
	case strings.Contains(o, "could not resolve hostname"):
		return &Blocked{What: "a hop's name does not resolve", Why: firstLine(out), Fix: "check the VPN/DNS that serves it, or ~/.ssh/config", Code: "dns"}
	case strings.Contains(o, "timed out"), strings.Contains(o, "no route to host"), strings.Contains(o, "network is unreachable"):
		return &Blocked{What: "no answer from " + dest, Why: firstLine(out), Fix: "the host or the network to it (VPN) is down", Code: "hop"}
	case strings.Contains(o, "connection refused"):
		return &Blocked{What: "the ssh port of " + dest + " refused the connection", Why: firstLine(out), Fix: "the host is up but its sshd is not answering", Code: "hop"}
	}
	if strings.TrimSpace(out) == "" {
		return fmt.Errorf("ssh %s: %w", dest, err)
	}
	return fmt.Errorf("ssh %s: %s", dest, strings.TrimSpace(out))
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// Diagnose is called after a connection failed. It runs the target's preconditions and probes
// the path hop by hop, and returns a Blocked when the route (not the query) is the problem.
func Diagnose(ctx context.Context, t *config.Target, cause error) *Blocked {
	if b := checkNeeds(ctx, t); b != nil {
		return finish(b, t)
	}
	if len(t.SSH) > 0 {
		host, port := sshEndpoint(ctx, t.SSH[0])
		if err := dial(host, port); err != nil {
			return finish(&Blocked{What: "the first hop " + t.SSH[0] + " (" + net.JoinHostPort(host, strconv.Itoa(port)) + ") does not answer", Why: err.Error(), Fix: "is the host up, and the VPN to it connected?", Code: "hop"}, t)
		}
		if out, err := run(ctx, append(sshArgs(t.SSH), last(t.SSH), "true")...); err != nil {
			if b, ok := sshFailure(t.SSH, out, err).(*Blocked); ok {
				return finish(b, t)
			}
		}
		if msg := cause.Error(); strings.Contains(msg, "open failed") || strings.Contains(msg, "unexpected EOF") || strings.Contains(msg, "connection reset") {
			return finish(&Blocked{What: "the tunnel is up but nothing answers at the database address behind " + last(t.SSH), Why: firstLine(msg), Fix: "the database server is down or not listening on that host/port", Code: "server"}, t)
		}
		return nil
	}
	if t.Exec == "" && t.Conn.Path == "" {
		host, port := t.Conn.Host, t.Conn.Port
		if host == "" {
			host = "localhost"
		}
		if port == 0 {
			port = defaultPort[t.Engine]
		}
		if err := dial(host, port); err != nil {
			return finish(&Blocked{What: "nothing answers at " + net.JoinHostPort(host, strconv.Itoa(port)), Why: err.Error(), Fix: "the database server is down, or the network/VPN to it is", Code: "server"}, t)
		}
	}
	return nil
}

// Preconditions runs the target's needs (VPN and other checks) and returns the first that is
// down: the root cause to report when a hop does not answer.
func Preconditions(ctx context.Context, t *config.Target) *Blocked {
	if b := checkNeeds(ctx, t); b != nil {
		return finish(b, t)
	}
	return nil
}

func finish(b *Blocked, t *config.Target) *Blocked {
	b.Target = t.ID()
	return b
}

func dial(host string, port int) error {
	c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 3*time.Second)
	if err != nil {
		return err
	}
	return c.Close()
}

// sshEndpoint asks ssh where a host alias really goes (ssh -G reads the config, no network).
func sshEndpoint(ctx context.Context, alias string) (string, int) {
	host, port := alias, 22
	out, err := run(ctx, "ssh", "-G", alias)
	if err != nil {
		return host, port
	}
	for _, l := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(l, " ")
		switch k {
		case "hostname":
			host = v
		case "port":
			if n, err := strconv.Atoi(v); err == nil {
				port = n
			}
		}
	}
	return host, port
}
