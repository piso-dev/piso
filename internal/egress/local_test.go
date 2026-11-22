package egress

import (
	"errors"
	"net"
	"strings"
	"testing"
)

// stubLookup mimics Docker's embedded DNS: fixed records, no surprises.
func stubLookup(records map[string][]net.IP) func(string) ([]net.IP, error) {
	return func(host string) ([]net.IP, error) {
		if ips, ok := records[host]; ok {
			return ips, nil
		}
		return nil, errors.New("no such host")
	}
}

func TestLocalRulesGeneratesExactAllowances(t *testing.T) {
	gateway := net.ParseIP("172.20.0.2")
	lookup := stubLookup(map[string][]net.IP{
		"gateway": {gateway},
		"redis":   {net.ParseIP("172.20.0.5")},
	})
	rules, err := LocalRules("redis:6379", "3000 4000", "172.20.0.2:8080", lookup)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(rules))
	for _, r := range rules {
		got = append(got, strings.Join(r, " "))
	}
	want := []string{
		"-A OUTPUT -p tcp -d 172.20.0.5 --dport 6379 -j ACCEPT",
		"-t nat -A OUTPUT -p tcp -d 172.20.0.5 --dport 6379 -j RETURN",
		"-A INPUT -p tcp --dport 3000 -j ACCEPT",
		"-A INPUT -p tcp --dport 4000 -j ACCEPT",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("rules:\n%s", strings.Join(got, "\n"))
	}
}

func TestLocalRulesRejectsUnsafeInput(t *testing.T) {
	lookup := stubLookup(map[string][]net.IP{
		"gateway": {net.ParseIP("172.20.0.2")},
		"public":  {net.ParseIP("93.184.216.34")},
		"v6":      {net.ParseIP("fd00::5")},
		"multi":   {net.ParseIP("172.20.0.5"), net.ParseIP("93.184.216.34")},
	})
	for name, env := range map[string][3]string{
		"public destination":           {"public:443", "", "172.20.0.2:8080"},
		"mixed-resolution destination": {"multi:443", "", "172.20.0.2:8080"},
		"ipv6 destination":             {"v6:443", "", "172.20.0.2:8080"},
		"gateway bypass":               {"gateway:8080", "", "172.20.0.2:8080"},
		"adapter port":                 {"redis:15001", "", "172.20.0.2:8080"},
		"bad port":                     {"redis:0", "", "172.20.0.2:8080"},
		"port range":                   {"redis:6000-7000", "", "172.20.0.2:8080"},
		"missing port":                 {"redis", "", "172.20.0.2:8080"},
		"unresolvable":                 {"ghost:6379", "", "172.20.0.2:8080"},
		"invalid inbound":              {"", ":x", "172.20.0.2:8080"},
		"reserved inbound":             {"", "15001", "172.20.0.2:8080"},
	} {
		if _, err := LocalRules(env[0], env[1], env[2], lookup); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}
