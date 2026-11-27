package egress

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

// LocalRules resolves exact host:port destinations once on sidecar startup.
// Only RFC1918 IPv4 targets are allowed. No CIDRs, protocols or arbitrary
// iptables arguments are accepted. Restart the sidecar if a peer changes IP.
func LocalRules(destinations, inbound, gateway string, lookup func(string) ([]net.IP, error)) ([][]string, error) {
	var rules [][]string
	port := func(raw string) (string, error) {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 65535 || n == 15001 {
			return "", fmt.Errorf("invalid or reserved TCP port")
		}
		return strconv.Itoa(n), nil
	}
	gatewayHost, _, err := net.SplitHostPort(gateway)
	if err != nil {
		return nil, fmt.Errorf("invalid gateway address")
	}
	// An IP gateway (what the entrypoint passes after resolving) needs no DNS.
	resolve := func(host string) ([]net.IP, error) {
		if ip := net.ParseIP(host); ip != nil {
			return []net.IP{ip}, nil
		}
		return lookup(host)
	}
	gatewayIPs, err := resolve(gatewayHost)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve gateway")
	}
	for _, target := range strings.Fields(destinations) {
		host, raw, err := net.SplitHostPort(target)
		if err != nil {
			return nil, fmt.Errorf("local destinations must be space-separated host:port pairs")
		}
		p, err := port(raw)
		if err != nil {
			return nil, err
		}
		ips, err := lookup(host)
		if err != nil || len(ips) == 0 {
			return nil, fmt.Errorf("cannot resolve local destination %q", host)
		}
		for _, ip := range ips {
			if ip.To4() == nil || !ip.IsPrivate() {
				return nil, fmt.Errorf("local destination %q must resolve only to private IPv4 addresses, got %s", host, ip)
			}
			for _, g := range gatewayIPs {
				if ip.Equal(g) {
					return nil, fmt.Errorf("gateway cannot be a local bypass destination")
				}
			}
			dst := ip.String()
			rules = append(rules, []string{"-A", "OUTPUT", "-p", "tcp", "-d", dst, "--dport", p, "-j", "ACCEPT"}, []string{"-t", "nat", "-A", "OUTPUT", "-p", "tcp", "-d", dst, "--dport", p, "-j", "RETURN"})
		}
	}
	for _, raw := range strings.Fields(inbound) {
		p, err := port(raw)
		if err != nil {
			return nil, err
		}
		rules = append(rules, []string{"-A", "INPUT", "-p", "tcp", "--dport", p, "-j", "ACCEPT"})
	}
	return rules, nil
}
