package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"piso/gateway/internal/namecheap"
)

// domainRegisterTarget is the pinned payload of a registration.
//
// The registrant profile is deliberately absent: it lives on the connection, so
// a person's name, address and phone are never copied into a durable proposal,
// a dashboard card, a task handoff, or a replicated state file.
//
// The price is pinned from a live quote when the proposal is made, together
// with the destination host. Registration is billable and irreversible, so
// execution re-checks availability and re-quotes before spending: a quote that
// moved above what the human approved, or a domain that was taken in the
// meantime, is refused rather than applied.
type domainRegisterTarget struct {
	Domain        string   `json:"domain"`
	Years         int      `json:"years"`
	Nameservers   []string `json:"nameservers,omitempty"`
	Whoisguard    bool     `json:"whoisguard,omitempty"`
	Host          string   `json:"host"`
	PriceAmount   string   `json:"priceAmount"`
	Price         float64  `json:"price"`
	PriceCurrency string   `json:"priceCurrency,omitempty"`
}

// domainRegisterResult is what a successful registration leaves behind.
type domainRegisterResult struct {
	Registration namecheap.Registration `json:"registration"`
}

// domainRegisterProvider runs an approved registration through the gateway.
//
// It is not inline: a create call is slow and billable, and a human's approval
// click must not block on someone else's payment. The executor picks it up on
// its next pass, which also gives the row a restart-safe in-progress state.
type domainRegisterProvider struct{}

func (domainRegisterProvider) Kind() string               { return ProviderNamecheap }
func (domainRegisterProvider) Action() string             { return ActionRegisterDomain }
func (domainRegisterProvider) ConnectionKind() string     { return namecheap.Kind }
func (domainRegisterProvider) Inline() bool               { return false }
func (domainRegisterProvider) InProgressStatus() string   { return "registering" }
func (domainRegisterProvider) SuccessStatus() string      { return "registered" }
func (domainRegisterProvider) MaxDuration() time.Duration { return 15 * time.Minute }
func (domainRegisterProvider) Automatic(SecretRec) bool   { return false }

func (domainRegisterProvider) Validate(target json.RawMessage) error {
	t, err := decodeDomainRegisterTarget(target)
	if err != nil {
		return err
	}
	if _, _, err := namecheap.SplitDomain(t.Domain); err != nil {
		return err
	}
	if t.Years < 1 || t.Years > 10 {
		return fmt.Errorf("a registration is between 1 and 10 years")
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	if t.Price <= 0 {
		return fmt.Errorf("the registration price was not pinned")
	}
	for _, ns := range t.Nameservers {
		if _, _, err := namecheap.SplitDomain(ns); err != nil {
			return fmt.Errorf("nameserver %q is not a host name", ns)
		}
	}
	return nil
}

// ExpandTarget pins the connection host, which Validate requires and a worker
// cannot supply. The price and its currency come from the worker's live quote
// and stay as authored.
func (domainRegisterProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeDomainRegisterTarget(target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Namecheap.Normalize()
	if err != nil {
		return nil, err
	}
	t.Host = cfg.AllowedHost()
	return json.Marshal(t)
}

func (domainRegisterProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeDomainRegisterTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != namecheap.Kind || secret.Namecheap == nil {
		return fmt.Errorf("Namecheap connection is unavailable")
	}
	cfg, err := secret.Namecheap.Normalize()
	if err != nil {
		return err
	}
	// Spending money is never automatic, and it is never authorized by a
	// connection that has since been stripped of the grant.
	if !rec.Approved && !human {
		return fmt.Errorf("registering a domain requires a human approval")
	}
	if !cfg.Permits(namecheap.OpRegister) {
		return fmt.Errorf("this Namecheap connection does not permit registrations")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Namecheap connection destination changed; the registration was not attempted")
	}
	if cfg.Registrant == nil {
		return fmt.Errorf("the Namecheap connection has no registrant profile")
	}
	if cfg.MaxPriceUSD <= 0 || t.Price > cfg.MaxPriceUSD {
		return fmt.Errorf("the pinned price %.2f is outside this connection's limit of %.2f", t.Price, cfg.MaxPriceUSD)
	}
	return nil
}

func (domainRegisterProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeDomainRegisterTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Namecheap.Normalize()
	if err != nil {
		return nil, err
	}
	registrant := cfg.Registrant

	// A registration is permanent, so the two facts that can change between
	// review and execution are checked again here, immediately before spending.
	live, err := namecheap.CheckDomains(ctx, client, cfg, secret.Value, []string{t.Domain})
	if err != nil {
		return nil, ambiguous(err)
	}
	if len(live) == 0 || !live[0].Available {
		return nil, &ActionError{Retryable: false, Err: fmt.Errorf("%s is no longer available for registration; nothing was charged", t.Domain)}
	}
	quote, err := namecheap.RegistrationPrice(ctx, client, cfg, secret.Value, tldOf(t.Domain))
	if err != nil {
		return nil, ambiguous(err)
	}
	amount, err := namecheap.RegistrationAmount(quote)
	if err != nil {
		return nil, &ActionError{Retryable: false, Err: err}
	}
	if amount > t.Price {
		return nil, &ActionError{Retryable: false, Err: fmt.Errorf("the price for %s is now %.2f, above the %.2f that was approved; nothing was charged", t.Domain, amount, t.Price)}
	}

	registration, err := namecheap.Register(ctx, client, cfg, secret.Value, namecheap.RegisterRequest{
		Domain:      t.Domain,
		Years:       t.Years,
		Nameservers: t.Nameservers,
		Registrant:  *registrant,
		Whoisguard:  t.Whoisguard,
	})
	if err != nil {
		return nil, ambiguous(err)
	}
	return json.Marshal(domainRegisterResult{Registration: registration})
}

// ambiguous classifies a failed create. Namecheap answering with an error means
// nothing was charged; anything else means the request may have been applied,
// and a retry could be a second charge.
func ambiguous(err error) error {
	var apiErr *namecheap.APIError
	if errors.As(err, &apiErr) && !errors.Is(err, namecheap.ErrUnconfirmed) {
		return &ActionError{Retryable: false, Err: err}
	}
	return &ActionError{Retryable: false, Ambiguous: true, Err: err}
}

func init() { registerActionProvider(domainRegisterProvider{}) }

func decodeDomainRegisterTarget(target json.RawMessage) (domainRegisterTarget, error) {
	var t domainRegisterTarget
	if len(target) == 0 {
		return t, fmt.Errorf("registration target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("registration target is unreadable")
	}
	return t, nil
}

// tldOf returns the last label of a domain, which is the product name
// Namecheap quotes a price for.
func tldOf(domain string) string {
	_, tld, err := namecheap.SplitDomain(domain)
	if err != nil {
		return lowerDomain(domain)
	}
	return tld
}

// DomainRegistrationRec is the dashboard and worker view of a registration: the
// domain, the pinned price, its state, and the provider result. It is a
// projection of the shared ExternalActionRec, so there is one durable record
// per mutation. It carries no registrant details by construction.
type DomainRegistrationRec struct {
	ID            string                  `json:"id"`
	RequestID     string                  `json:"requestId"`
	Worker        string                  `json:"worker"`
	Slug          string                  `json:"slug"`
	ConnectionID  string                  `json:"connectionId"`
	Domain        string                  `json:"domain"`
	Years         int                     `json:"years"`
	Nameservers   []string                `json:"nameservers,omitempty"`
	Whoisguard    bool                    `json:"whoisguard,omitempty"`
	PriceAmount   string                  `json:"priceAmount"`
	Price         float64                 `json:"price"`
	PriceCurrency string                  `json:"priceCurrency,omitempty"`
	Rationale     string                  `json:"rationale"`
	Revision      int                     `json:"revision"`
	Status        string                  `json:"status"` // proposed | registering | registered | failed | rejected | unknown
	Approved      bool                    `json:"approved"`
	Retryable     bool                    `json:"retryable,omitempty"`
	Error         string                  `json:"error,omitempty"`
	Result        *namecheap.Registration `json:"result,omitempty"`
	CreatedAt     time.Time               `json:"createdAt"`
	UpdatedAt     time.Time               `json:"updatedAt"`
}

func domainRegistrationView(rec ExternalActionRec) (DomainRegistrationRec, bool) {
	t, err := decodeDomainRegisterTarget(rec.Target)
	if err != nil {
		return DomainRegistrationRec{}, false
	}
	out := DomainRegistrationRec{
		ID: rec.ID, RequestID: rec.RequestID, Worker: rec.Worker, Slug: rec.Slug,
		ConnectionID: rec.ConnectionID, Domain: t.Domain, Years: t.Years,
		Nameservers: append([]string{}, t.Nameservers...), Whoisguard: t.Whoisguard,
		PriceAmount: t.PriceAmount, Price: t.Price, PriceCurrency: t.PriceCurrency,
		Rationale: rec.Rationale, Revision: rec.Revision, Status: rec.Status,
		Approved: rec.Approved, Retryable: rec.Retryable, Error: rec.Error,
		CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt,
	}
	var result domainRegisterResult
	if json.Unmarshal(rec.Result, &result) == nil && result.Registration.Registered {
		registration := result.Registration
		out.Result = &registration
	}
	return out, true
}

// DomainRegistrations lists every registration proposal, oldest first.
func (s *Store) DomainRegistrations() []DomainRegistrationRec {
	actions := s.ExternalActionsByProvider(ProviderNamecheap)
	out := make([]DomainRegistrationRec, 0, len(actions))
	for _, rec := range actions {
		if rec.Action != ActionRegisterDomain {
			continue
		}
		if view, ok := domainRegistrationView(rec); ok {
			out = append(out, view)
		}
	}
	return out
}

func (s *Store) DomainRegistration(id string) (DomainRegistrationRec, bool) {
	rec, ok := s.ExternalAction(id)
	if !ok || rec.Provider != ProviderNamecheap || rec.Action != ActionRegisterDomain {
		return DomainRegistrationRec{}, false
	}
	return domainRegistrationView(rec)
}

// ProposeDomainRegistration records a reviewed registration for a human
// decision. The caller has already checked availability and quoted the price;
// this pins both, checks the connection's grant, its registrant profile and its
// price cap, and performs no I/O. A repeated requestId with the same payload
// returns the stored proposal instead of creating a second one.
func (s *Store) ProposeDomainRegistration(caller WorkerRec, requestID, connectionID, domain string, years int, nameservers []string, whoisguard bool, price namecheap.Price, rationale string) (DomainRegistrationRec, bool, error) {
	if _, _, err := namecheap.SplitDomain(domain); err != nil {
		return DomainRegistrationRec{}, false, err
	}
	if years < 1 || years > 10 {
		return DomainRegistrationRec{}, false, fmt.Errorf("a registration is between 1 and 10 years")
	}
	amount, err := namecheap.RegistrationAmount(price)
	if err != nil {
		return DomainRegistrationRec{}, false, err
	}
	secret, ok := s.SecretByID(connectionID)
	if !ok || secret.Kind != namecheap.Kind || secret.Namecheap == nil || secret.Revoked {
		return DomainRegistrationRec{}, false, fmt.Errorf("Namecheap connection is unavailable to this worker")
	}
	cfg, err := secret.Namecheap.Normalize()
	if err != nil {
		return DomainRegistrationRec{}, false, err
	}
	if !cfg.Permits(namecheap.OpRegister) {
		return DomainRegistrationRec{}, false, fmt.Errorf("this Namecheap connection does not permit registrations")
	}
	if cfg.Registrant == nil {
		return DomainRegistrationRec{}, false, fmt.Errorf("the Namecheap connection has no registrant profile; add one on the connection before registering a domain")
	}
	if cfg.MaxPriceUSD <= 0 {
		return DomainRegistrationRec{}, false, fmt.Errorf("this Namecheap connection has no registration price limit, so registration is disabled")
	}
	if amount > cfg.MaxPriceUSD {
		return DomainRegistrationRec{}, false, fmt.Errorf("the quoted price %.2f is above this connection's limit of %.2f", amount, cfg.MaxPriceUSD)
	}
	clean := make([]string, 0, len(nameservers))
	for _, ns := range nameservers {
		ns = lowerDomain(ns)
		if _, _, err := namecheap.SplitDomain(ns); err != nil {
			return DomainRegistrationRec{}, false, fmt.Errorf("nameserver %q is not a host name", ns)
		}
		clean = append(clean, ns)
	}
	target, err := json.Marshal(domainRegisterTarget{
		Domain:        lowerDomain(domain),
		Years:         years,
		Nameservers:   clean,
		Whoisguard:    whoisguard,
		Host:          cfg.AllowedHost(),
		PriceAmount:   price.Amount,
		Price:         amount,
		PriceCurrency: price.Currency,
	})
	if err != nil {
		return DomainRegistrationRec{}, false, fmt.Errorf("could not encode the registration target")
	}
	rec, created, err := s.ProposeExternalAction(caller, ProviderNamecheap, ActionRegisterDomain, requestID, connectionID, target, rationale)
	if err != nil {
		return DomainRegistrationRec{}, false, err
	}
	view, _ := domainRegistrationView(rec)
	return view, created, nil
}
