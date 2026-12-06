package config

import (
	"bufio"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// vars collects the values ${VAR} may name: env files of the project, then the database, then
// the env (later ones win), and the process environment over all of them.
func (p *Project) vars(d *DB, e *Env) (map[string]string, error) {
	vars := map[string]string{}
	for _, list := range [][]string{p.EnvFile, d.EnvFile, e.EnvFile} {
		for _, f := range list {
			if err := readEnvFile(p.abs(f), vars); err != nil {
				return nil, err
			}
		}
	}
	return vars, nil
}

// readEnvFile reads KEY=VALUE lines literally. It is never run as shell, so a value with ; or $
// stays a value. Quotes around a whole value are removed; `export ` before a key is allowed.
func readEnvFile(path string, into map[string]string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("env file: %w", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		if !ok || !envKey.MatchString(k) {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		into[k] = v
	}
	return sc.Err()
}

var (
	envKey  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	varRefs = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)
)

// expand fills ${VAR} and ${VAR:-default}. A variable with no value and no default is an error
// naming the variable (never its would-be value).
func expand(s string, vars map[string]string) (string, error) {
	var missing []string
	out := varRefs.ReplaceAllStringFunc(s, func(ref string) string {
		m := varRefs.FindStringSubmatch(ref)
		if v, ok := os.LookupEnv(m[1]); ok {
			return v
		}
		if v, ok := vars[m[1]]; ok {
			return v
		}
		if m[2] != "" {
			return m[3]
		}
		missing = append(missing, m[1])
		return ""
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("%s not set (in no env file named by the config, nor the environment)", strings.Join(missing, ", "))
	}
	return out, nil
}
