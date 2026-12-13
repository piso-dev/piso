package mcp

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	"piso/gateway/internal/coolify"
	"piso/gateway/internal/observability"
	"piso/gateway/internal/store"
)

// Host metrics are read from VictoriaMetrics through the Grafana connection's
// metrics datasource. Every series carries the Coolify server UUID in the
// coolify_server label, which is the only reliable join key: the host label is
// a display name and is "localhost" for the main server, so a name join would
// miss it.
//
// The selector does not filter on job. The live label is "integrations/unix",
// not the "prometheus.scrape.all" the exporter documents, and a wrong job
// filter returns zero series -- which is indistinguishable from an exporter
// that is not scraped. This was confirmed against the live store.
//
// Two series carry the host addresses. The private one is a fact about the host
// (the wireguard interface). The public one is a sidecar's external lookup, and
// it has no interface label because the address is on no local interface; when
// the lookup fails the series is dropped rather than written empty.
const hostMetricsSelector = `host_interface_ip_info{interface="wg0",family="ipv4",coolify_server=~".+"} or host_public_ip_info{family="ipv4",coolify_server=~".+"} or host_docker_published_port{coolify_server=~".+"} or host_listening_port{coolify_server=~".+",proto="tcp"} or host_free_port_range{proto="tcp",coolify_server=~".+"}`

// hostMetricsAllocatableMax bounds the allocatable band. The exporter also
// reports the ephemeral range above 60000 as free; those ports are not for
// allocation, so a block that starts at or above this bound is dropped and a
// block that straddles it is clamped.
const hostMetricsAllocatableMax = 60000

// hostMetrics is the per-server host view. A server the metrics do not mention
// is absent from the result, so a caller can tell "no scrape" from "no ports".
// UsedPorts carries host ports only; the caller fills container port and
// resource from the Coolify application mappings.
type hostMetrics struct {
	WireguardIP string
	// PublicIP is the host's public IPv4, read from host_public_ip_info (an
	// external lookup) rather than from a local interface. It is the DNS target.
	PublicIP string
	// Range is the band the free blocks span, for example "1024-32767". It is
	// empty when the exporter reported no allocatable block.
	Range      string
	FreeRanges []string
	UsedPorts  []coolifyUsedPort
}

type hostPortBlock struct {
	lo int
	hi int
}

// hostMetricsAccumulator collects the series of one server before they are
// sorted and rendered.
type hostMetricsAccumulator struct {
	wireguardIP string
	publicIP    string
	free        []hostPortBlock
	used        map[int]bool
}

// fetchHostMetrics reads the public and wireguard IPs, the free port blocks,
// and the used host ports of the given servers, keyed by Coolify server UUID.
// It reads every series family once for all the servers in one instant query
// and returns a map that holds only the servers that appeared in the metrics.
func fetchHostMetrics(ctx context.Context, s *observability.Session, servers []coolify.Server) (map[string]hostMetrics, error) {
	wanted := make(map[string]bool, len(servers))
	for _, srv := range servers {
		if id := strings.TrimSpace(srv.UUID); id != "" {
			wanted[id] = true
		}
	}
	if len(wanted) == 0 {
		return map[string]hostMetrics{}, nil
	}
	now := time.Now()
	result, err := s.MetricsQuery(ctx, hostMetricsSelector, now, now, 0, true)
	if err != nil {
		return nil, err
	}
	return parseHostMetrics(result, wanted), nil
}

// parseHostMetrics turns one instant query into the per-server view. It is the
// testable half of fetchHostMetrics. The caller has already established which
// servers it asked about; a series for any other server is ignored.
func parseHostMetrics(result observability.MetricResult, wanted map[string]bool) map[string]hostMetrics {
	accumulators := map[string]*hostMetricsAccumulator{}
	get := func(id string) *hostMetricsAccumulator {
		a, ok := accumulators[id]
		if !ok {
			a = &hostMetricsAccumulator{used: map[int]bool{}}
			accumulators[id] = a
		}
		return a
	}
	for _, series := range result.Series {
		id := strings.TrimSpace(series.Labels["coolify_server"])
		if !wanted[id] {
			continue
		}
		switch series.Labels["__name__"] {
		case "host_interface_ip_info":
			// The private wireguard address, the address a compose writes.
			if a := get(id); a.wireguardIP == "" && series.Labels["interface"] == "wg0" {
				a.wireguardIP = strings.TrimSpace(series.Labels["addr"])
			}
		case "host_public_ip_info":
			// The public address, reported by an external lookup. It has no
			// interface label: the address is on no local interface. The sidecar
			// drops the series when the lookup fails, so an absent series is the
			// failure signal; a private address is still rejected, because a
			// misconfigured lookup endpoint must never become a DNS target.
			addr := strings.TrimSpace(series.Labels["addr"])
			if coolify.IsPublicIPv4(addr) {
				a := get(id)
				if a.publicIP == "" || addr < a.publicIP {
					a.publicIP = addr
				}
			}
		case "host_free_port_range":
			lo, hi, ok := parseHostPortRange(series.Labels["start"], series.Labels["end"])
			if !ok || lo >= hostMetricsAllocatableMax {
				continue
			}
			if hi >= hostMetricsAllocatableMax {
				hi = hostMetricsAllocatableMax - 1
			}
			a := get(id)
			a.free = append(a.free, hostPortBlock{lo: lo, hi: hi})
		case "host_listening_port", "host_docker_published_port":
			// The free range is per protocol, and the exporter computes it for
			// TCP. A UDP listener does not take a TCP port, so it is not used.
			if series.Labels["proto"] != "tcp" {
				continue
			}
			port, err := strconv.Atoi(strings.TrimSpace(series.Labels["port"]))
			if err != nil || port <= 0 {
				continue
			}
			get(id).used[port] = true
		}
	}
	out := make(map[string]hostMetrics, len(accumulators))
	for id, a := range accumulators {
		out[id] = a.view()
	}
	return out
}

// view sorts the free blocks, merges the contiguous ones, and reports the used
// host ports that fall inside the band the blocks span. A used port outside the
// band (ssh, dns, the wireguard port) is not a candidate for allocation and is
// not reported. The band is the free set the exporter computed, so free and
// used cannot disagree about a port.
func (a *hostMetricsAccumulator) view() hostMetrics {
	sort.Slice(a.free, func(i, j int) bool { return a.free[i].lo < a.free[j].lo })
	blocks := make([]hostPortBlock, 0, len(a.free))
	for _, b := range a.free {
		if n := len(blocks); n > 0 && b.lo <= blocks[n-1].hi+1 {
			if b.hi > blocks[n-1].hi {
				blocks[n-1].hi = b.hi
			}
			continue
		}
		blocks = append(blocks, b)
	}
	m := hostMetrics{WireguardIP: a.wireguardIP, PublicIP: a.publicIP, FreeRanges: []string{}, UsedPorts: []coolifyUsedPort{}}
	bandLo, bandHi := 0, 0
	for _, b := range blocks {
		m.FreeRanges = append(m.FreeRanges, formatHostPortRange(b.lo, b.hi))
		if bandLo == 0 || b.lo < bandLo {
			bandLo = b.lo
		}
		if b.hi > bandHi {
			bandHi = b.hi
		}
	}
	if bandHi != 0 {
		m.Range = formatHostPortRange(bandLo, bandHi)
	}
	ports := make([]int, 0, len(a.used))
	for p := range a.used {
		if bandHi != 0 && (p < bandLo || p > bandHi) {
			continue
		}
		ports = append(ports, p)
	}
	sort.Ints(ports)
	for _, p := range ports {
		m.UsedPorts = append(m.UsedPorts, coolifyUsedPort{HostPort: p})
	}
	return m
}

// parseHostPortRange reads the start and end labels of one free block.
func parseHostPortRange(start, end string) (int, int, bool) {
	lo, err := strconv.Atoi(strings.TrimSpace(start))
	if err != nil || lo < 1 || lo > 65535 {
		return 0, 0, false
	}
	hi, err := strconv.Atoi(strings.TrimSpace(end))
	if err != nil || hi < lo || hi > 65535 {
		return 0, 0, false
	}
	return lo, hi, true
}

// formatHostPortRange renders a free block the way the Coolify port ranges are
// rendered, so the two are interchangeable to a reader.
func formatHostPortRange(lo, hi int) string {
	if lo == hi {
		return strconv.Itoa(lo)
	}
	return strconv.Itoa(lo) + "-" + strconv.Itoa(hi)
}

// bestEffortGrafanaSession resolves the single Grafana connection assigned to
// the worker. It is deliberately not an error when there is none or more than
// one: host metrics are an enhancement, and a missing or ambiguous metrics
// connection must degrade the server summary, not fail it. The returned string
// explains why no session was opened.
func (h *Handler) bestEffortGrafanaSession(caller store.WorkerRec) (*observability.Session, store.SecretRec, string) {
	conns := h.observabilityConnections(caller, observability.ProviderGrafana)
	switch len(conns) {
	case 0:
		return nil, store.SecretRec{}, "no Grafana connection is assigned to this worker"
	case 1:
		rec := conns[0]
		session, err := observability.Open(h.ObservabilityHTTPClient, *rec.Observability, rec.Value, h.Now)
		if err != nil {
			return nil, rec, "the Grafana connection could not be opened: " + err.Error()
		}
		return session, rec, ""
	default:
		return nil, store.SecretRec{}, "more than one Grafana connection is assigned to this worker; host metrics are skipped"
	}
}
