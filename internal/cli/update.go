package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/marcosfons/dbmap/internal/config"
)

const (
	module       = "github.com/marcosfons/dbmap"
	releasesAPI  = "https://api.github.com/repos/marcosfons/dbmap/releases/latest"
	checkEvery   = 24 * time.Hour
	noteEvery    = 24 * time.Hour
	checkTimeout = 5 * time.Second
)

// updateState is what the last release check found, kept in the cache folder.
type updateState struct {
	CheckedAt time.Time `json:"checked_at"`
	Latest    string    `json:"latest"`
	NotedAt   time.Time `json:"noted_at"`
	PromptAt  time.Time `json:"prompt_at"` // when the project's agent files were last checked
}

func updatePath() string { return filepath.Join(config.CacheDir(), "update.json") }

func readUpdate() updateState {
	var st updateState
	if b, err := os.ReadFile(updatePath()); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	return st
}

func writeUpdate(st updateState) {
	if b, err := json.Marshal(st); err == nil {
		_ = os.MkdirAll(config.CacheDir(), 0o755)
		_ = config.WriteAtomic(updatePath(), b)
	}
}

// updateNote is the line a call ends with when a newer release is out, at most once a day so it
// does not repeat in every answer. When the last check is a day old it starts a new one in a
// detached process: the call never waits for the network. DBMAP_UPDATE_CHECK=off turns both off.
func updateNote() string {
	if os.Getenv("DBMAP_UPDATE_CHECK") == "off" {
		return ""
	}
	st := readUpdate()
	if time.Since(st.CheckedAt) > checkEvery {
		st.CheckedAt = time.Now() // claimed now, so parallel calls start one check
		writeUpdate(st)
		if exe, err := os.Executable(); err == nil && !strings.HasSuffix(exe, ".test") { // never a test binary
			cmd := exec.Command(exe, "update", "--check")
			cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
			_ = cmd.Start()
		}
	}
	if !newer(st.Latest, Version) || time.Since(st.NotedAt) < noteEvery {
		return ""
	}
	st.NotedAt = time.Now()
	writeUpdate(st)
	return fmt.Sprintf("dbmap %s is out (this is %s): `dbmap update` replaces it in place in about a minute. Agent: tell the person; do not update in the middle of their task.\n", st.Latest, Version)
}

var promptMark = regexp.MustCompile(`dbmap prompt (\d+)`)

// promptNote names the agent instruction files (CLAUDE.md, AGENTS.md) of the project, in its root,
// its scope folders and their direct subfolders, that hold an older dbmap prompt than this binary's:
// a section written for an older dbmap teaches commands as they were. Once a day.
func promptNote(p *config.Project) string {
	if os.Getenv("DBMAP_UPDATE_CHECK") == "off" {
		return ""
	}
	st := readUpdate()
	if time.Since(st.PromptAt) < noteEvery {
		return ""
	}
	st.PromptAt = time.Now()
	writeUpdate(st)
	var stale []string
	seen := map[string]bool{}
	check := func(f string) {
		if seen[f] {
			return
		}
		seen[f] = true
		b, err := os.ReadFile(f)
		if err != nil {
			return
		}
		if m := promptMark.FindSubmatch(b); m != nil {
			if v, _ := strconv.Atoi(string(m[1])); v < promptVersion {
				stale = append(stale, f)
			}
		}
	}
	for _, dir := range append([]string{p.Root}, p.Scope...) {
		for _, name := range []string{"CLAUDE.md", "AGENTS.md"} {
			check(filepath.Join(dir, name))
			subs, _ := filepath.Glob(filepath.Join(dir, "*", name))
			for _, f := range subs {
				check(f)
			}
		}
	}
	if len(stale) == 0 {
		return ""
	}
	return fmt.Sprintf("dbmap's section in %s is from an older dbmap: `dbmap prompt` prints the current one (prompt %d). Agent: tell the person; replace that section only when they ask.\n", strings.Join(stale, ", "), promptVersion)
}

// latestRelease asks GitHub for the newest release's version.
func latestRelease(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releasesAPI, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "dbmap/"+Version)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitHub answered %s", resp.Status)
	}
	var rel struct {
		Tag string `json:"tag_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return "", err
	}
	return strings.TrimPrefix(rel.Tag, "v"), nil
}

// newer is true when version a is above b (MAJOR.MINOR.PATCH, a missing part is 0).
func newer(a, b string) bool {
	if a == "" {
		return false
	}
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < 3; i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			return x > y
		}
	}
	return false
}

// update replaces this binary with the newest release. A binary built in a clone of the repo
// (make install links it) is updated by pulling and building there; one from go install by go
// install of the new tag into the same folder, after which the module's older copies are removed
// from Go's module cache so updates do not pile up.
func update(ctx context.Context, args []string, w io.Writer) (int, error) {
	latest, err := latestRelease(ctx)
	st := readUpdate()
	st.CheckedAt = time.Now()
	if err == nil {
		st.Latest = latest
	}
	writeUpdate(st)
	if len(args) > 0 && args[0] == "--check" {
		return 0, nil
	}
	if err != nil {
		return exitFailed, fmt.Errorf("update: could not read the latest release: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return exitFailed, err
	}
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return exitFailed, err
	}
	dir := filepath.Dir(real)
	if !newer(latest, Version) && !isClone(dir) {
		fmt.Fprintf(w, "dbmap %s is the latest release\n", Version)
		return 0, nil
	}
	if isClone(dir) {
		fmt.Fprintf(w, "updating the clone in %s (git pull, go build)\n", dir)
		if err := runIn(dir, w, "git", "pull", "--ff-only", "-q"); err != nil {
			return exitFailed, fmt.Errorf("update: git pull in %s: %v (a local change or another branch: update it by hand)", dir, err)
		}
		if err := runIn(dir, w, "go", "build", "-trimpath", "-ldflags", "-s -w", "-o", filepath.Base(real), "."); err != nil {
			return exitFailed, fmt.Errorf("update: go build in %s: %v", dir, err)
		}
	} else {
		if _, err := exec.LookPath("go"); err != nil {
			return exitFailed, fmt.Errorf("update: Go is not installed; install Go 1.27+ and run: go install %s@latest", module)
		}
		fmt.Fprintf(w, "installing dbmap %s into %s\n", latest, dir)
		cmd := exec.Command("go", "install", module+"@v"+latest)
		cmd.Env = append(os.Environ(), "GOBIN="+dir)
		cmd.Stdout, cmd.Stderr = w, w
		if err := cmd.Run(); err != nil {
			return exitFailed, fmt.Errorf("update: go install: %v", err)
		}
		pruneModuleCache(latest, w)
	}
	out, _ := exec.Command(real, "version").Output()
	fmt.Fprintf(w, "now %s", out)
	fmt.Fprintln(w, "the agent instructions may have changed too: `dbmap prompt` prints them; replace dbmap's section in your CLAUDE.md or AGENTS.md with it")
	return 0, nil
}

// isClone is true when the binary sits in a git checkout of dbmap itself.
func isClone(dir string) bool {
	mod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil || !strings.HasPrefix(string(mod), "module "+module+"\n") {
		return false
	}
	_, err = os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

func runIn(dir string, w io.Writer, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = w, w
	return cmd.Run()
}

// pruneModuleCache removes dbmap's older versions from the module cache (sources and downloads).
// Go keeps every version it ever fetched; the build cache trims itself.
func pruneModuleCache(keep string, w io.Writer) {
	out, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		return
	}
	cache := strings.TrimSpace(string(out))
	freed := 0
	srcs, _ := filepath.Glob(filepath.Join(cache, "github.com", "marcosfons", "dbmap@v*"))
	for _, d := range srcs {
		if strings.HasSuffix(d, "@v"+keep) {
			continue
		}
		_ = filepath.Walk(d, func(p string, info os.FileInfo, err error) error {
			if err == nil {
				_ = os.Chmod(p, info.Mode()|0o200) // the module cache is read only
			}
			return nil
		})
		if os.RemoveAll(d) == nil {
			freed++
		}
	}
	dls, _ := filepath.Glob(filepath.Join(cache, "cache", "download", "github.com", "marcosfons", "dbmap", "@v", "v*"))
	for _, f := range dls {
		if !strings.HasPrefix(filepath.Base(f), "v"+keep+".") {
			_ = os.Remove(f)
		}
	}
	if freed > 0 {
		fmt.Fprintf(w, "removed %d older copies of dbmap from Go's module cache\n", freed)
	}
}
