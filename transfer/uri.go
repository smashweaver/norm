// Package transfer implements deterministic, atomically-verified data
// transfers from SQLite into PostgreSQL.
package transfer

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// BuildSQLiteReadOnlyURI validates path and returns a URL-escaped read-only
// file: URI for go-sqlite3:
//
//	file:<escapedAbsPath>?mode=ro&_query_only=1
//
// The source file must already exist and be a regular file: nothing is ever
// created implicitly, and mode=ro guarantees go-sqlite3 cannot create it.
// A non-empty -wal sidecar causes an actionable error: uncheckpointed WAL
// frames would otherwise be invisible to a read-only opener.
func BuildSQLiteReadOnlyURI(path string) (string, error) {
	if path == "" {
		return "", errors.New("sqlite path must not be empty")
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve sqlite path %q: %w", path, err)
	}

	info, err := os.Stat(absPath)
	if err != nil {
		return "", fmt.Errorf("stat sqlite database %q: %w", absPath, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("sqlite path %q is not a regular file", absPath)
	}

	walInfo, err := os.Stat(absPath + "-wal")
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("stat sqlite wal sidecar %q: %w", absPath+"-wal", err)
		}
	} else if walInfo.Size() > 0 {
		return "", fmt.Errorf("sqlite database %q has an uncheckpointed -wal sidecar (%d bytes); "+
			"run PRAGMA wal_checkpoint(TRUNCATE) or take a clean snapshot before transferring", absPath, walInfo.Size())
	}

	u := &url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: "mode=ro&_query_only=1",
	}
	return u.String(), nil
}

// RedactDSN returns dsn with any password replaced by REDACTED so CLI output
// and error summaries never leak database credentials. Both libpq URL-style
// connection strings (postgres:// / postgresql://, case-insensitive, including
// unix-socket DSNs with an empty host such as
// postgres://user:secret@/mydb?host=/var/run/postgresql) and keyword/value
// strings (host=... user=... password=secret dbname=...) are supported.
// In URL-style DSNs both the userinfo password and any password/pass/pgpassword
// query parameter are redacted. When url.Parse rejects a malformed URL-style
// DSN (bad port, unescaped space, invalid % escape, ...) a pure string
// fallback redacts the authority and query parameters so malformed URLs never
// leak passwords. DSNs without a password are returned unchanged.
func RedactDSN(dsn string) string {
	lower := strings.ToLower(dsn)
	if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
		if u, err := url.Parse(dsn); err == nil && isPostgresURLScheme(u.Scheme) {
			if _, hasPassword := u.User.Password(); hasPassword {
				u.User = url.UserPassword(u.User.Username(), "REDACTED")
			}
			if u.RawQuery != "" {
				u.RawQuery = redactQueryParams(u.RawQuery)
			}
			return u.String()
		}
		// Malformed URL that url.Parse rejects: fall back to a pure string
		// redactor so the userinfo password and any password= query parameter
		// can never leak verbatim.
		return redactPostgresURLFallback(dsn)
	}
	return redactKeywordDSN(dsn)
}

// redactPostgresURLFallback redacts a postgres:// or postgresql:// URL that
// url.Parse could not parse. It redacts the userinfo password in the
// authority (everything up to the first /, ? or #) and every
// password/pass/pgpassword query parameter value (up to & or #) without ever
// interpreting the URL strictly, so malformed URLs never leak passwords.
func redactPostgresURLFallback(dsn string) string {
	lower := strings.ToLower(dsn)
	var prefix string
	switch {
	case strings.HasPrefix(lower, "postgres://"):
		prefix = "postgres://"
	case strings.HasPrefix(lower, "postgresql://"):
		prefix = "postgresql://"
	default:
		return dsn
	}

	rest := dsn[len(prefix):]

	// Authority ends at the first /, ? or #.
	authEnd := strings.IndexAny(rest, "/?#")
	if authEnd < 0 {
		authEnd = len(rest)
	}
	authority := rest[:authEnd]
	tail := rest[authEnd:]

	// Redact the userinfo password: user:pass@ -> user:REDACTED@.
	if at := strings.IndexByte(authority, '@'); at >= 0 {
		userinfo := authority[:at]
		if colon := strings.IndexByte(userinfo, ':'); colon >= 0 {
			authority = userinfo[:colon] + ":REDACTED@" + authority[at+1:]
		}
	}

	return prefix + authority + redactQueryTail(tail)
}

// redactQueryTail redacts password/pass/pgpassword query parameter values in
// everything after the authority (a path, a ?query, and/or #fragment).
func redactQueryTail(tail string) string {
	qStart := strings.IndexByte(tail, '?')
	if qStart < 0 {
		return tail
	}
	head := tail[:qStart+1]
	rest := tail[qStart+1:]
	var query, frag string
	if fragStart := strings.IndexByte(rest, '#'); fragStart < 0 {
		query, frag = rest, ""
	} else {
		query, frag = rest[:fragStart], rest[fragStart:]
	}
	return head + redactQueryParams(query) + frag
}

func isPostgresURLScheme(scheme string) bool {
	return strings.EqualFold(scheme, "postgres") || strings.EqualFold(scheme, "postgresql")
}

// redactQueryParams replaces the value of every password/pass/pgpassword query
// parameter with REDACTED, preserving parameter order and encoding.
func redactQueryParams(rawQuery string) string {
	pairs := strings.Split(rawQuery, "&")
	for i, pair := range pairs {
		key, _, ok := strings.Cut(pair, "=")
		if ok && isPasswordKey(key) {
			pairs[i] = key + "=REDACTED"
		}
	}
	return strings.Join(pairs, "&")
}

// redactKeywordDSN redacts password=... in a keyword/value DSN using a
// quote-aware scan: a single-quoted value may contain spaces and escaped
// \' or \\ sequences, so they are never split into separate pairs.
func redactKeywordDSN(dsn string) string {
	var out strings.Builder
	i := 0
	n := len(dsn)
	first := true
	for i < n {
		for i < n && isSpace(dsn[i]) {
			i++
		}
		if i >= n {
			break
		}
		if !first {
			out.WriteByte(' ')
		}
		first = false

		pairStart := i
		keyEnd := -1
		inQuote := false
		for i < n {
			ch := dsn[i]
			switch {
			case inQuote:
				if ch == '\\' && i+1 < n && (dsn[i+1] == '\'' || dsn[i+1] == '\\') {
					i += 2
					continue
				}
				if ch == '\'' {
					inQuote = false
				}
				i++
			case ch == '\'':
				inQuote = true
				i++
			case isSpace(ch):
				// Do not consume the separator: the outer loop skips it and
				// writes a single space between pairs.
				goto pairEnd
			case ch == '=' && keyEnd < 0:
				keyEnd = i
				i++
			default:
				i++
			}
		}
	pairEnd:
		pair := dsn[pairStart:i]
		if keyEnd >= 0 {
			key := pair[:keyEnd-pairStart]
			if isPasswordKey(key) {
				out.WriteString(key)
				out.WriteString("=REDACTED")
				continue
			}
		}
		out.WriteString(pair)
	}
	result := out.String()
	if result == "" {
		return dsn
	}
	return result
}

func isSpace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r'
}

func isPasswordKey(key string) bool {
	switch strings.ToLower(key) {
	case "password", "pass", "pgpassword":
		return true
	}
	return false
}
