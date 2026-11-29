package mcpinstall

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// MergeCodexTOML replaces or appends [mcp_servers.semar] (and [mcp_servers.semar.env] when
// entry.Env is non-empty) in a Codex config.toml while preserving all comments and other tables
// verbatim. It is idempotent across repeated merges.
func MergeCodexTOML(existing []byte, entry ServerEntry) ([]byte, error) {
	cleaned, _, err := removeCodexTables(string(existing))
	if err != nil {
		return nil, err
	}
	block := renderCodexBlock(entry)

	trimmed := strings.TrimRight(cleaned, "\n")
	if trimmed == "" {
		return []byte(block), nil
	}
	return []byte(trimmed + "\n\n" + block), nil
}

// RemoveCodexTOML removes [mcp_servers.semar] and any [mcp_servers.semar.*] sub-tables from a
// Codex config.toml while preserving all other tables and comments.
func RemoveCodexTOML(existing []byte) ([]byte, bool, error) {
	cleaned, removed, err := removeCodexTables(string(existing))
	if err != nil {
		return nil, false, err
	}
	if !removed {
		return existing, false, nil
	}
	trimmed := strings.TrimRight(cleaned, "\n")
	if trimmed == "" {
		return []byte(""), true, nil
	}
	return []byte(trimmed + "\n"), true, nil
}

type tomlMultilineState int

const (
	tomlMLNone tomlMultilineState = iota
	tomlMLBasic
	tomlMLLiteral
)

func removeCodexTables(src string) (string, bool, error) {
	// Normalize CRLF to LF so line splitting is uniform.
	norm := strings.ReplaceAll(src, "\r\n", "\n")
	if norm == "" {
		return "", false, nil
	}
	lines := strings.Split(norm, "\n")
	// Avoid an extra empty element from a trailing newline.
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	var kept []string
	var currentTable []string
	ml := tomlMLNone
	skipping := false
	removed := false

	for i, line := range lines {
		if ml != tomlMLNone {
			ml = advanceTOMLMultiline(line, ml)
			if !skipping {
				kept = append(kept, line)
			}
			continue
		}

		if path, ok := parseTOMLSectionHeader(line); ok {
			currentTable = path
			if isSemarCodexSection(path) {
				skipping = true
				removed = true
				// Drop blank separator lines immediately preceding the removed table
				// so repeated add/remove does not accumulate blank lines.
				for len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) == "" {
					kept = kept[:len(kept)-1]
				}
				continue
			}
			if skipping && len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) != "" {
				// Preserve a single blank separator line between surrounding tables.
				kept = append(kept, "")
			}
			skipping = false
			kept = append(kept, line)
			continue
		}

		// Not a section header: check for dotted/inline mcp_servers.semar assignments when not skipping.
		nextML := advanceTOMLMultiline(line, tomlMLNone)
		if !skipping {
			if lhs, rhs, ok := splitTOMLKeyValue(line); ok {
				if keyPath, ok := parseTOMLKeyPath(lhs); ok {
					fullPath := append(slices.Clone(currentTable), keyPath...)
					if len(fullPath) == 1 && fullPath[0] == "mcp_servers" {
						return "", false, fmt.Errorf("line %d defines mcp_servers as an inline value; convert it to a [mcp_servers] table before installing Semar", i+1)
					}
					if isSemarCodexSection(fullPath) {
						if nextML != tomlMLNone || !tomlValueBalancedOnLine(rhs) {
							return "", false, fmt.Errorf("line %d defines mcp_servers.semar across multiple lines; remove it manually before installing Semar", i+1)
						}
						removed = true
						ml = nextML
						continue
					}
				}
			}
			kept = append(kept, line)
		}
		ml = nextML
	}

	if !removed {
		return norm, false, nil
	}
	if len(kept) == 0 {
		return "", true, nil
	}
	return strings.Join(kept, "\n") + "\n", true, nil
}

// advanceTOMLMultiline scans a single line of TOML and returns the multiline string state
// active at the end of the line.
func advanceTOMLMultiline(line string, state tomlMultilineState) tomlMultilineState {
	i := 0
	for i < len(line) {
		switch state {
		case tomlMLBasic:
			if line[i] == '\\' {
				i += 2
				continue
			}
			if strings.HasPrefix(line[i:], `"""`) {
				// TOML allows up to 2 extra quotes at the end of a multiline basic string (e.g. """"").
				j := i + 3
				for j < len(line) && line[j] == '"' && j < i+5 {
					j++
				}
				state = tomlMLNone
				i = j
				continue
			}
			i++
		case tomlMLLiteral:
			if strings.HasPrefix(line[i:], `'''`) {
				j := i + 3
				for j < len(line) && line[j] == '\'' && j < i+5 {
					j++
				}
				state = tomlMLNone
				i = j
				continue
			}
			i++
		case tomlMLNone:
			c := line[i]
			if c == '#' {
				return tomlMLNone
			}
			if strings.HasPrefix(line[i:], `"""`) {
				state = tomlMLBasic
				i += 3
				continue
			}
			if strings.HasPrefix(line[i:], `'''`) {
				state = tomlMLLiteral
				i += 3
				continue
			}
			if c == '"' {
				i++
				for i < len(line) {
					if line[i] == '\\' {
						i += 2
						continue
					}
					if line[i] == '"' {
						i++
						break
					}
					i++
				}
				continue
			}
			if c == '\'' {
				i++
				for i < len(line) {
					if line[i] == '\'' {
						i++
						break
					}
					i++
				}
				continue
			}
			i++
		}
	}
	return state
}

// parseTOMLSectionHeader extracts the parsed key path from a [table] or [[array_table]] header
// line, ignoring trailing inline comments and validating balanced brackets.
func parseTOMLSectionHeader(line string) ([]string, bool) {
	s := strings.TrimSpace(line)
	if !strings.HasPrefix(s, "[") {
		return nil, false
	}
	s = strings.TrimSpace(stripTOMLInlineComment(s))
	var inner string
	switch {
	case strings.HasPrefix(s, "[["):
		if !strings.HasSuffix(s, "]]") || len(s) < 4 {
			return nil, false
		}
		inner = strings.TrimSpace(s[2 : len(s)-2])
	case strings.HasPrefix(s, "["):
		if !strings.HasSuffix(s, "]") || len(s) < 2 {
			return nil, false
		}
		inner = strings.TrimSpace(s[1 : len(s)-1])
		// Reject mismatched [[foo] or [foo]].
		if strings.HasPrefix(inner, "[") || strings.HasSuffix(inner, "]") {
			return nil, false
		}
	default:
		return nil, false
	}
	if inner == "" {
		return nil, false
	}
	return parseTOMLKeyPath(inner)
}

// parseTOMLKeyPath parses a TOML dotted key path (bare keys, basic strings, literal strings).
func parseTOMLKeyPath(s string) ([]string, bool) {
	var parts []string
	i := 0
	n := len(s)
	for {
		for i < n && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= n {
			return nil, false
		}
		var seg string
		switch s[i] {
		case '"':
			start := i
			i++
			closed := false
			for i < n {
				if s[i] == '\\' {
					i += 2
					continue
				}
				if s[i] == '"' {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, false
			}
			unq, err := strconv.Unquote(s[start:i])
			if err != nil {
				return nil, false
			}
			seg = unq
		case '\'':
			i++
			start := i
			for i < n && s[i] != '\'' {
				i++
			}
			if i >= n {
				return nil, false
			}
			seg = s[start:i]
			i++
		default:
			start := i
			for i < n && isTOMLBareKeyChar(s[i]) {
				i++
			}
			if i == start {
				return nil, false
			}
			seg = s[start:i]
		}
		parts = append(parts, seg)
		for i < n && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= n {
			return parts, len(parts) > 0
		}
		if s[i] != '.' {
			return nil, false
		}
		i++
	}
}

func isTOMLBareKeyChar(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
}

// splitTOMLKeyValue splits a key = value line at the first '=' outside quotes and comments.
func splitTOMLKeyValue(line string) (lhs, rhs string, ok bool) {
	s := stripTOMLInlineComment(line)
	if strings.TrimSpace(s) == "" {
		return "", "", false
	}
	inDouble := false
	inSingle := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '=':
			return strings.TrimSpace(s[:i]), strings.TrimSpace(s[i+1:]), true
		}
	}
	return "", "", false
}

// tomlValueBalancedOnLine checks whether a single-line RHS value has balanced braces, brackets,
// and quotes (so removing that single line won't corrupt a multiline value).
func tomlValueBalancedOnLine(rhs string) bool {
	if rhs == "" {
		return false
	}
	braces := 0
	brackets := 0
	inDouble := false
	inSingle := false
	escaped := false
	for i := 0; i < len(rhs); i++ {
		c := rhs[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '{':
			braces++
		case '}':
			braces--
			if braces < 0 {
				return false
			}
		case '[':
			brackets++
		case ']':
			brackets--
			if brackets < 0 {
				return false
			}
		}
	}
	return !inDouble && !inSingle && braces == 0 && brackets == 0
}

func stripTOMLInlineComment(s string) string {
	inDouble := false
	inSingle := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			return s[:i]
		}
	}
	return s
}

func isSemarCodexSection(path []string) bool {
	return len(path) >= 2 && path[0] == "mcp_servers" && path[1] == "semar"
}

func renderCodexBlock(entry ServerEntry) string {
	var b strings.Builder
	b.WriteString("[mcp_servers.semar]\n")
	b.WriteString("command = " + tomlQuote(entry.Command) + "\n")
	quotedArgs := make([]string, len(entry.Args))
	for i, a := range entry.Args {
		quotedArgs[i] = tomlQuote(a)
	}
	b.WriteString("args = [" + strings.Join(quotedArgs, ", ") + "]\n")
	if len(entry.Env) > 0 {
		b.WriteString("\n[mcp_servers.semar.env]\n")
		for _, k := range slices.Sorted(maps.Keys(entry.Env)) {
			b.WriteString(tomlKey(k) + " = " + tomlQuote(entry.Env[k]) + "\n")
		}
	}
	return b.String()
}

func tomlKey(k string) string {
	for i := 0; i < len(k); i++ {
		if !isTOMLBareKeyChar(k[i]) {
			return tomlQuote(k)
		}
	}
	if k == "" {
		return tomlQuote(k)
	}
	return k
}

func tomlQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
