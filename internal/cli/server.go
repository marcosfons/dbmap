package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/marcosfons/dbmap/internal/engine"
)

// server prints the server in one call: version, the login and what it may read, the key settings
// and every changed one (or those matching a pattern), and the extensions.
func (s *session) server(ctx context.Context, it item, w io.Writer) error {
	t, err := s.target(it)
	if err != nil {
		return err
	}
	c, err := s.conn(ctx, t)
	if err != nil {
		return err
	}
	sv, ok := c.(engine.Serverer)
	if !ok {
		return engine.Unsupported("server", t.Engine)
	}
	pattern := ""
	if len(it.args) > 0 {
		pattern = it.args[0]
	}
	info, err := sv.Server(ctx, pattern)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "%s\nlogin %s\n", info.Version, info.Login)
	if info.Hidden != "" {
		fmt.Fprintf(w, "note: %s\n", info.Hidden)
	}
	head := "settings, the key ones and every one changed from its default"
	if pattern != "" {
		head = "settings named like " + pattern
	}
	fmt.Fprintf(w, "%s (%d):\n", head, len(info.Settings))
	for _, st := range info.Settings {
		line := fmt.Sprintf("  %s = %s", st.Name, st.Value)
		if st.Source != "default" {
			line += "  (" + st.Source + ")"
		}
		if st.Restart {
			line += "  changed, waits for a restart"
		}
		fmt.Fprintln(w, line)
	}
	if pattern == "" {
		fmt.Fprintln(w, "  (dbmap server PATTERN: every setting named like it, defaults included)")
		var ext []string
		for _, e := range info.Extensions {
			x := fmt.Sprintf("%s %s", e.Name, e.Version)
			if e.Latest != "" && e.Latest != e.Version {
				x += " (" + e.Latest + " available)"
			}
			if e.Schema != "public" && e.Schema != "pg_catalog" {
				x += " in " + e.Schema
			}
			ext = append(ext, x)
		}
		fmt.Fprintf(w, "extensions (%d): %s\n", len(ext), strings.Join(ext, ", "))
	}
	return nil
}
