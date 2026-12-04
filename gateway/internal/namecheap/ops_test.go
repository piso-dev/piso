package namecheap

import "testing"

func rc(name, typ, addr string, mxPref, ttl int) Record {
	return Record{Name: name, Type: typ, Address: addr, MXPref: mxPref, TTL: ttl}
}

func mustApply(t *testing.T, live []Record, ops ...Op) []Record {
	t.Helper()
	out, _, err := ApplyOps(live, ops)
	if err != nil {
		t.Fatalf("ApplyOps: %v", err)
	}
	return out
}

func containing(records []Record, want Record) bool {
	for _, r := range records {
		if canonical(r) == canonical(want) {
			return true
		}
	}
	return false
}

func TestApplyOpsAddPreservesUntouched(t *testing.T) {
	live := []Record{rc("@", "A", "203.0.113.1", 10, 1800)}
	out := mustApply(t, live, Op{Op: "add", Name: "www", Type: "CNAME", Address: "example.com.", TTL: 3600})
	if len(out) != 2 || !containing(out, live[0]) || !containing(out, rc("www", "CNAME", "example.com.", 0, 3600)) {
		t.Fatalf("unexpected result: %+v", out)
	}
}

func TestApplyOpsAddDuplicateIsANoOp(t *testing.T) {
	live := []Record{rc("@", "A", "203.0.113.1", 10, 1800)}
	out := mustApply(t, live, Op{Op: "add", Name: "@", Type: "A", Address: "203.0.113.1", TTL: 1800})
	if len(out) != 1 {
		t.Fatalf("duplicate add changed the set: %+v", out)
	}
}

func TestApplyOpsAddSecondSingletonIsRefused(t *testing.T) {
	live := []Record{rc("www", "CNAME", "example.com.", 0, 1800)}
	if _, _, err := ApplyOps(live, []Op{{Op: "add", Name: "www", Type: "CNAME", Address: "other.example.com."}}); err == nil {
		t.Fatal("a second CNAME at one name was accepted")
	}
}

func TestApplyOpsAddAllowsMultipleMultiValued(t *testing.T) {
	live := []Record{rc("@", "MX", "mx1.example.com.", 10, 1800)}
	out := mustApply(t, live, Op{Op: "add", Name: "@", Type: "MX", Address: "mx2.example.com.", MXPref: 20})
	if len(out) != 2 {
		t.Fatalf("second MX was not added: %+v", out)
	}
}

func TestApplyOpsSetReplacesAllValues(t *testing.T) {
	live := []Record{
		rc("@", "MX", "mx1.example.com.", 10, 1800),
		rc("@", "MX", "mx2.example.com.", 20, 1800),
		rc("@", "A", "203.0.113.1", 10, 1800),
	}
	out := mustApply(t, live,
		Op{Op: "set", Name: "@", Type: "MX", Address: "mx3.example.com.", MXPref: 5},
		Op{Op: "set", Name: "@", Type: "MX", Address: "mx4.example.com.", MXPref: 10},
	)
	if len(out) != 3 {
		t.Fatalf("want the A plus two new MX, got %+v", out)
	}
	if containing(out, rc("@", "MX", "mx1.example.com.", 10, 1800)) || containing(out, rc("@", "MX", "mx2.example.com.", 20, 1800)) {
		t.Fatalf("set did not replace the old values: %+v", out)
	}
	if !containing(out, rc("@", "A", "203.0.113.1", 10, 1800)) {
		t.Fatalf("set dropped a record it did not name: %+v", out)
	}
}

func TestApplyOpsSetSingletonWithTwoValuesIsRefused(t *testing.T) {
	if _, _, err := ApplyOps(nil, []Op{
		{Op: "set", Name: "www", Type: "CNAME", Address: "a.example.com."},
		{Op: "set", Name: "www", Type: "CNAME", Address: "b.example.com."},
	}); err == nil {
		t.Fatal("two CNAMEs in one set were accepted")
	}
}

func TestApplyOpsRemoveMatchesAndReportsAnEmptyMatch(t *testing.T) {
	live := []Record{
		rc("www", "CNAME", "a.example.com.", 0, 1800),
		rc("api", "A", "203.0.113.1", 10, 1800),
		rc("api", "A", "203.0.113.2", 10, 1800),
	}
	out := mustApply(t, live, Op{Op: "remove", Name: "api", Type: "A", Address: "203.0.113.1"})
	if len(out) != 2 || containing(out, rc("api", "A", "203.0.113.1", 10, 1800)) {
		t.Fatalf("remove did not drop the named record: %+v", out)
	}
	out = mustApply(t, out, Op{Op: "remove", Name: "api", Type: "A"})
	if len(out) != 1 {
		t.Fatalf("remove without an address should clear the name and type: %+v", out)
	}
	if _, _, err := ApplyOps(live, []Op{{Op: "remove", Name: "nope", Type: "A"}}); err == nil {
		t.Fatal("a remove that matched nothing was accepted")
	}
}

func TestApplyOpsRejectsBadInput(t *testing.T) {
	live := []Record{rc("@", "A", "203.0.113.1", 10, 1800)}
	cases := map[string][]Op{
		"no ops":          {},
		"bad op":          {{Op: "move", Name: "@", Type: "A", Address: "1.2.3.4"}},
		"missing name":    {{Op: "add", Type: "A", Address: "1.2.3.4"}},
		"missing type":    {{Op: "add", Name: "x", Address: "1.2.3.4"}},
		"missing address": {{Op: "add", Name: "x", Type: "A"}},
		"unknown type":    {{Op: "add", Name: "x", Type: "BOGUS", Address: "1.2.3.4"}},
	}
	for name, ops := range cases {
		if _, _, err := ApplyOps(live, ops); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
}
