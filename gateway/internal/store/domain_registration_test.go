package store

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"piso/gateway/internal/namecheap"
)

// registrationStore returns a store with one Namecheap connection that is
// allowed to buy domains, has a profile and a price limit. Each case below
// removes exactly one of those to prove the gate is real.
func registrationStore(t *testing.T, allow []string, profile *namecheap.Contact, cap float64) *Store {
	t.Helper()
	dir := t.TempDir()
	st, err := New(filepath.Join(dir, "state.json"), filepath.Join(dir, "log.jsonl"), filepath.Join(dir, "patterns.json"), filepath.Join(dir, "activities.db"), 20)
	if err != nil {
		t.Fatal(err)
	}
	cfg := namecheap.Config{ApiUser: "acct", ClientIP: "203.0.113.10", Allow: allow, Registrant: profile, MaxPriceUSD: cap}
	if err := st.AddSecret(SecretRec{ID: "nc1", Name: "namecheap", Kind: namecheap.Kind, Namecheap: &cfg, Value: "key", GatewayOnly: true, Workers: []string{"demo"}}); err != nil {
		t.Fatal(err)
	}
	return st
}

func adaContact() *namecheap.Contact {
	return &namecheap.Contact{
		Name: "Ada Lovelace", Address1: "1 Analytical Way", City: "Austin",
		State: "TX", PostalCode: "78701", Country: "US",
		Phone: "+1.5555555555", Email: "ada@example.com",
	}
}

var oneYearCom = namecheap.Price{Duration: 1, DurationType: "YEAR", Amount: "10.87", Currency: "USD"}

func TestProposeRegistrationNeedsGrantProfileAndLimit(t *testing.T) {
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	cases := []struct {
		name    string
		allow   []string
		profile *namecheap.Contact
		cap     float64
		want    string
	}{
		{"no grant", nil, adaContact(), 25, "does not permit registrations"},
		{"no profile", []string{namecheap.OpRegister}, nil, 25, "no registrant profile"},
		{"no limit", []string{namecheap.OpRegister}, adaContact(), 0, "no registration price limit"},
		{"above the limit", []string{namecheap.OpRegister}, adaContact(), 5, "above this connection's limit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := registrationStore(t, tc.allow, tc.profile, tc.cap)
			_, _, err := st.ProposeDomainRegistration(caller, "req-1", "nc1", "newdomain.com", 1, nil, true, oneYearCom, "Buy the name")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want a refusal mentioning %q, got %v", tc.want, err)
			}
			if len(st.DomainRegistrations()) != 0 {
				t.Fatal("a refused proposal must not be stored")
			}
		})
	}
}

func TestProposeRegistrationPinsPriceAndStaysIdempotent(t *testing.T) {
	st := registrationStore(t, []string{namecheap.OpRegister}, adaContact(), 25)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	first, created, err := st.ProposeDomainRegistration(caller, "req-1", "nc1", "NewDomain.com", 2, []string{"Kate.NS.Cloudflare.COM"}, true, oneYearCom, "Buy the name")
	if err != nil || !created {
		t.Fatalf("propose: %+v %v %v", first, created, err)
	}
	if first.Domain != "newdomain.com" || first.Years != 2 || first.Price != 10.87 || first.Status != "proposed" {
		t.Fatalf("proposal not normalized: %+v", first)
	}
	if !first.Whoisguard || len(first.Nameservers) != 1 || first.Nameservers[0] != "kate.ns.cloudflare.com" {
		t.Fatalf("options not pinned: %+v", first)
	}
	// The proposal is a durable row, so it must not carry the profile.
	rec, ok := st.ExternalAction(first.ID)
	if !ok {
		t.Fatal("proposal not stored")
	}
	for _, secret := range []string{"Analytical", "ada@example.com", "+1.5555555555"} {
		if strings.Contains(string(rec.Target), secret) {
			t.Fatalf("registrant detail %q leaked into the proposal", secret)
		}
	}
	again, created, err := st.ProposeDomainRegistration(caller, "req-1", "nc1", "newdomain.com", 2, []string{"kate.ns.cloudflare.com"}, true, oneYearCom, "Buy the name")
	if err != nil || created || again.ID != first.ID || len(st.DomainRegistrations()) != 1 {
		t.Fatalf("retry was not a read: %+v %v %v", again, created, err)
	}
	if _, _, err := st.ProposeDomainRegistration(WorkerRec{Name: "piso-worker-other", Slug: "other"}, "req-2", "nc1", "other.com", 1, nil, true, oneYearCom, "x"); err == nil {
		t.Fatal("another worker used a connection it cannot see")
	}
}

func TestRegistrationExecuteRefusesWhenThePriceMovedOrTheNameWent(t *testing.T) {
	cases := []struct {
		name      string
		reply     func(*http.Request) string
		want      string
		retryable bool
	}{
		{
			name:  "the name was taken",
			reply: func(*http.Request) string { return regCheckReply(false, "12.98") },
			want:  "no longer available",
		},
		{
			name: "the price rose",
			reply: func(r *http.Request) string {
				if strings.Contains(r.FormValue("Command"), "getPricing") {
					return regPricingReply("99.00")
				}
				return regCheckReply(true, "99.00")
			},
			want: "above the 10.87 that was approved",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := registrationStore(t, []string{namecheap.OpRegister}, adaContact(), 25)
			caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
			prop, _, err := st.ProposeDomainRegistration(caller, "req-1", "nc1", "newdomain.com", 1, nil, true, oneYearCom, "Buy the name")
			if err != nil {
				t.Fatal(err)
			}
			approved, err := st.ApproveExternalAction(context.Background(), http.DefaultClient, prop.ID, prop.Revision)
			if err != nil {
				t.Fatalf("approve: %v", err)
			}
			// A failed outcome is reported on the row rather than as an error,
			// because the record of the attempt is what a human reads.
			refused, err := st.ExecuteExternalAction(context.Background(), &http.Client{Transport: roundTripXML(tc.reply)}, approved.ID, approved.Revision, false)
			if err != nil {
				t.Fatalf("execute: %v", err)
			}
			if refused.Status != ActionStatusFailed || refused.Retryable != tc.retryable {
				t.Fatalf("refusal not definitive: %+v", refused)
			}
			if !strings.Contains(refused.Error, tc.want) {
				t.Fatalf("refusal not explained: %q", refused.Error)
			}
			// A definite refusal is not retryable in place: the price the human
			// saw is no longer the price, so a second attempt needs a fresh
			// quote and a fresh approval.
			if _, err := st.ApproveExternalAction(context.Background(), http.DefaultClient, prop.ID, refused.Revision); err == nil {
				t.Fatal("a definite refusal must not be re-approvable in place")
			}
		})
	}
}

func TestRegistrationExecuteBuysOnceAndRecordsTheResult(t *testing.T) {
	st := registrationStore(t, []string{namecheap.OpRegister}, adaContact(), 25)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	prop, _, err := st.ProposeDomainRegistration(caller, "req-1", "nc1", "newdomain.com", 1, []string{"kate.ns.cloudflare.com"}, true, oneYearCom, "Buy the name")
	if err != nil {
		t.Fatal(err)
	}
	approved, err := st.ApproveExternalAction(context.Background(), http.DefaultClient, prop.ID, prop.Revision)
	if err != nil {
		t.Fatal(err)
	}
	commands := []string{}
	client := &http.Client{Transport: roundTripXML(func(r *http.Request) string {
		command := r.FormValue("Command")
		commands = append(commands, command)
		switch command {
		case "namecheap.domains.check":
			return regCheckReply(true, "10.87")
		case "namecheap.users.getPricing":
			return regPricingReply("10.87")
		case "namecheap.domains.create":
			if r.FormValue("RegistrantFirstName") != "Ada" || r.FormValue("Nameservers") != "kate.ns.cloudflare.com" {
				t.Fatalf("registration did not carry the profile or nameservers: %v", r.Form)
			}
			return regCreateReply()
		}
		t.Fatalf("unexpected command %q", command)
		return ""
	})}
	done, err := st.ExecuteExternalAction(context.Background(), client, approved.ID, approved.Revision, false)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if done.Status != "registered" {
		t.Fatalf("status: %s (%s)", done.Status, done.Error)
	}
	if !strings.Contains(string(done.Result), "10.8700") {
		t.Fatalf("the provider result was not kept: %s", done.Result)
	}
	view, ok := st.DomainRegistration(prop.ID)
	if !ok || view.Result == nil || !view.Result.Registered {
		t.Fatalf("registration view lost the result: %+v", view)
	}
	// A second approve of a finished row is a read, not a second purchase.
	if _, err := st.ExecuteExternalAction(context.Background(), client, approved.ID, done.Revision, false); err != nil {
		t.Fatalf("a finished registration must read back cleanly: %v", err)
	}
	bought := 0
	for _, command := range commands {
		if command == "namecheap.domains.create" {
			bought++
		}
	}
	if bought != 1 {
		t.Fatalf("the domain was bought %d times", bought)
	}
}

func TestRegistrationRecoveryQuarantinesAnInFlightPurchase(t *testing.T) {
	st := registrationStore(t, []string{namecheap.OpRegister}, adaContact(), 25)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	prop, _, err := st.ProposeDomainRegistration(caller, "req-1", "nc1", "newdomain.com", 1, nil, true, oneYearCom, "Buy the name")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a gateway that died between the charge and the record.
	data, err := os.ReadFile(st.path)
	if err != nil {
		t.Fatal(err)
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	if len(state.ExternalActions) != 1 || state.ExternalActions[0].ID != prop.ID {
		t.Fatalf("proposal not persisted: %+v", state.ExternalActions)
	}
	state.ExternalActions[0].Status = "registering"
	patched, _ := json.MarshalIndent(&state, "", "  ")
	if err := os.WriteFile(st.path, patched, 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(st.path, st.logPath, st.patternsPath, filepath.Join(filepath.Dir(st.path), "activities.db"), 20)
	if err != nil {
		t.Fatal(err)
	}
	row, ok := reopened.DomainRegistration(prop.ID)
	if !ok || row.Status != "unknown" || row.Retryable {
		t.Fatalf("an in-flight purchase was not quarantined: %+v", row)
	}
	if !strings.Contains(row.Error, "restarted") {
		t.Fatalf("quarantine not explained: %q", row.Error)
	}
}

// register_domain is declared non-inline, so a human approval only queues it.
// Nothing polls it (it has no Submit/Poll handle), so the executor must run it
// synchronously. Before this branch existed the step stayed approved, which the
// plan page renders as "running", and the plan never progressed.
func TestExecutorRunsQueuedRegistration(t *testing.T) {
	st := registrationStore(t, []string{namecheap.OpRegister}, adaContact(), 25)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	prop, _, err := st.ProposeDomainRegistration(caller, "req-1", "nc1", "newdomain.com", 1, nil, true, oneYearCom, "Buy the name")
	if err != nil {
		t.Fatal(err)
	}
	approved, err := st.ApproveExternalAction(context.Background(), http.DefaultClient, prop.ID, prop.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if approved.Status != ActionStatusApproved {
		t.Fatalf("approval status = %q, want %q (a non-inline action is only queued)", approved.Status, ActionStatusApproved)
	}
	client := &http.Client{Transport: roundTripXML(func(r *http.Request) string {
		switch r.FormValue("Command") {
		case "namecheap.domains.check":
			return regCheckReply(true, "10.87")
		case "namecheap.users.getPricing":
			return regPricingReply("10.87")
		case "namecheap.domains.create":
			return regCreateReply()
		}
		t.Fatalf("unexpected command %q", r.FormValue("Command"))
		return ""
	})}
	done, err := st.AdvanceExternalAction(context.Background(), client, prop.ID)
	if err != nil {
		t.Fatalf("advance: %v", err)
	}
	if !done {
		t.Fatal("the executor did not treat the queued step as finished")
	}
	row, _ := st.ExternalAction(prop.ID)
	if row.Status != "registered" {
		t.Fatalf("status = %q (%s), want registered", row.Status, row.Error)
	}
}

func roundTripXML(body func(*http.Request) string) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader(body(r))),
			Header:     http.Header{"Content-Type": []string{"application/xml"}},
		}, nil
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func regCheckReply(available bool, price string) string {
	yes := "true"
	if !available {
		yes = "false"
	}
	return `<?xml version="1.0"?><ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response"><Errors /><CommandResponse Type="namecheap.domains.check"><DomainCheckResult Domain="newdomain.com" Available="` + yes + `" ErrorNo="0" Description="Domain is not available" IsPremiumName="false" PremiumRegistrationPrice="0" /></CommandResponse></ApiResponse>`
}

func regPricingReply(amount string) string {
	return `<?xml version="1.0"?><ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response"><Errors /><CommandResponse Type="namecheap.users.getPricing"><UserGetPricingResult xmlns="http://api.namecheap.com/xml.response"><ProductType Name="DOMAIN"><ProductCategory Name="REGISTER"><Product Name="com"><Price Duration="1" DurationType="YEAR" Price="` + amount + `" YourPrice="` + amount + `" Currency="USD" /></Product></ProductCategory></ProductType></UserGetPricingResult></CommandResponse></ApiResponse>`
}

func regCreateReply() string {
	return `<?xml version="1.0"?><ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response"><Errors /><CommandResponse Type="namecheap.domains.create"><DomainCreateResult Domain="newdomain.com" Registered="true" ChargedAmount="10.8700" DomainID="1" OrderID="2" TransactionID="3" WhoisguardEnable="true" /></CommandResponse></ApiResponse>`
}
