package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// Paths of dbmap's own files. DBMAP_HOME puts all three under one folder (tests, sandboxes).
func ConfigDir() string { return dir("XDG_CONFIG_HOME", ".config", "config") }
func CacheDir() string  { return dir("XDG_CACHE_HOME", ".cache", "cache") }
func StateDir() string  { return dir("XDG_STATE_HOME", ".local/state", "state") }

func dir(xdg, home, sub string) string {
	if h := os.Getenv("DBMAP_HOME"); h != "" {
		return filepath.Join(h, sub)
	}
	if x := os.Getenv(xdg); x != "" {
		return filepath.Join(x, "dbmap")
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, home, "dbmap")
}

// registry is ~/.config/dbmap/projects.toml: every project dbmap has run in, with its scope, so
// a call from a parent or cousin folder finds it without walking the disk.
type registry struct {
	Project []regEntry `toml:"project"`
}

type regEntry struct {
	Name  string   `toml:"name"`
	Root  string   `toml:"root"`
	Scope []string `toml:"scope"`
}

func registryPath() string { return filepath.Join(ConfigDir(), "projects.toml") }

func readRegistry() registry {
	var r registry
	_, _ = toml.DecodeFile(registryPath(), &r) // a missing or broken registry only means no shortcuts
	return r
}

// liveEntries is the registry without projects whose dbmap.toml is gone (moved or deleted): such
// an entry would claim its old scope and fail every call there. They are pruned from the file.
func liveEntries() []regEntry {
	r := readRegistry()
	live := make([]regEntry, 0, len(r.Project))
	for _, e := range r.Project {
		if _, err := os.Stat(filepath.Join(e.Root, FileName)); err == nil {
			live = append(live, e)
		}
	}
	if len(live) < len(r.Project) {
		_ = pruneRegistry()
	}
	return live
}

func pruneRegistry() error {
	unlock, err := Lock(registryPath())
	if err != nil {
		return err
	}
	defer unlock()
	r := readRegistry()
	kept := r.Project[:0]
	for _, e := range r.Project {
		if _, err := os.Stat(filepath.Join(e.Root, FileName)); err == nil {
			kept = append(kept, e)
		}
	}
	r.Project = kept
	var b strings.Builder
	if err := toml.NewEncoder(&b).Encode(r); err != nil {
		return err
	}
	return WriteAtomic(registryPath(), []byte(b.String()))
}

// Register records p, or updates its entry when name or scope changed. Errors are ignored by
// callers on purpose: the registry speeds discovery up, it never decides a query.
func Register(p *Project) error {
	unlock, err := Lock(registryPath())
	if err != nil {
		return err
	}
	defer unlock()
	r := readRegistry()
	entry := regEntry{Name: p.Name, Root: p.Root, Scope: p.Scope}
	kept := r.Project[:0]
	for _, e := range r.Project {
		if e.Root == p.Root {
			if e.Name == entry.Name && strings.Join(e.Scope, "\x00") == strings.Join(entry.Scope, "\x00") {
				return nil
			}
			continue
		}
		if _, err := os.Stat(filepath.Join(e.Root, FileName)); err == nil {
			kept = append(kept, e) // drop projects whose folder is gone
		}
	}
	r.Project = append(kept, entry)
	sort.Slice(r.Project, func(i, j int) bool { return r.Project[i].Root < r.Project[j].Root })
	var b strings.Builder
	if err := toml.NewEncoder(&b).Encode(r); err != nil {
		return err
	}
	return WriteAtomic(registryPath(), []byte(b.String()))
}

// Find resolves the project for a call made in cwd. explicit (-P or DBMAP_PROJECT) is a project
// name from the registry or a folder. Otherwise the nearest dbmap.toml walking up is registered,
// and the project whose root or scope holds cwd most closely wins: a scope can claim a deeper
// folder than an outer project's root.
func Find(cwd, explicit string) (*Project, error) {
	if explicit != "" {
		return findExplicit(explicit)
	}
	var near *Project
	for d := cwd; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, FileName)); err == nil {
			p, err := Load(d)
			if err != nil {
				return nil, err
			}
			_ = Register(p)
			near = p
			break
		}
		if d == filepath.Dir(d) {
			break
		}
	}
	return findByScope(cwd, near)
}

func findExplicit(name string) (*Project, error) {
	if st, err := os.Stat(name); err == nil && st.IsDir() {
		abs, _ := filepath.Abs(name)
		return Load(abs)
	}
	var names []string
	for _, e := range liveEntries() {
		if e.Name == name {
			return Load(e.Root)
		}
		names = append(names, e.Name)
	}
	return nil, fmt.Errorf("no project %q (known: %s)", name, strings.Join(names, ", "))
}

// findByScope picks the registered project whose root or scope folder is the deepest ancestor
// of cwd (or cwd itself). Two at the same depth are ambiguous and named.
func findByScope(cwd string, near *Project) (*Project, error) {
	entries := liveEntries()
	if near != nil {
		entries = append(entries, regEntry{Name: near.Name, Root: near.Root, Scope: near.Scope})
	}
	best, depth := []regEntry{}, -1
	for _, e := range entries {
		for _, s := range append([]string{e.Root}, e.Scope...) {
			if !within(cwd, s) {
				continue
			}
			d := strings.Count(s, string(filepath.Separator))
			if d > depth {
				best, depth = []regEntry{e}, d
			} else if d == depth && !hasRoot(best, e.Root) {
				best = append(best, e)
			}
		}
	}
	switch len(best) {
	case 0:
		return nil, fmt.Errorf("no dbmap project here: no %s in this folder or above, and no known project's scope covers it. A project registers the first time dbmap runs in its folder (the one with %s); or name it with -P NAME|PATH", FileName, FileName)
	case 1:
		if near != nil && best[0].Root == near.Root {
			return near, nil
		}
		return Load(best[0].Root)
	}
	var names []string
	for _, e := range best {
		names = append(names, fmt.Sprintf("%s (%s)", e.Name, e.Root))
	}
	return nil, fmt.Errorf("several projects cover this folder: %s. Pick one with -P NAME", strings.Join(names, ", "))
}

func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func hasRoot(es []regEntry, root string) bool {
	for _, e := range es {
		if e.Root == root {
			return true
		}
	}
	return false
}
