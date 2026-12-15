package intercept

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"testing"
)

// sameTargets compares two target lists ignoring order.
func sameTargets(a, b []Target) bool {
	key := func(ts []Target) []string {
		out := make([]string, 0, len(ts))
		for _, t := range ts {
			out = append(out, fmt.Sprintf("%s|%s|%d", t.Kind, t.Host, t.Port))
		}
		sort.Strings(out)
		return out
	}
	return reflect.DeepEqual(key(a), key(b))
}

func TestExtractTargetsIgnoresHeaderValues(t *testing.T) {
	app := Target{TargetDomain, "app.example.com", 443}
	cases := []struct {
		name string
		cmd  string
		want []Target
	}{
		{"single-quoted X-Forwarded-For", `curl -sS -i -X POST "https://app.example.com/api/v1/x" -H 'X-Forwarded-For: 1.2.3.4' --data '{"a":1}'`, []Target{app}},
		{"double-quoted header", `curl -H "X-Real-IP: 10.0.0.1" https://app.example.com/`, []Target{app}},
		{"attached -H value", `curl -H'X-Forwarded-For:203.0.113.9' https://app.example.com/`, []Target{app}},
		{"bare header value", `curl -H X-Forwarded-For:203.0.113.9 https://app.example.com/`, []Target{app}},
		{"--header with a space", `curl --header 'Forwarded: for=198.51.100.7' https://app.example.com/`, []Target{app}},
		{"--header=", `wget --header='X-Forwarded-For: 198.51.100.7' https://app.example.com/`, []Target{app}},
		{"Origin URL", `curl -i https://app.example.com/api -H 'Origin: https://other.example'`, []Target{app}},
		{"--referer URL", `curl --referer https://other.example/page https://app.example.com/`, []Target{app}},
		{"several headers", `curl -H 'X-Forwarded-For: 1.2.3.4' -H 'Origin: https://evil.example' -H 'Accept: */*' https://app.example.com/`, []Target{app}},
		{"header name is case-insensitive", `curl -H 'x-forwarded-for: 198.51.100.8' https://app.example.com/`, []Target{app}},

		// Other headers are still scanned: Host can route the request.
		{"Host header stays a target", `curl -H 'Host: 192.168.1.1' https://app.example.com/`, []Target{app, {TargetIP, "192.168.1.1", 0}}},
		{"IP:port in another header stays a target", `curl -H 'User-Agent: Chrome/156.0.0.0:443' https://app.example.com/`, []Target{app, {TargetIP, "156.0.0.0", 443}}},

		// Real targets are still read.
		{"IP URL beside a header", `curl -H 'X-Forwarded-For: 1.2.3.4' http://203.0.113.7/`, []Target{{TargetIP, "203.0.113.7", 80}}},
		{"positional IP after a header", `nc -v -H 'X: y' 203.0.113.7 80`, []Target{{TargetIP, "203.0.113.7", 0}}},
		{"command substitution in a header", `curl -H "X: $(curl http://203.0.113.8/)" https://app.example.com/`, []Target{{TargetIP, "203.0.113.8", 80}, app}},
		{"backticks in a header", "curl -H \"X: `nc 203.0.113.9 1`\" https://app.example.com/", []Target{{TargetIP, "203.0.113.9", 0}, app}},
		{"separator after a header", `curl -H 'X: y' https://app.example.com/; nc 203.0.113.10 22`, []Target{app, {TargetIP, "203.0.113.10", 0}}},
		{"unterminated quote", `curl -H 'X-Forwarded-For: 203.0.113.11 https://app.example.com/`, []Target{{TargetIP, "203.0.113.11", 0}, app}},
		{"ldapsearch -H names the server", `ldapsearch -x -H ldap://203.0.113.12 -b dc=x`, []Target{{TargetIP, "203.0.113.12", 0}}},
		{"docker -H names the daemon", `docker -H tcp://203.0.113.13:2375 ps`, []Target{{TargetIP, "203.0.113.13", 2375}}},
		{"longer option is not --header", `sqlmap -u https://app.example.com/ --headers='X-Forwarded-For: 203.0.113.14'`, []Target{app, {TargetIP, "203.0.113.14", 0}}},
		{"-H inside a word", `echo a-H 'X: 203.0.113.15'`, []Target{{TargetIP, "203.0.113.15", 0}}},
	}
	for _, c := range cases {
		got := targetsOf("Bash", map[string]string{"command": c.cmd})
		if !sameTargets(got, c.want) {
			t.Errorf("%s: %q\n got %v\nwant %v", c.name, c.cmd, got, c.want)
		}
	}
}

func TestClassifyHTTPActionIgnoresHeaderValueHosts(t *testing.T) {
	cmd := `cd /workspace && B=https://staging.app.example && curl -sS -i -X POST "$B/api/v1/public/auth/sign-in-failed" ` +
		`-H 'Content-Type: application/json' -H 'X-Forwarded-For: 1.2.3.4' --data '{"email":"a@b.invalid"}' https://staging.app.example/x`
	input, _ := json.Marshal(map[string]string{"command": cmd})
	hosts, mutating := ClassifyHTTPAction("Bash", input, cmd, "")
	if !mutating {
		t.Fatalf("POST with --data should be mutating")
	}
	if want := []string{"staging.app.example"}; !reflect.DeepEqual(hosts, want) {
		t.Fatalf("hosts = %v, want %v (1.2.3.4 is a header value, not a host)", hosts, want)
	}

	origin := `curl -i -X POST https://staging.app.example/api -H 'Origin: https://other.example' -d x`
	input, _ = json.Marshal(map[string]string{"command": origin})
	hosts, _ = ClassifyHTTPAction("Bash", input, origin, "")
	if want := []string{"staging.app.example"}; !reflect.DeepEqual(hosts, want) {
		t.Fatalf("Origin hosts = %v, want %v", hosts, want)
	}
}

func TestMaskHeaderValuesLeavesOtherCommandsUnchanged(t *testing.T) {
	// No header option, or a -H whose argument is not a header line.
	for _, cmd := range []string{
		`nmap -sV 203.0.113.7`,
		`grep -H 10.0.0.5 access.log`,
		`ls -H /tmp`,
		`curl https://app.example.com/`,
	} {
		if masked := maskHeaderValues(cmd); masked != cmd {
			t.Errorf("%q changed to %q", cmd, masked)
		}
	}
}
