package main

import "testing"

func TestHardenRole(t *testing.T) {
	cases := []struct {
		name    string
		gateway bool
		names   []string
		want    string
	}{
		{"standalone identity, no containers", true, nil, "gateway"},
		{"gateway container", false, []string{"piso-gateway"}, "gateway"},
		{"worker container", false, []string{"piso-worker-ship"}, "worker"},
		{"gateway and worker", false, []string{"piso-gateway", "piso-worker-ship"}, "gateway+worker"},
		{"standalone identity plus a worker", true, []string{"piso-worker-ship"}, "gateway+worker"},
		{"unrecognised containers", false, []string{"caddy", "server", "postgres"}, "auto"},
		{"empty names", false, []string{}, "auto"},
	}
	for _, c := range cases {
		if got := hardenRole(c.gateway, c.names); got != c.want {
			t.Errorf("%s: hardenRole(%v, %v) = %q, want %q", c.name, c.gateway, c.names, got, c.want)
		}
	}
}
