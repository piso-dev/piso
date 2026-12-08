package coolify

import (
	"reflect"
	"testing"
)

func TestParsePortRange(t *testing.T) {
	for _, tc := range []struct {
		in     string
		lo, hi int
		ok     bool
	}{
		{"8000-8999", 8000, 8999, true},
		{"9000", 9000, 9000, true},
		{" 8000 - 8002 ", 8000, 8002, true},
		{"0-10", 0, 0, false},
		{"9000-8000", 0, 0, false},
		{"http", 0, 0, false},
		{"8000-", 0, 0, false},
	} {
		lo, hi, err := ParsePortRange(tc.in)
		if tc.ok {
			if err != nil || lo != tc.lo || hi != tc.hi {
				t.Fatalf("ParsePortRange(%q) = %d,%d,%v", tc.in, lo, hi, err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("ParsePortRange(%q) accepted an invalid range", tc.in)
		}
	}
}

func TestParsePortMappings(t *testing.T) {
	got := ParsePortMappings("8080:80, 9000:9000/tcp, bogus, :0, 7000")
	want := []PortMapping{{HostPort: 8080, ContainerPort: 80}, {HostPort: 9000, ContainerPort: 9000}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParsePortMappings = %+v, want %+v", got, want)
	}
}

func TestParsePortsExposes(t *testing.T) {
	got := ParsePortsExposes("8080, 9000, nope")
	want := []int{8080, 9000}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParsePortsExposes = %v, want %v", got, want)
	}
}

func TestFreePortRanges(t *testing.T) {
	got := FreePortRanges(8000, 8005, []int{8000, 8001, 8004})
	want := []string{"8002-8003", "8005"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FreePortRanges = %v, want %v", got, want)
	}
	// Nothing used: the whole range comes back as one.
	if got := FreePortRanges(9000, 9001, nil); !reflect.DeepEqual(got, []string{"9000-9001"}) {
		t.Fatalf("FreePortRanges empty = %v", got)
	}
	// All used: nothing free.
	if got := FreePortRanges(9000, 9001, []int{9000, 9001}); len(got) != 0 {
		t.Fatalf("FreePortRanges full = %v", got)
	}
}
