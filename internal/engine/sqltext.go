package engine

import (
	"regexp"
	"strings"
)

// Split cuts SQL on top-level ";", past quotes, E” escapes, dollar quotes, quoted names and
// comments. It serves engines with no parser in dbmap (SQLite) and the CLI's script reader,
// which must find where a statement ends before knowing its engine. Empty statements are dropped.
func Split(text string) []string {
	stmts, rest := SplitRest(text)
	if strings.TrimSpace(StripComments(rest)) != "" {
		stmts = append(stmts, strings.TrimSpace(rest))
	}
	return stmts
}

// SplitRest is Split that also returns what follows the last top-level ";": a script reader
// knows a statement is complete when rest holds nothing but space and comments.
func SplitRest(text string) (stmts []string, rest string) {
	var out []string
	keep := func(s string) {
		if strings.TrimSpace(StripComments(s)) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	start, i := 0, 0
	for i < len(text) {
		switch c := text[i]; {
		case c == '-' && i+1 < len(text) && text[i+1] == '-':
			if e := strings.IndexByte(text[i:], '\n'); e >= 0 {
				i += e + 1
			} else {
				i = len(text)
			}
			continue
		case c == '/' && i+1 < len(text) && text[i+1] == '*':
			depth := 1
			i += 2
			for i < len(text) && depth > 0 {
				if strings.HasPrefix(text[i:], "/*") {
					depth++
					i += 2
				} else if strings.HasPrefix(text[i:], "*/") {
					depth--
					i += 2
				} else {
					i++
				}
			}
			continue
		case c == '\'':
			escapes := i > 0 && (text[i-1] == 'e' || text[i-1] == 'E') && (i < 2 || !isWord(text[i-2]))
			i++
			for i < len(text) {
				if escapes && text[i] == '\\' {
					i += 2
					continue
				}
				if text[i] == '\'' {
					if i+1 < len(text) && text[i+1] == '\'' {
						i += 2
						continue
					}
					break
				}
				i++
			}
			i++
			continue
		case c == '"':
			if e := strings.IndexByte(text[i+1:], '"'); e >= 0 {
				i += e + 2
			} else {
				i = len(text)
			}
			continue
		case c == '$' && (i == 0 || !isWord(text[i-1])):
			if m := dollarTag.FindString(text[i:]); m != "" {
				if e := strings.Index(text[i+len(m):], m); e >= 0 {
					i += len(m) + e + len(m)
				} else {
					i = len(text)
				}
				continue
			}
		case c == ';':
			keep(text[start:i])
			start = i + 1
		}
		i++
	}
	return out, text[start:]
}

var dollarTag = regexp.MustCompile(`^\$([A-Za-z_]\w*)?\$`)

func isWord(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

var comments = regexp.MustCompile(`(?s)--[^\n]*|/\*.*?\*/`)

// StripComments removes -- and /* */ comments (good enough for classifying, not for running).
func StripComments(s string) string { return comments.ReplaceAllString(s, " ") }

// FirstWord is the statement's first keyword, lowercased, past comments and parentheses.
func FirstWord(s string) string {
	s = strings.TrimLeft(StripComments(s), " \t\r\n(")
	end := strings.IndexFunc(s, func(r rune) bool { return !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') })
	if end < 0 {
		end = len(s)
	}
	return strings.ToLower(s[:end])
}

var (
	reads  = map[string]bool{"select": true, "with": true, "values": true, "table": true}
	utils  = map[string]bool{"show": true, "explain": true, "pragma": true}
	ddls   = map[string]bool{"create": true, "alter": true, "drop": true, "truncate": true, "grant": true, "revoke": true, "comment": true, "reindex": true, "security": true, "cluster": true, "vacuum": true}
	txs    = map[string]bool{"begin": true, "commit": true, "rollback": true, "start": true, "end": true, "abort": true, "savepoint": true, "release": true, "set": true, "reset": true, "use": true}
	writes = map[string]bool{"insert": true, "update": true, "delete": true, "merge": true, "copy": true, "call": true, "do": true, "lock": true, "refresh": true, "analyze": true, "exec": true, "execute": true, "declare": true, "replace": true, "upsert": true}
)

// kindOfWord is the fallback classification for engines without a parser.
func kindOfWord(w string) StmtKind {
	switch {
	case reads[w]:
		return Read
	case utils[w]:
		return Utility
	case ddls[w]:
		return DDL
	case txs[w]:
		return Tx
	}
	return Write
}

// LooksLikeSQL tells a statement from a command word or a name on the command line. It only
// routes words; the engine's parser decides what the statement is.
func LooksLikeSQL(s string) bool {
	w := FirstWord(s)
	known := reads[w] || utils[w] || ddls[w] || txs[w] || writes[w]
	return known && (reads[w] || strings.ContainsAny(strings.TrimSpace(s), " \n\t"))
}

var (
	literals  = regexp.MustCompile(`'(?:[^']|'')*'|"(?:[^"]|"")*"|` + "`[^`]*`" + `|\[[^\]]*\]`)
	whereWord = regexp.MustCompile(`(?i)\bwhere\b`)
)

// hasWhere tells whether a statement has a WHERE outside literals, quoted names and comments.
// It only asks for --all-rows on engines without a parser, so a doubt errs toward asking.
func hasWhere(s string) bool {
	return whereWord.MatchString(literals.ReplaceAllString(StripComments(s), "''"))
}
