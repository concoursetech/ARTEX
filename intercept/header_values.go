package intercept

import "strings"

// headerValueOptions are the HTTP-client options whose argument is a header
// value sent to the server, never an address the client connects to: curl's
// and wget's -H/--header and --referer. Short -e is left out because echo, sed,
// grep and nc give it other meanings.
var headerValueOptions = []string{"--header", "--referer", "-H"}

// maskHeaderValues blanks the literal argument of each header option in a shell
// command so that the target scan does not read an address in a header (for
// example X-Forwarded-For: 1.2.3.4 or Origin: https://other.example) as a
// target. The result is only scanned, never run.
//
// An argument that the shell could expand or that could end the command
// ($, `, ;, |, &, <, >, a newline, or an unterminated quote) is left as it is,
// so a command substitution inside a header value is still scanned. Only the
// header argument is blanked: an address after it is still read.
func maskHeaderValues(cmd string) string {
	if !strings.Contains(cmd, "-H") && !strings.Contains(cmd, "--header") && !strings.Contains(cmd, "--referer") {
		return cmd
	}
	b := []byte(cmd)
	for i := 0; i < len(b); i++ {
		if i > 0 && !isShellSpace(b[i-1]) {
			continue
		}
		opt := matchHeaderOption(cmd[i:])
		if opt == "" {
			continue
		}
		j := i + len(opt)
		switch {
		case j < len(b) && b[j] == '=' && opt != "-H":
			j++
		case strings.HasPrefix(opt, "--") && j < len(b) && !isShellSpace(b[j]):
			continue // a longer option such as --headers or --referer-policy
		case opt == "-H" && j < len(b) && !isShellSpace(b[j]):
			// -Hvalue: the value is attached to the option.
		default:
			for j < len(b) && isShellSpace(b[j]) && b[j] != '\n' {
				j++
			}
		}
		end, literal := shellWordEnd(cmd, j)
		if !literal {
			continue
		}
		if opt != "--referer" && !isMaskedHeader(unquoteWord(cmd[j:end])) {
			// Any other header stays scanned: Host can route the request, and
			// ldapsearch -H ldap://host or docker -H tcp://host names a server.
			continue
		}
		for k := j; k < end; k++ {
			b[k] = ' '
		}
		i = end - 1
	}
	return string(b)
}

// matchHeaderOption returns the header option that s starts with, or "".
func matchHeaderOption(s string) string {
	for _, opt := range headerValueOptions {
		if strings.HasPrefix(s, opt) {
			return opt
		}
	}
	return ""
}

func isShellSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' }

// maskedHeaders are the request headers whose value describes the client or
// the page it came from, never where the request goes: the forwarded-client
// address headers, Origin and Referer. Host is not here: it can route the
// request to another virtual host. Names are lower case.
var maskedHeaders = map[string]bool{
	"x-forwarded-for":     true,
	"x-forwarded-host":    true,
	"forwarded":           true,
	"x-real-ip":           true,
	"x-client-ip":         true,
	"x-remote-ip":         true,
	"x-remote-addr":       true,
	"x-originating-ip":    true,
	"x-cluster-client-ip": true,
	"true-client-ip":      true,
	"cf-connecting-ip":    true,
	"fastly-client-ip":    true,
	"origin":              true,
	"referer":             true,
}

// isMaskedHeader reports whether v is a header line ("Name: value") whose name
// is in maskedHeaders. "ldap://1.2.3.4" and "Host: 10.0.0.1" are not.
func isMaskedHeader(v string) bool {
	colon := strings.IndexByte(v, ':')
	if colon <= 0 || strings.HasPrefix(v[colon:], "://") {
		return false
	}
	return maskedHeaders[strings.ToLower(strings.TrimSpace(v[:colon]))]
}

// unquoteWord strips the surrounding quotes of a word shellWordEnd accepted.
func unquoteWord(w string) string {
	if len(w) >= 2 && (w[0] == '\'' || w[0] == '"') && w[len(w)-1] == w[0] {
		return w[1 : len(w)-1]
	}
	return w
}

// shellWordEnd returns the end of the shell word that starts at i and whether
// the word is a plain literal: single-quoted, or double-quoted or bare with no
// character the shell expands or treats as a command separator.
func shellWordEnd(s string, i int) (int, bool) {
	if i >= len(s) || isShellSpace(s[i]) {
		return i, false
	}
	switch s[i] {
	case '\'':
		end := strings.IndexByte(s[i+1:], '\'')
		if end < 0 {
			return i, false
		}
		return i + 1 + end + 1, true
	case '"':
		for k := i + 1; k < len(s); k++ {
			switch s[k] {
			case '\\':
				k++
			case '$', '`':
				return i, false
			case '"':
				return k + 1, true
			}
		}
		return i, false
	}
	for k := i; k < len(s); k++ {
		switch s[k] {
		case ' ', '\t', '\n':
			return k, true
		case '$', '`', ';', '|', '&', '<', '>', '(', ')', '\'', '"', '\\':
			return i, false
		}
	}
	return len(s), true
}
