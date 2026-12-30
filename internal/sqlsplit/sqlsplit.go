// Package sqlsplit splits SQL scripts into individual statements while
// preserving quoted literals, identifiers, comments, and BEGIN ... END trigger blocks.
package sqlsplit

import (
	"fmt"
	"strings"
)

// Split splits sql into individual trimmed, non-empty statements without
// trailing semicolons. It ignores semicolons inside single-quoted strings,
// double-quoted identifiers, backtick/bracket identifiers, -- line comments,
// /* ... */ block comments, and BEGIN ... END trigger blocks.
func Split(sql string) ([]string, error) {
	var (
		stmts      []string
		buf        strings.Builder
		beginDepth int
		caseDepth  int
	)

	flush := func() {
		s := strings.TrimSpace(buf.String())
		buf.Reset()
		if s != "" {
			stmts = append(stmts, s)
		}
	}

	n := len(sql)
	for i := 0; i < n; {
		ch := sql[i]

		// Line comment: -- ... \n
		if ch == '-' && i+1 < n && sql[i+1] == '-' {
			i += 2
			for i < n && sql[i] != '\n' {
				i++
			}
			continue
		}

		// Block comment: /* ... */
		if ch == '/' && i+1 < n && sql[i+1] == '*' {
			i += 2
			closed := false
			for i+1 < n {
				if sql[i] == '*' && sql[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated block comment in SQL script")
			}
			if buf.Len() > 0 {
				buf.WriteByte(' ')
			}
			continue
		}

		// Single-quoted string literal ('...' with '' escape).
		if ch == '\'' {
			buf.WriteByte(ch)
			i++
			closed := false
			for i < n {
				c := sql[i]
				buf.WriteByte(c)
				i++
				if c == '\'' {
					if i < n && sql[i] == '\'' {
						buf.WriteByte(sql[i])
						i++
						continue
					}
					closed = true
					break
				}
			}
			if !closed {
				return nil, fmt.Errorf("unterminated single-quoted string in SQL script")
			}
			continue
		}

		// Double-quoted identifier ("..." with "" escape).
		if ch == '"' {
			buf.WriteByte(ch)
			i++
			closed := false
			for i < n {
				c := sql[i]
				buf.WriteByte(c)
				i++
				if c == '"' {
					if i < n && sql[i] == '"' {
						buf.WriteByte(sql[i])
						i++
						continue
					}
					closed = true
					break
				}
			}
			if !closed {
				return nil, fmt.Errorf("unterminated double-quoted identifier in SQL script")
			}
			continue
		}

		// Backtick-quoted identifier (`...` with `` escape).
		if ch == '`' {
			buf.WriteByte(ch)
			i++
			closed := false
			for i < n {
				c := sql[i]
				buf.WriteByte(c)
				i++
				if c == '`' {
					if i < n && sql[i] == '`' {
						buf.WriteByte(sql[i])
						i++
						continue
					}
					closed = true
					break
				}
			}
			if !closed {
				return nil, fmt.Errorf("unterminated backtick identifier in SQL script")
			}
			continue
		}

		// Bracket-quoted identifier ([...]).
		if ch == '[' {
			buf.WriteByte(ch)
			i++
			closed := false
			for i < n {
				c := sql[i]
				buf.WriteByte(c)
				i++
				if c == ']' {
					closed = true
					break
				}
			}
			if !closed {
				return nil, fmt.Errorf("unterminated bracket identifier in SQL script")
			}
			continue
		}

		// Statement separator when not inside a BEGIN ... END block.
		if ch == ';' && beginDepth == 0 {
			flush()
			i++
			continue
		}

		// Track SQL keywords BEGIN / CASE / END at identifier boundaries,
		// ignoring qualified column references like NEW.end or OLD.end.
		if isWordStart(ch) {
			start := i
			i++
			for i < n && isWordPart(sql[i]) {
				i++
			}
			word := sql[start:i]
			buf.WriteString(word)
			if start == 0 || sql[start-1] != '.' {
				upper := strings.ToUpper(word)
				switch upper {
				case "BEGIN":
					if !isStandaloneTransactionBegin(sql, i) {
						beginDepth++
					}
				case "CASE":
					if beginDepth > 0 {
						caseDepth++
					}
				case "END":
					if beginDepth > 0 {
						if caseDepth > 0 {
							caseDepth--
						} else {
							beginDepth--
						}
					}
				}
			}
			continue
		}

		buf.WriteByte(ch)
		i++
	}

	if beginDepth > 0 {
		return nil, fmt.Errorf("unterminated BEGIN ... END block in SQL script")
	}

	flush()
	return stmts, nil
}

func isWordStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isWordPart(b byte) bool {
	return isWordStart(b) || (b >= '0' && b <= '9')
}

// isStandaloneTransactionBegin reports whether a BEGIN keyword at index after
// begins a transaction control statement (BEGIN; / BEGIN IMMEDIATE; /
// BEGIN DEFERRED; / BEGIN EXCLUSIVE; / BEGIN TRANSACTION;) rather than a
// CREATE TRIGGER ... BEGIN ... END block.
func isStandaloneTransactionBegin(sql string, after int) bool {
	n := len(sql)
	i := after
	for i < n {
		c := sql[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		if c == '-' && i+1 < n && sql[i+1] == '-' {
			i += 2
			for i < n && sql[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && sql[i+1] == '*' {
			i += 2
			for i+1 < n {
				if sql[i] == '*' && sql[i+1] == '/' {
					i += 2
					break
				}
				i++
			}
			continue
		}
		break
	}
	if i >= n || sql[i] == ';' {
		return true
	}
	if !isWordStart(sql[i]) {
		return false
	}
	start := i
	i++
	for i < n && isWordPart(sql[i]) {
		i++
	}
	switch strings.ToUpper(sql[start:i]) {
	case "DEFERRED", "IMMEDIATE", "EXCLUSIVE", "TRANSACTION":
		return true
	default:
		return false
	}
}
