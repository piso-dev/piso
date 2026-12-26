package namecheap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// maxBody bounds a response. DNS host lists are small; anything larger is a
// proxy or an error page, not an API reply.
const maxBody = 8 << 20

// ErrRevisionConflict means the live record set changed since it was read. The
// caller must re-read and recompute the diff rather than retrying blindly.
var ErrRevisionConflict = errors.New("dns records changed since they were read")

// ErrTooManyRecords means the requested list exceeds MaxRecords. setHosts
// replaces the whole list, so this cannot be resolved by sending less.
var ErrTooManyRecords = fmt.Errorf("more than %d records; Namecheap replaces the whole list and cannot accept this", MaxRecords)

// ErrUnconfirmed means the request did not reach a definite answer: it may
// have been applied upstream. A billable call is never retried after this,
// because a second create would be a second charge.
var ErrUnconfirmed = errors.New("the request was not confirmed; Namecheap may have applied it")

// ErrDynamicDNS means the live zone holds a Namecheap Dynamic DNS record.
// setHosts has no parameter for the flag and replaces the whole list, so any
// write would clear it and pin the host to its last address. The write is
// refused instead; the zone has to be managed in the Namecheap UI.
var ErrDynamicDNS = errors.New("the zone has a Dynamic DNS record, which a whole-set write cannot preserve")

// Record is one host entry. Name is the label relative to the domain: "@" for
// the apex, "*" for a wildcard, otherwise a subdomain label.
type Record struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Address string `json:"address"`
	MXPref  int    `json:"mxPref,omitempty"`
	TTL     int    `json:"ttl,omitempty"`
	// DDNS reports Namecheap's Dynamic DNS flag on a live record. It is read
	// only: setHosts has no parameter for it, and because it replaces the whole
	// list it would clear the flag, so a zone carrying one is refused instead.
	DDNS bool `json:"ddns,omitempty"`
}

// recordTypes are the host record types this client will send. Namecheap
// accepts more on some plans; a type outside this list is refused rather than
// written blind, because setHosts replaces the zone and a rejected type would
// fail the whole write after it had already been approved.
var recordTypes = map[string]bool{
	"A": true, "AAAA": true, "ALIAS": true, "CNAME": true, "MX": true, "TXT": true,
	"NS": true, "SRV": true, "CAA": true, "URL": true, "URL301": true, "FRAME": true,
}

// ValidateRecords rejects a host list that cannot be written as intended. It
// does not contact Namecheap; it catches the mistakes that would otherwise
// surface only after a human approved an irreversible write.
func ValidateRecords(records []Record) error {
	if len(records) > MaxRecords {
		return ErrTooManyRecords
	}
	for i, r := range records {
		at := fmt.Sprintf("record %d", i+1)
		name := strings.TrimSpace(r.Name)
		if name == "" {
			return fmt.Errorf("%s: host name is required (use @ for the root)", at)
		}
		if strings.ContainsAny(name, " \t\r\n") {
			return fmt.Errorf("%s: host name must not contain whitespace", at)
		}
		if !recordTypes[strings.ToUpper(strings.TrimSpace(r.Type))] {
			return fmt.Errorf("%s: record type %q is not one this client writes", at, r.Type)
		}
		if strings.TrimSpace(r.Address) == "" {
			return fmt.Errorf("%s: address is required", at)
		}
		if r.TTL < 0 || r.TTL > 604800 {
			return fmt.Errorf("%s: ttl must be between 0 and 604800 seconds", at)
		}
		if r.MXPref < 0 || r.MXPref > 65535 {
			return fmt.Errorf("%s: mxPref must be between 0 and 65535", at)
		}
	}
	return nil
}

// RecordSet is a domain's live host list plus the revision it was read at.
type RecordSet struct {
	Domain      string   `json:"domain"`
	UsingOurDNS bool     `json:"usingOurDNS"`
	Records     []Record `json:"records"`
	Revision    string   `json:"revision"`
}

// Balance is the account balance a live key can read. It is the cheapest proof
// that an API key works and that Namecheap has allowlisted the client IP: it
// needs no domain and changes nothing.
type Balance struct {
	Currency  string `json:"currency,omitempty"`
	Available string `json:"available,omitempty"`
	Account   string `json:"account,omitempty"`
}

// Domain is one row of the account's domain list.
type Domain struct {
	Name      string `json:"name"`
	ID        string `json:"id,omitempty"`
	Expires   string `json:"expires,omitempty"`
	IsExpired bool   `json:"isExpired"`
	IsLocked  bool   `json:"isLocked"`
	AutoRenew bool   `json:"autoRenew"`
	UsingDNS  bool   `json:"usingOurDNS"`
}

// APIError is a structured upstream failure. It carries the command and
// Namecheap's error number and message; it never carries the API key, the
// request headers, or a raw response body.
type APIError struct {
	Command string
	Number  string
	Message string
}

// Availability is the registry's answer for one domain.
type Availability struct {
	Domain       string `json:"domain"`
	Available    bool   `json:"available"`
	Premium      bool   `json:"premium,omitempty"`
	PremiumPrice string `json:"premiumPrice,omitempty"`
	ErrorNo      string `json:"errorNo,omitempty"`
	Description  string `json:"description,omitempty"`
}

// Price is one row of the account's registration pricing. Namecheap quotes a
// price per duration, so a one-year registration is the row with Duration 1
// and DurationType YEAR.
type Price struct {
	Product      string `json:"product"`
	Category     string `json:"category"`
	Duration     int    `json:"duration"`
	DurationType string `json:"durationType"`
	Amount       string `json:"amount"`
	Currency     string `json:"currency,omitempty"`
}

// Registration is the outcome of a successful create call. A create that is
// not confirmed to be registered is an error, never a silent success.
type Registration struct {
	Domain        string `json:"domain"`
	Registered    bool   `json:"registered"`
	ChargedAmount string `json:"chargedAmount,omitempty"`
	DomainID      string `json:"domainId,omitempty"`
	OrderID       string `json:"orderId,omitempty"`
	TransactionID string `json:"transactionId,omitempty"`
	Whoisguard    bool   `json:"whoisguard,omitempty"`
}

// RegisterRequest is one registration. The registrant profile comes from the
// connection rather than from the caller, so a worker never handles someone
// else's personal details.
type RegisterRequest struct {
	Domain      string
	Years       int
	Nameservers []string
	Registrant  Contact
	Whoisguard  bool
}

// Validate catches the mistakes that would otherwise surface only after a
// human approved a billable registration.
func (r RegisterRequest) Validate() error {
	if _, _, err := SplitDomain(r.Domain); err != nil {
		return err
	}
	if r.Years < 1 || r.Years > 10 {
		return fmt.Errorf("a registration is between 1 and 10 years")
	}
	if err := r.Registrant.Validate(); err != nil {
		return err
	}
	for _, ns := range r.Nameservers {
		if _, _, err := SplitDomain(ns); err != nil {
			return fmt.Errorf("nameserver %q is not a host name", ns)
		}
	}
	return nil
}

func (e *APIError) Error() string {
	if e.Number != "" {
		return fmt.Sprintf("namecheap %s failed (%s): %s", e.Command, e.Number, e.Message)
	}
	return fmt.Sprintf("namecheap %s failed: %s", e.Command, e.Message)
}

type xmlError struct {
	Number string `xml:"Number,attr"`
	Text   string `xml:",chardata"`
}

type xmlResponse struct {
	Status       string     `xml:"Status,attr"`
	Errors       []xmlError `xml:"Errors>Error"`
	RequestedCmd string     `xml:"RequestedCommand"`
	// Go rejects a path combined with an attribute flag on one field, so each
	// result element gets its own struct and its attributes are read there.
	Hosts      xmlHostsResult      `xml:"CommandResponse>DomainDNSGetHostsResult"`
	SetHosts   xmlSetHostsResult   `xml:"CommandResponse>DomainDNSSetHostsResult"`
	GetList    xmlGetListResult    `xml:"CommandResponse>DomainDNSGetListResult"`
	SetCustom  xmlSetCustomResult  `xml:"CommandResponse>DomainDNSSetCustomResult"`
	SetDefault xmlSetDefaultResult `xml:"CommandResponse>DomainDNSSetDefaultResult"`
	Domains    []xmlDomain         `xml:"CommandResponse>DomainGetListResult>Domain"`
	Balances   xmlBalancesResult   `xml:"CommandResponse>UserGetBalancesResult"`
	Checks     []xmlCheckResult    `xml:"CommandResponse>DomainCheckResult"`
	Created    xmlCreateResult     `xml:"CommandResponse>DomainCreateResult"`
	Pricing    xmlPricingResult    `xml:"CommandResponse>UserGetPricingResult"`
}

type xmlGetListResult struct {
	Domain      string          `xml:"Domain,attr"`
	UsingOurDNS string          `xml:"IsUsingOurDNS,attr"`
	Nameservers []xmlNameserver `xml:"Nameserver"`
}

type xmlNameserver struct {
	Name string `xml:",chardata"`
}

type xmlSetCustomResult struct {
	Domain    string `xml:"Domain,attr"`
	IsSuccess string `xml:"IsSuccess,attr"`
}

type xmlSetDefaultResult struct {
	Domain    string `xml:"Domain,attr"`
	IsSuccess string `xml:"IsSuccess,attr"`
}

type xmlCheckResult struct {
	Domain       string `xml:"Domain,attr"`
	Available    string `xml:"Available,attr"`
	ErrorNo      string `xml:"ErrorNo,attr"`
	Description  string `xml:"Description,attr"`
	IsPremium    string `xml:"IsPremiumName,attr"`
	PremiumPrice string `xml:"PremiumRegistrationPrice,attr"`
}

type xmlCreateResult struct {
	Domain        string `xml:"Domain,attr"`
	Registered    string `xml:"Registered,attr"`
	ChargedAmount string `xml:"ChargedAmount,attr"`
	DomainID      string `xml:"DomainID,attr"`
	OrderID       string `xml:"OrderID,attr"`
	TransactionID string `xml:"TransactionID,attr"`
	Whoisguard    string `xml:"WhoisguardEnable,attr"`
}

type xmlPrice struct {
	Duration     string `xml:"Duration,attr"`
	DurationType string `xml:"DurationType,attr"`
	Price        string `xml:"Price,attr"`
	YourPrice    string `xml:"YourPrice,attr"`
	Currency     string `xml:"Currency,attr"`
}

type xmlPricingProduct struct {
	Name   string     `xml:"Name,attr"`
	Prices []xmlPrice `xml:"Price"`
}

type xmlPricingCategory struct {
	Name     string              `xml:"Name,attr"`
	Products []xmlPricingProduct `xml:"Product"`
}

type xmlPricingType struct {
	Name       string               `xml:"Name,attr"`
	Categories []xmlPricingCategory `xml:"ProductCategory"`
}

type xmlPricingResult struct {
	Types []xmlPricingType `xml:"ProductType"`
}

type xmlBalancesResult struct {
	Currency         string `xml:"Currency,attr"`
	AvailableBalance string `xml:"AvailableBalance,attr"`
	AccountBalance   string `xml:"AccountBalance,attr"`
}

type xmlHostsResult struct {
	Domain      string `xml:"Domain,attr"`
	UsingOurDNS string `xml:"IsUsingOurDNS,attr"`
	Hosts       []xmlHost
}

// UnmarshalXML decodes the getHosts result. Namecheap documents the record
// element as <Host>, but the live API returns <host>, and encoding/xml matches
// element names case-sensitively. Matching the record and the two attributes
// without case accepts either spelling; every other result element is decoded
// through the struct tags as usual.
func (r *xmlHostsResult) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	for _, a := range start.Attr {
		switch {
		case strings.EqualFold(a.Name.Local, "Domain"):
			r.Domain = a.Value
		case strings.EqualFold(a.Name.Local, "IsUsingOurDNS"):
			r.UsingOurDNS = a.Value
		}
	}
	for {
		tok, err := d.Token()
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if strings.EqualFold(t.Name.Local, "host") {
				var h xmlHost
				if err := d.DecodeElement(&h, &t); err != nil {
					return err
				}
				r.Hosts = append(r.Hosts, h)
				continue
			}
			if err := d.Skip(); err != nil {
				return err
			}
		case xml.EndElement:
			if t.Name == start.Name {
				return nil
			}
		}
	}
}

type xmlSetHostsResult struct {
	IsSuccess string `xml:"IsSuccess,attr"`
}

type xmlHost struct {
	Name    string `xml:"Name,attr"`
	Type    string `xml:"Type,attr"`
	Address string `xml:"Address,attr"`
	MXPref  string `xml:"MXPref,attr"`
	TTL     string `xml:"TTL,attr"`
	DDNS    string `xml:"IsDDNSEnabled,attr"`
}

type xmlDomain struct {
	Name      string `xml:"Name,attr"`
	ID        string `xml:"ID,attr"`
	Expires   string `xml:"Expires,attr"`
	IsExpired string `xml:"IsExpired,attr"`
	IsLocked  string `xml:"IsLocked,attr"`
	AutoRenew string `xml:"AutoRenew,attr"`
	IsOurDNS  string `xml:"IsOurDNS,attr"`
}

// GetHosts reads a domain's live host list.
func GetHosts(ctx context.Context, client *http.Client, cfg Config, apiKey, domain string) (RecordSet, error) {
	sld, tld, err := SplitDomain(domain)
	if err != nil {
		return RecordSet{}, err
	}
	resp, err := call(ctx, client, cfg, apiKey, "namecheap.domains.dns.getHosts", url.Values{
		"SLD": {sld},
		"TLD": {tld},
	})
	if err != nil {
		return RecordSet{}, err
	}
	set := RecordSet{
		Domain:      resp.Hosts.Domain,
		UsingOurDNS: truthy(resp.Hosts.UsingOurDNS),
		Records:     make([]Record, 0, len(resp.Hosts.Hosts)),
	}
	if set.Domain == "" {
		set.Domain = strings.ToLower(strings.TrimSpace(domain))
	}
	for _, h := range resp.Hosts.Hosts {
		set.Records = append(set.Records, Record{
			Name:    strings.TrimSpace(h.Name),
			Type:    strings.ToUpper(strings.TrimSpace(h.Type)),
			Address: strings.TrimSpace(h.Address),
			MXPref:  atoiOr(h.MXPref, 0),
			TTL:     atoiOr(h.TTL, 0),
			DDNS:    truthy(h.DDNS),
		})
	}
	set.Revision = Revision(set.Records)
	return set, nil
}

// HasDDNS reports whether any record in the set carries Namecheap's Dynamic
// DNS flag, which a whole-set write cannot preserve.
func HasDDNS(records []Record) bool {
	for _, r := range records {
		if r.DDNS {
			return true
		}
	}
	return false
}

// ListDomains lists the domains on the account. It is a read-only call and is
// not paginated by piso: Namecheap returns the whole list in one response.
func ListDomains(ctx context.Context, client *http.Client, cfg Config, apiKey string) ([]Domain, error) {
	resp, err := call(ctx, client, cfg, apiKey, "namecheap.domains.getList", url.Values{
		"PageSize": {"100"},
	})
	if err != nil {
		return nil, err
	}
	out := make([]Domain, 0, len(resp.Domains))
	for _, d := range resp.Domains {
		out = append(out, Domain{
			Name:      strings.ToLower(d.Name),
			ID:        d.ID,
			Expires:   d.Expires,
			IsExpired: truthy(d.IsExpired),
			IsLocked:  truthy(d.IsLocked),
			AutoRenew: truthy(d.AutoRenew),
			UsingDNS:  truthy(d.IsOurDNS),
		})
	}
	return out, nil
}

// Verify reads the account balance. It is a read-only call and the only
// credential check this client offers: it proves the key is live and that the
// gateway's ClientIp is allowlisted, without touching a domain.
func Verify(ctx context.Context, client *http.Client, cfg Config, apiKey string) (Balance, error) {
	resp, err := call(ctx, client, cfg, apiKey, "namecheap.users.getBalances", nil)
	if err != nil {
		return Balance{}, err
	}
	b := resp.Balances
	return Balance{
		Currency:  strings.TrimSpace(b.Currency),
		Available: strings.TrimSpace(b.AvailableBalance),
		Account:   strings.TrimSpace(b.AccountBalance),
	}, nil
}

// CheckDomains asks the registry whether each domain can be registered. It is
// a read: it costs nothing and changes nothing.
func CheckDomains(ctx context.Context, client *http.Client, cfg Config, apiKey string, domains []string) ([]Availability, error) {
	if len(domains) == 0 || len(domains) > 20 {
		return nil, fmt.Errorf("check between 1 and 20 domains at a time")
	}
	list := make([]string, 0, len(domains))
	for _, d := range domains {
		if _, _, err := SplitDomain(d); err != nil {
			return nil, fmt.Errorf("%q is not a registrable domain", d)
		}
		list = append(list, lowerName(d))
	}
	resp, err := call(ctx, client, cfg, apiKey, "namecheap.domains.check", url.Values{
		"DomainList": {strings.Join(list, ",")},
	})
	if err != nil {
		return nil, err
	}
	out := make([]Availability, 0, len(resp.Checks))
	for _, c := range resp.Checks {
		out = append(out, Availability{
			Domain:       lowerName(c.Domain),
			Available:    truthy(c.Available),
			Premium:      truthy(c.IsPremium),
			PremiumPrice: strings.TrimSpace(c.PremiumPrice),
			ErrorNo:      strings.TrimSpace(c.ErrorNo),
			Description:  strings.TrimSpace(c.Description),
		})
	}
	if len(out) == 0 {
		return nil, &APIError{Command: "namecheap.domains.check", Message: "Namecheap returned no availability result"}
	}
	return out, nil
}

// RegistrationPrice quotes this account's one-year registration price for a
// top-level domain. It is a read, and it is the number the price cap is
// compared against.
func RegistrationPrice(ctx context.Context, client *http.Client, cfg Config, apiKey, tld string) (Price, error) {
	product := strings.TrimPrefix(lowerName(tld), ".")
	resp, err := call(ctx, client, cfg, apiKey, "namecheap.users.getPricing", url.Values{
		"ProductType":     {"DOMAIN"},
		"ProductCategory": {"REGISTER"},
		"ProductName":     {product},
	})
	if err != nil {
		return Price{}, err
	}
	for _, pt := range resp.Pricing.Types {
		for _, cat := range pt.Categories {
			for _, prod := range cat.Products {
				for _, p := range prod.Prices {
					if p.DurationType == "YEAR" && atoiOr(p.Duration, 0) == 1 {
						amount := p.Price
						if strings.TrimSpace(p.YourPrice) != "" {
							amount = p.YourPrice
						}
						return Price{
							Product:      defaultStr(prod.Name, product),
							Category:     cat.Name,
							Duration:     1,
							DurationType: "YEAR",
							Amount:       strings.TrimSpace(amount),
							Currency:     strings.TrimSpace(p.Currency),
						}, nil
					}
				}
			}
		}
	}
	return Price{}, fmt.Errorf("Namecheap did not quote a one-year registration price for .%s", product)
}

// RegistrationAmount parses a quoted price into a number, so a cap can be
// compared without floating point surprises in a stored target.
func RegistrationAmount(p Price) (float64, error) {
	v, err := strconv.ParseFloat(strings.TrimSpace(p.Amount), 64)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("Namecheap quoted %q, which is not a price", p.Amount)
	}
	return v, nil
}

// Register creates the domain. It is billable: the account is charged on
// success and the charge is not reversed. A request that is not confirmed to
// be registered is an error, never a success, and it is reported as
// unconfirmed so nobody retries it into a second charge.
func Register(ctx context.Context, client *http.Client, cfg Config, apiKey string, req RegisterRequest) (Registration, error) {
	if err := req.Validate(); err != nil {
		return Registration{}, err
	}
	params := url.Values{
		"DomainName": {lowerName(req.Domain)},
		"Years":      {strconv.Itoa(req.Years)},
	}
	if req.Whoisguard {
		params.Set("AddFreeWhoisguard", "yes")
		params.Set("WGEnabled", "yes")
	} else {
		params.Set("AddFreeWhoisguard", "no")
		params.Set("WGEnabled", "no")
	}
	for _, role := range []string{"Registrant", "Admin", "Tech", "AuxBilling"} {
		setContact(params, role, req.Registrant)
	}
	for _, ns := range req.Nameservers {
		params.Add("Nameservers", lowerName(ns))
	}
	resp, err := call(ctx, client, cfg, apiKey, "namecheap.domains.create", params)
	if err != nil {
		return Registration{}, err
	}
	r := resp.Created
	if !truthy(r.Registered) {
		return Registration{}, &APIError{Command: "namecheap.domains.create", Message: "Namecheap did not report the domain as registered"}
	}
	return Registration{
		Domain:        lowerName(defaultStr(r.Domain, req.Domain)),
		Registered:    true,
		ChargedAmount: strings.TrimSpace(r.ChargedAmount),
		DomainID:      strings.TrimSpace(r.DomainID),
		OrderID:       strings.TrimSpace(r.OrderID),
		TransactionID: strings.TrimSpace(r.TransactionID),
		Whoisguard:    truthy(r.Whoisguard),
	}, nil
}

// setContact writes one role's contact fields. Namecheap takes a first and a
// last name separately, so the profile's single legal name is split here.
func setContact(v url.Values, role string, c Contact) {
	first, last := c.NameParts()
	v.Set(role+"FirstName", first)
	v.Set(role+"LastName", last)
	v.Set(role+"Address1", strings.TrimSpace(c.Address1))
	v.Set(role+"City", strings.TrimSpace(c.City))
	v.Set(role+"StateProvince", strings.TrimSpace(c.State))
	v.Set(role+"PostalCode", strings.TrimSpace(c.PostalCode))
	v.Set(role+"Country", strings.ToUpper(strings.TrimSpace(c.Country)))
	v.Set(role+"Phone", strings.TrimSpace(c.Phone))
	v.Set(role+"EmailAddress", strings.TrimSpace(c.Email))
	if strings.TrimSpace(c.Organization) != "" {
		v.Set(role+"Organization", strings.TrimSpace(c.Organization))
	}
	if strings.TrimSpace(c.Address2) != "" {
		v.Set(role+"Address2", strings.TrimSpace(c.Address2))
	}
}

// ApplyHosts replaces the domain's complete host list, but only if the live
// list still hashes to baseRevision, and only then verifies the result.
//
// Namecheap's setHosts is a full replace, so a stale base would delete records
// nobody meant to touch. The sequence is read -> compare revision -> write ->
// read back -> compare, and any mismatch is an error, not a silent success.
// A "201 accepted" is not proof that the zone matches.
func ApplyHosts(ctx context.Context, client *http.Client, cfg Config, apiKey, domain, baseRevision string, records []Record) (RecordSet, error) {
	if len(records) > MaxRecords {
		return RecordSet{}, ErrTooManyRecords
	}
	want := Revision(records)

	live, err := GetHosts(ctx, client, cfg, apiKey, domain)
	if err != nil {
		return RecordSet{}, err
	}
	// A Dynamic DNS record cannot survive a whole-set write: setHosts has no
	// parameter for the flag and replaces the list, clearing it. Refuse rather
	// than silently pin the host to its last address.
	if HasDDNS(live.Records) {
		return RecordSet{}, ErrDynamicDNS
	}
	if baseRevision != "" && live.Revision != baseRevision {
		return RecordSet{}, ErrRevisionConflict
	}
	if live.Revision == want {
		// Nothing to do. Report the live set rather than issuing a write.
		return live, nil
	}

	sld, tld, err := SplitDomain(domain)
	if err != nil {
		return RecordSet{}, err
	}
	params := url.Values{"SLD": {sld}, "TLD": {tld}}
	for i, r := range records {
		n := strconv.Itoa(i + 1)
		params.Set("HostName"+n, hostName(r.Name))
		params.Set("RecordType"+n, defaultStr(strings.ToUpper(strings.TrimSpace(r.Type)), "A"))
		params.Set("Address"+n, strings.TrimSpace(r.Address))
		if strings.EqualFold(r.Type, "MX") {
			params.Set("MXPref"+n, strconv.Itoa(defaultInt(r.MXPref, DefaultMXPref)))
		}
		params.Set("TTL"+n, strconv.Itoa(defaultInt(r.TTL, DefaultTTL)))
	}
	resp, err := call(ctx, client, cfg, apiKey, "namecheap.domains.dns.setHosts", params)
	if err != nil {
		return RecordSet{}, err
	}
	if !truthy(resp.SetHosts.IsSuccess) {
		return RecordSet{}, &APIError{Command: "namecheap.domains.dns.setHosts", Message: "Namecheap did not report success"}
	}

	after, err := GetHosts(ctx, client, cfg, apiKey, domain)
	if err != nil {
		return RecordSet{}, fmt.Errorf("records were written but could not be verified: %w", err)
	}
	if after.Revision != want && !Equivalent(after.Records, records) {
		return after, fmt.Errorf("%w: %s", ErrUnconfirmed, DescribeMismatch(records, after.Records))
	}
	return after, nil
}

// Revision hashes a record set into a stable identifier. Records are compared
// as a set: order is not semantic on Namecheap's side, and setHosts is free to
// reorder, but an MX preference is, so it is part of the canonical form.
func Revision(records []Record) string {
	lines := make([]string, 0, len(records))
	for _, r := range records {
		lines = append(lines, canonical(r))
	}
	sort.Strings(lines)
	h := sha256.New()
	for _, l := range lines {
		h.Write([]byte(l))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Diff is one change between two record sets, for review before a write.
type Diff struct {
	Action string  `json:"action"` // add | modify | delete | unchanged
	Before *Record `json:"before,omitempty"`
	After  *Record `json:"after,omitempty"`
}

// Changes compares two record sets by canonical form. It returns the operations
// a write would perform, in a stable order, so a reviewer sees exactly what
// setHosts will replace.
// Changes is the record-level difference the approval card shows. Its key is
// the whole canonical record, not just name and type, so several values at one
// name (round-robin A, several MX or TXT) each get their own row instead of
// collapsing into one. A record whose value changed is a delete plus an add,
// because that is what a whole-set write actually does.
func Changes(before, after []Record) []Diff {
	old := map[string]Record{}
	newer := map[string]Record{}
	order := []string{}
	seen := map[string]bool{}
	add := func(r Record, into map[string]Record) {
		k := canonical(r)
		into[k] = r
		if !seen[k] {
			seen[k] = true
			order = append(order, k)
		}
	}
	for _, r := range before {
		add(r, old)
	}
	for _, r := range after {
		add(r, newer)
	}
	sort.Strings(order)
	out := make([]Diff, 0, len(order))
	for _, k := range order {
		o, inOld := old[k]
		n, inNew := newer[k]
		switch {
		case inOld && !inNew:
			rec := o
			out = append(out, Diff{Action: "delete", Before: &rec})
		case !inOld && inNew:
			rec := n
			out = append(out, Diff{Action: "add", After: &rec})
		default:
			rec := n
			out = append(out, Diff{Action: "unchanged", After: &rec})
		}
	}
	return out
}

// canonicalKey identifies the record a change applies to: its name and type.
func canonicalKey(r Record) string {
	return strings.ToLower(hostName(r.Name)) + "\x1f" + defaultStr(strings.ToUpper(strings.TrimSpace(r.Type)), "A")
}

// hostnameRecordTypes are the record types whose value is a DNS name. A name is
// case-insensitive and may carry a trailing root dot, so it is canonicalized
// before comparison. TXT and A/AAAA values are kept as written.
var hostnameRecordTypes = map[string]bool{
	"CNAME": true, "MX": true, "NS": true, "SRV": true, "ALIAS": true, "PTR": true,
}

// canonicalAddress normalizes a record value for comparison. Namecheap returns
// a CNAME or MX target as a fully-qualified name with a trailing dot, while the
// authoring side may write it without one. The two name the same host, so the
// dot and the case are removed before comparison.
func canonicalAddress(r Record) string {
	addr := strings.TrimSpace(r.Address)
	if !hostnameRecordTypes[strings.ToUpper(strings.TrimSpace(r.Type))] {
		return addr
	}
	return strings.TrimSpace(strings.TrimSuffix(strings.ToLower(addr), "."))
}

// canonical is the full value of a record, with Namecheap's defaults applied
// so an unset TTL and an explicit 1800 compare equal.
func canonical(r Record) string {
	return canonicalKey(r) + "\x1f" + canonicalAddress(r) +
		"\x1f" + strconv.Itoa(defaultInt(r.TTL, DefaultTTL)) +
		"\x1f" + strconv.Itoa(defaultInt(r.MXPref, DefaultMXPref))
}

// compareKey is the part of a record a write must reproduce: name, type, value
// and MX preference. TTL is excluded: Namecheap clamps a TTL to its own allowed
// set, so a TTL difference is not a failed write.
func compareKey(r Record) string {
	return canonicalKey(r) + "\x1f" + canonicalAddress(r) +
		"\x1f" + strconv.Itoa(defaultInt(r.MXPref, DefaultMXPref))
}

// Equivalent reports whether two record sets hold the same names, types, values
// and MX preferences. It ignores TTL and order, because neither is a failed
// write on Namecheap.
func Equivalent(a, b []Record) bool {
	if len(a) != len(b) {
		return false
	}
	counts := map[string]int{}
	for _, r := range a {
		counts[compareKey(r)]++
	}
	for _, r := range b {
		k := compareKey(r)
		if counts[k] == 0 {
			return false
		}
		counts[k]--
	}
	return true
}

// DescribeMismatch names the records that differ, so a readback that did not
// compare shows what was expected and what the provider returned. It is bounded
// so a large zone cannot flood the step error.
func DescribeMismatch(want, got []Record) string {
	parts := []string{}
	for _, d := range Changes(want, got) {
		switch d.Action {
		case "unchanged":
			continue
		case "add":
			parts = append(parts, "missing "+describeRecord(*d.After))
		case "delete":
			parts = append(parts, "unexpected "+describeRecord(*d.Before))
		default:
			// A changed value is a delete plus an add in this diff form, so this
			// branch is unreachable today; guard the pointers anyway.
			if d.Before == nil || d.After == nil {
				continue
			}
			parts = append(parts, "differs "+describeRecord(*d.Before)+" != "+describeRecord(*d.After))
		}
		if len(parts) >= 6 {
			parts = append(parts, "...")
			break
		}
	}
	if len(parts) == 0 {
		return "the record sets differ"
	}
	return strings.Join(parts, "; ")
}

func describeRecord(r Record) string {
	return fmt.Sprintf("%s %s %q (ttl %d)", defaultStr(strings.TrimSpace(r.Name), "@"), defaultStr(strings.ToUpper(strings.TrimSpace(r.Type)), "A"), r.Address, defaultInt(r.TTL, DefaultTTL))
}

// call performs one API request against the pinned endpoint. Redirects are
// never followed, the body is bounded, and errors are sanitized.
func call(ctx context.Context, client *http.Client, cfg Config, apiKey, command string, params url.Values) (xmlResponse, error) {
	if client == nil {
		client = http.DefaultClient
	}
	norm, err := cfg.Normalize()
	if err != nil {
		return xmlResponse{}, err
	}
	if strings.TrimSpace(apiKey) == "" {
		return xmlResponse{}, fmt.Errorf("namecheap API key is missing")
	}
	form := url.Values{
		"ApiUser":  {norm.ApiUser},
		"ApiKey":   {apiKey},
		"UserName": {norm.UserName},
		"ClientIp": {norm.ClientIP},
		"Command":  {command},
	}
	for k, v := range params {
		form[k] = v
	}
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, norm.Endpoint(), strings.NewReader(form.Encode()))
	if err != nil {
		return xmlResponse{}, fmt.Errorf("could not build the Namecheap request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/xml")
	req.Header.Set("User-Agent", "piso-namecheap")
	resp, err := pinned.Do(req)
	if err != nil {
		return xmlResponse{}, fmt.Errorf("%w: Namecheap could not be reached", ErrUnconfirmed)
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if readErr != nil || len(raw) > maxBody {
		return xmlResponse{}, fmt.Errorf("%w: the Namecheap response could not be read", ErrUnconfirmed)
	}
	if resp.StatusCode != http.StatusOK {
		// A server error may have been applied before the connection broke, so
		// it is reported as unconfirmed rather than as a plain rejection.
		if resp.StatusCode >= 500 {
			return xmlResponse{}, fmt.Errorf("%w: Namecheap answered HTTP %d", ErrUnconfirmed, resp.StatusCode)
		}
		return xmlResponse{}, &APIError{Command: command, Message: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	var out xmlResponse
	if err := xml.Unmarshal(raw, &out); err != nil {
		return xmlResponse{}, &APIError{Command: command, Message: "response was not valid XML"}
	}
	if strings.EqualFold(out.Status, "ERROR") || len(out.Errors) > 0 {
		if len(out.Errors) > 0 {
			return xmlResponse{}, &APIError{Command: command, Number: strings.TrimSpace(out.Errors[0].Number), Message: redact(strings.TrimSpace(out.Errors[0].Text), apiKey)}
		}
		return xmlResponse{}, &APIError{Command: command, Message: "request was rejected"}
	}
	return out, nil
}

// redact removes the API key from an upstream message. Namecheap errors are
// normally about the account, not the key, but a body that echoed the key must
// never reach a log, a dashboard, or a task handoff.
func redact(message, secret string) string {
	if secret == "" {
		return message
	}
	return strings.ReplaceAll(message, secret, "[redacted]")
}

func hostName(name string) string {
	n := strings.TrimSpace(name)
	if n == "" {
		return "@"
	}
	return n
}

// lowerName canonicalizes a domain or host name the way the client sends it.
func lowerName(name string) string {
	return strings.ToLower(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(name), ".")))
}

func atoiOr(s string, fallback int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
		return n
	}
	return fallback
}

func defaultInt(v, fallback int) int {
	if v == 0 {
		return fallback
	}
	return v
}

func defaultStr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func truthy(s string) bool {
	return strings.EqualFold(strings.TrimSpace(s), "true")
}
