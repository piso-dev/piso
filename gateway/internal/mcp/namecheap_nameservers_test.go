package mcp

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"piso/gateway/internal/namecheap"
	"piso/gateway/internal/store"
)

const ncGetListReply = `<?xml version="1.0"?><ApiResponse Status="OK"><Errors/><CommandResponse Type="x"><DomainDNSGetListResult Domain="example.com" IsUsingOurDNS="false"><Nameserver>ns1.old.com</Nameserver><Nameserver>ns2.old.com</Nameserver></DomainDNSGetListResult></CommandResponse></ApiResponse>`

func TestNamecheapNameserverToolsRegistered(t *testing.T) {
	h := New(activityStore(t), nil, t.TempDir())
	want := map[string]bool{
		"namecheap_nameservers_get":     false,
		"namecheap_nameservers_propose": true,
		"namecheap_nameservers_status":  false,
	}
	for name, write := range want {
		tool, ok := h.tools[name]
		if !ok {
			t.Fatalf("%s is not registered", name)
		}
		if tool.Write != write {
			t.Fatalf("%s Write=%v, want %v", name, tool.Write, write)
		}
	}
}

func TestNamecheapNameserversProposeReadsAndPins(t *testing.T) {
	st := activityStore(t)
	cfg := namecheap.Config{ApiUser: "acct", ClientIP: "203.0.113.10", Allow: []string{namecheap.OpRead, namecheap.OpNSWrite}}
	if err := st.AddSecret(store.SecretRec{
		ID: "nc", Kind: namecheap.Kind, Namecheap: &cfg, Value: "key",
		Workers: []string{"demo"}, GatewayOnly: true,
	}); err != nil {
		t.Fatal(err)
	}
	h := New(st, nil, t.TempDir())
	h.NamecheapHTTPClient = &http.Client{Transport: gitTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(ncGetListReply)), Header: http.Header{}}, nil
	})}
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	result, rpcErr := h.tools["namecheap_nameservers_propose"].Call(caller, json.RawMessage(`{"domain":"example.com","mode":"custom","nameservers":["ns1.cloudflare.com","ns2.cloudflare.com"],"rationale":"move to cloudflare","requestId":"req-ns"}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	view := result.(NamecheapNameserverProposal)
	if view.Status != store.ActionStatusProposed {
		t.Fatalf("status = %q", view.Status)
	}
	if view.BaseRevision == "" {
		t.Fatal("the live delegation was not pinned")
	}
	if view.Mode != "custom" || len(view.Nameservers) != 2 {
		t.Fatalf("view = %+v", view)
	}
}
