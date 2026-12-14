package cloudflare

import "testing"

func TestApplyOps(t *testing.T) {
	live := []DNSRecord{
		{Type: "A", Name: "app.example.com", Content: "1.1.1.1", TTL: 1},
		{Type: "A", Name: "old.example.com", Content: "2.2.2.2", TTL: 1},
	}
	desired, err := ApplyOps(live, []Op{
		{Op: "set", Type: "A", Name: "app.example.com", Value: "9.9.9.9"},
		{Op: "add", Type: "TXT", Name: "app.example.com", Value: "hello"},
		{Op: "remove", Type: "A", Name: "old.example.com"},
	})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	got := map[string]string{}
	for _, r := range desired {
		got[r.Type+" "+r.Name] = r.Content
	}
	if got["A app.example.com"] != "9.9.9.9" || got["TXT app.example.com"] != "hello" {
		t.Fatalf("desired = %+v", desired)
	}
	if _, ok := got["A old.example.com"]; ok {
		t.Fatalf("removed record survived: %+v", desired)
	}
}

func TestApplyOpsErrors(t *testing.T) {
	live := []DNSRecord{{Type: "A", Name: "app.example.com", Content: "1.1.1.1", TTL: 1}}
	if _, err := ApplyOps(live, []Op{{Op: "remove", Type: "A", Name: "nope.example.com"}}); err == nil {
		t.Fatal("a remove that matches nothing was accepted")
	}
	if _, err := ApplyOps(live, []Op{{Op: "add", Type: "A", Name: "app.example.com", Value: "2.2.2.2"}}); err == nil {
		t.Fatal("an add over a different record was accepted")
	}
	if _, err := ApplyOps(live, []Op{{Op: "add", Type: "A", Name: "app.example.com", Value: "1.1.1.1"}}); err != nil {
		t.Fatalf("an exact duplicate add must be a no-op: %v", err)
	}
	if _, err := ApplyOps(live, []Op{{Op: "set", Type: "NS", Name: "example.com", Value: "ns1.example.com"}}); err == nil {
		t.Fatal("a managed NS record was accepted")
	}
	if _, err := ApplyOps(live, []Op{{Op: "bogus", Type: "A", Name: "x.example.com", Value: "1.1.1.1"}}); err == nil {
		t.Fatal("an unknown op was accepted")
	}
}
