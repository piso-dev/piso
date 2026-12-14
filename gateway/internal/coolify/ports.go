package coolify

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Host-port helpers for the server summary. Coolify does not report free
// ports; the summary derives them from an operator-declared range minus the
// host ports the deployed resources publish.

// PortMapping is one published host-to-container port pair.
type PortMapping struct {
	HostPort      int
	ContainerPort int
}

var portSpecPattern = regexp.MustCompile(`^\s*(\d{1,5})(?:\s*-\s*(\d{1,5}))?\s*$`)

// ParsePortRange reads an operator-declared range such as "8000-8999" or
// "9000". A single port is a one-wide range.
func ParsePortRange(spec string) (int, int, error) {
	m := portSpecPattern.FindStringSubmatch(spec)
	if m == nil {
		return 0, 0, fmt.Errorf("port range must be a port or a low-high range")
	}
	lo, err := strconv.Atoi(m[1])
	if err != nil || lo < 1 || lo > 65535 {
		return 0, 0, fmt.Errorf("port range is out of bounds")
	}
	hi := lo
	if m[2] != "" {
		hi, err = strconv.Atoi(m[2])
		if err != nil || hi < lo || hi > 65535 {
			return 0, 0, fmt.Errorf("port range is out of bounds")
		}
	}
	return lo, hi, nil
}

// ParsePortMappings reads the published ports from a Coolify ports_mappings
// string. Entries are comma-separated "host:container" pairs, optionally with
// a trailing protocol.
func ParsePortMappings(mappings string) []PortMapping {
	out := []PortMapping{}
	for _, entry := range strings.Split(mappings, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if i := strings.IndexByte(entry, '/'); i >= 0 {
			entry = entry[:i]
		}
		parts := strings.SplitN(entry, ":", 2)
		if len(parts) != 2 {
			continue
		}
		host, herr := strconv.Atoi(strings.TrimSpace(parts[0]))
		container, cerr := strconv.Atoi(strings.TrimSpace(parts[1]))
		if herr != nil || cerr != nil || host < 1 || host > 65535 || container < 1 || container > 65535 {
			continue
		}
		out = append(out, PortMapping{HostPort: host, ContainerPort: container})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].HostPort < out[j].HostPort })
	return out
}

// ParsePortsExposes reads a container-port list such as "8080" or "8080,9000".
func ParsePortsExposes(exposes string) []int {
	out := []int{}
	for _, entry := range strings.Split(exposes, ",") {
		port, err := strconv.Atoi(strings.TrimSpace(entry))
		if err != nil || port < 1 || port > 65535 {
			continue
		}
		out = append(out, port)
	}
	sort.Ints(out)
	return out
}

// FreePortRanges subtracts the used ports from [lo, hi] and returns the
// remaining ports as compact ranges, for example ["8000-8079", "8101-8999"].
func FreePortRanges(lo, hi int, used []int) []string {
	taken := map[int]bool{}
	for _, p := range used {
		if p >= lo && p <= hi {
			taken[p] = true
		}
	}
	out := []string{}
	start := -1
	for p := lo; p <= hi; p++ {
		if taken[p] {
			if start >= 0 {
				out = append(out, portRange(start, p-1))
				start = -1
			}
			continue
		}
		if start < 0 {
			start = p
		}
	}
	if start >= 0 {
		out = append(out, portRange(start, hi))
	}
	return out
}

func portRange(lo, hi int) string {
	if lo == hi {
		return strconv.Itoa(lo)
	}
	return strconv.Itoa(lo) + "-" + strconv.Itoa(hi)
}
