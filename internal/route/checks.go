package route

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/marcosfons/dbmap/internal/config"
)

// checkNeeds runs the target's preconditions in order and returns the first one that fails.
// With cached, a need that passed within the last minute is skipped (and fromCache is set).
func checkNeeds(ctx context.Context, t *config.Target, cached bool) (b *Blocked, fromCache bool) {
	for _, n := range t.Needs {
		mark := filepath.Join(config.StateDir(), "needs", safe(t.Project+"-"+n))
		if cached {
			if st, err := os.Stat(mark); err == nil && time.Since(st.ModTime()) < time.Minute {
				fromCache = true
				continue
			}
		}
		var b *Blocked
		if n == "netbird" || strings.HasPrefix(n, "netbird:") {
			_, profile, _ := strings.Cut(n, ":")
			b = netbird(ctx, profile)
		} else {
			b = custom(ctx, n, t.Checks[n])
		}
		if b != nil {
			_ = os.Remove(mark)
			return b, fromCache
		}
		_ = config.WriteAtomic(mark, nil)
	}
	return nil, fromCache
}

func safe(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' {
			return '_'
		}
		return r
	}, s)
}

// Needs runs every precondition of t and reports each one, for `dbmap ping`.
func Needs(ctx context.Context, t *config.Target) []string {
	var out []string
	for _, n := range t.Needs {
		one := *t
		one.Needs = []string{n}
		if b, _ := checkNeeds(ctx, &one, false); b != nil {
			out = append(out, n+": DOWN - "+b.What+" (fix: "+b.Fix+")")
		} else {
			out = append(out, n+": ok")
		}
	}
	return out
}

// netbird reads `netbird status`: the daemon connected to its management server, on the profile
// the target needs, with a session that has not expired.
func netbird(ctx context.Context, profile string) *Blocked {
	why := "the database's route goes through an address only reachable over NetBird"
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "netbird", "status").CombinedOutput()
	s := string(out)
	if err != nil && !strings.Contains(s, "Management:") {
		if _, lookErr := exec.LookPath("netbird"); lookErr != nil {
			return &Blocked{What: "NetBird is not installed", Why: why, Fix: "install NetBird", Code: "vpn"}
		}
		return &Blocked{What: "NetBird is down", Why: why, Fix: "netbird up", Run: "netbird up", Code: "vpn"}
	}
	field := func(name string) string {
		if m := regexp.MustCompile(`(?m)^` + name + `:\s*(.*)$`).FindStringSubmatch(s); m != nil {
			return strings.TrimSpace(m[1])
		}
		return ""
	}
	if profile != "" {
		if p := field("Profile"); p != "" && p != profile {
			return &Blocked{What: "NetBird is on profile " + p + ", this database needs " + profile, Why: why, Fix: "netbird profile select " + profile + " && netbird up", Run: "netbird profile select " + profile + " && netbird up", Code: "vpn"}
		}
	}
	if m := field("Management"); !strings.HasPrefix(m, "Connected") {
		fix, run := "netbird up", "netbird up"
		if strings.Contains(strings.ToLower(s), "login") || strings.Contains(strings.ToLower(s), "expired") {
			fix, run = "netbird login (the session expired), then netbird up", "" // login opens a browser
		}
		return &Blocked{What: "NetBird is not connected (management: " + strings.ToLower(orNone(m)) + ")", Why: why, Fix: fix, Run: run, Code: "vpn"}
	}
	if exp := field("Session expires"); strings.Contains(exp, "expired") {
		return &Blocked{What: "the NetBird session expired", Why: why, Fix: "netbird login, then netbird up", Code: "vpn"}
	}
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// custom runs a [check.NAME] command: down when it fails or its output misses the ok regex.
func custom(ctx context.Context, name string, c config.Check) *Blocked {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "sh", "-c", c.Cmd).CombinedOutput()
	down := err != nil
	if !down && c.OK != "" {
		re, rerr := regexp.Compile(c.OK)
		down = rerr != nil || !re.Match(out)
	}
	if !down {
		return nil
	}
	fix := c.Fix
	if fix == "" {
		fix = c.Run
	}
	if fix == "" {
		fix = "make `" + c.Cmd + "` succeed"
	}
	return &Blocked{What: name + " is down", Why: c.Why, Fix: fix, Run: c.Run, Code: "vpn"}
}
