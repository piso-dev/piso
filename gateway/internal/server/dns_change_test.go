package server

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"piso/gateway/internal/namecheap"
	"piso/gateway/internal/store"
)

// fakeNamecheap is a stateful stand-in for the two API commands this adapter
// uses. It remembers what setHosts wrote, so the client's read-back
// verification is exercised against a zone that actually changed.
type fakeNamecheap struct {
	mu       sync.Mutex
	records  []namecheap.Record
	writes   int
	apiKey   string
	backdoor []namecheap.Record // set to simulate a zone changed behind the gateway
}

func newFakeNamecheap(records ...namecheap.Record) *fakeNamecheap {
	return &fakeNamecheap{records: records, apiKey: "test-real-key"}
}

func (f *fakeNamecheap) live() []namecheap.Record {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]namecheap.Record(nil), f.records...)
}

func (f *fakeNamecheap) revision() string { return namecheap.Revision(f.live()) }

func (f *fakeNamecheap) transport() namecheapTestTransport {
	return func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		form, err := url.ParseQuery(string(body))
		if err != nil {
			return nil, err
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if form.Get("ApiKey") != f.apiKey {
			return ncXML(`<ApiResponse Status="ERROR" xmlns="http://api.namecheap.com/xml.response"><Errors><Error Number="1011102">API key is invalid</Error></Errors></ApiResponse>`), nil
		}
		if form.Get("Command") != "namecheap.domains.dns.setHosts" {
			return ncXML(hostsXML(f.records)), nil
		}
		f.writes++
		records := []namecheap.Record{}
		for i := 1; ; i++ {
			name := form.Get(fmt.Sprintf("HostName%d", i))
			if name == "" {
				break
			}
			rec := namecheap.Record{Name: name, Type: form.Get(fmt.Sprintf("RecordType%d", i)), Address: form.Get(fmt.Sprintf("Address%d", i))}
			rec.TTL, _ = strconv.Atoi(form.Get(fmt.Sprintf("TTL%d", i)))
			if pref := form.Get(fmt.Sprintf("MXPref%d", i)); pref != "" {
				rec.MXPref, _ = strconv.Atoi(pref)
			}
			records = append(records, rec)
		}
		f.records = records
		return ncXML(`<ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response"><Errors /><CommandResponse Type="namecheap.domains.dns.setHosts"><DomainDNSSetHostsResult Domain="example.com" IsSuccess="true" /></CommandResponse></ApiResponse>`), nil
	}
}

func ncXML(body string) *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/xml"}}}
}

func hostsXML(records []namecheap.Record) string {
	var b strings.Builder
	b.WriteString(`<ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response"><Errors /><CommandResponse Type="namecheap.domains.dns.getHosts"><DomainDNSGetHostsResult Domain="example.com" IsUsingOurDNS="true">`)
	for i, r := range records {
		ttl := r.TTL
		if ttl == 0 {
			ttl = namecheap.DefaultTTL
		}
		pref := r.MXPref
		if pref == 0 {
			pref = namecheap.DefaultMXPref
		}
		fmt.Fprintf(&b, `<Host HostId="%d" Name="%s" Type="%s" Address="%s" MXPref="%d" TTL="%d" />`, i+1, r.Name, r.Type, r.Address, pref, ttl)
	}
	b.WriteString(`</DomainDNSGetHostsResult></CommandResponse></ApiResponse>`)
	return b.String()
}

// dnsProposalForTest proposes the live set plus one record, the shape a worker's
// namecheap_dns_propose produces.
func dnsProposalForTest(t *testing.T, s *Server, connID string, live []namecheap.Record, want []namecheap.Record) store.DNSChangeRec {
	t.Helper()
	r, _, err := s.Store.ProposeDNSChange(
		store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"},
		"req-1", connID, "example.com", namecheap.Revision(live), want, namecheap.Changes(live, want), "Point www at the new host",
	)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestDNSChangeApprovalWritesAndVerifies(t *testing.T) {
	s := testServer(t)
	conn := saveNamecheapForTest(t, s)
	fake := newFakeNamecheap(namecheap.Record{Name: "@", Type: "A", Address: "203.0.113.1", TTL: 1800})
	s.HTTP = &http.Client{Transport: fake.transport()}
	live := fake.live()
	want := append(append([]namecheap.Record(nil), live...), namecheap.Record{Name: "www", Type: "CNAME", Address: "example.com.", TTL: 3600})
	r := dnsProposalForTest(t, s, conn.ID, live, want)
	if r.Status != "proposed" || fake.writes != 0 {
		t.Fatalf("proposal wrote or had the wrong state: %+v", r)
	}
	h := s.ControlHandler()
	listed := doJSON(t, h, "GET", "/api/v1/namecheap/dns-changes", nil)
	if !strings.Contains(listed.Body.String(), r.ID) || !strings.Contains(listed.Body.String(), "add") {
		t.Fatalf("proposal or diff absent: %s", listed.Body.String())
	}
	if strings.Contains(listed.Body.String(), "test-real-key") {
		t.Fatal("API key leaked")
	}
	url := "/api/v1/namecheap/dns-changes/" + r.ID
	if stale := doJSON(t, h, "POST", url+"/approve", map[string]any{"expectedRevision": 99}); stale.Code != 409 || fake.writes != 0 {
		t.Fatal("stale approval executed")
	}
	ok := doJSON(t, h, "POST", url+"/approve", map[string]any{"expectedRevision": r.Revision})
	if ok.Code != 200 || fake.writes != 1 || !strings.Contains(ok.Body.String(), `"status":"applied"`) {
		t.Fatalf("approval failed: %d %s", ok.Code, ok.Body.String())
	}
	if got := fake.live(); namecheap.Revision(got) != namecheap.Revision(want) {
		t.Fatalf("zone does not match the approved set: %+v", got)
	}
	// A second approval of an applied change is a no-op, not a second write.
	if again := doJSON(t, h, "POST", url+"/approve", map[string]any{"expectedRevision": 1}); again.Code != 409 || fake.writes != 1 {
		t.Fatal("replayed approval wrote again")
	}
	// The worker listener never carries the decision routes.
	for _, method := range []string{"GET", "POST"} {
		if w := doJSON(t, s.WorkerHandler(), method, url+"/approve", map[string]any{"expectedRevision": 1}); w.Code != 404 {
			t.Fatalf("worker endpoint exposed: %d", w.Code)
		}
	}
}

func TestDNSChangeRefusesADriftedZone(t *testing.T) {
	s := testServer(t)
	conn := saveNamecheapForTest(t, s)
	fake := newFakeNamecheap(namecheap.Record{Name: "@", Type: "A", Address: "203.0.113.1", TTL: 1800})
	s.HTTP = &http.Client{Transport: fake.transport()}
	live := fake.live()
	want := append(append([]namecheap.Record(nil), live...), namecheap.Record{Name: "www", Type: "CNAME", Address: "example.com.", TTL: 3600})
	r := dnsProposalForTest(t, s, conn.ID, live, want)
	// Someone else edits the zone between the proposal and the approval.
	fake.mu.Lock()
	fake.records = []namecheap.Record{{Name: "@", Type: "A", Address: "198.51.100.9", TTL: 1800}}
	fake.mu.Unlock()
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/namecheap/dns-changes/"+r.ID+"/approve", map[string]any{"expectedRevision": r.Revision})
	if w.Code != 502 || fake.writes != 0 {
		t.Fatalf("drifted zone was written: %d %s", w.Code, w.Body.String())
	}
	row, _ := s.Store.DNSChange(r.ID)
	if row.Status != "failed" || row.Retryable {
		t.Fatalf("a drifted zone must not be retryable from the same base: %+v", row)
	}
	if !strings.Contains(row.Error, "changed since") {
		t.Fatalf("drift not explained: %q", row.Error)
	}
}

func TestDNSChangeRevalidatesTheConnection(t *testing.T) {
	for _, change := range []string{"scope", "revoked", "worker-offline"} {
		t.Run(change, func(t *testing.T) {
			s := testServer(t)
			conn := saveNamecheapForTest(t, s)
			fake := newFakeNamecheap(namecheap.Record{Name: "@", Type: "A", Address: "203.0.113.1", TTL: 1800})
			s.HTTP = &http.Client{Transport: fake.transport()}
			live := fake.live()
			want := append(append([]namecheap.Record(nil), live...), namecheap.Record{Name: "www", Type: "CNAME", Address: "example.com.", TTL: 3600})
			r := dnsProposalForTest(t, s, conn.ID, live, want)
			switch change {
			case "scope":
				rec, _ := s.Store.SecretByID(conn.ID)
				rec.Workers = []string{"other"}
				if err := s.Store.ReplaceSecret(rec); err != nil {
					t.Fatal(err)
				}
			case "revoked":
				rec, _ := s.Store.SecretByID(conn.ID)
				rec.Revoked = true
				if err := s.Store.ReplaceSecret(rec); err != nil {
					t.Fatal(err)
				}
			case "worker-offline":
				if _, err := s.Store.UpsertWorker(store.WorkerRec{Name: "piso-worker-demo", Slug: "demo", InternetDisabled: true}); err != nil {
					t.Fatal(err)
				}
			}
			w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/namecheap/dns-changes/"+r.ID+"/approve", map[string]any{"expectedRevision": r.Revision})
			if w.Code != 409 || fake.writes != 0 {
				t.Fatalf("changed connection executed: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestDNSChangeReject(t *testing.T) {
	s := testServer(t)
	conn := saveNamecheapForTest(t, s)
	fake := newFakeNamecheap(namecheap.Record{Name: "@", Type: "A", Address: "203.0.113.1", TTL: 1800})
	s.HTTP = &http.Client{Transport: fake.transport()}
	live := fake.live()
	r := dnsProposalForTest(t, s, conn.ID, live, append(append([]namecheap.Record(nil), live...), namecheap.Record{Name: "www", Type: "CNAME", Address: "example.com."}))
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/namecheap/dns-changes/"+r.ID+"/reject", map[string]any{"expectedRevision": r.Revision})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"rejected"`) || fake.writes != 0 {
		t.Fatalf("reject failed: %d %s", w.Code, w.Body.String())
	}
}
