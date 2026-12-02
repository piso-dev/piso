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

// Record is one host entry. Name is the label relative to the domain: "@" for
// the apex, "*" for a wildcard, otherwise a subdomain label.
type Record struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Address string `json:"address"`
	MXPref  int    `json:"mxPref,omitempty"`
	TTL     int    `json:"ttl,omitempty"`
}

// recordTypes are the host record types this client will send. Namecheap
// accepts more on some plans; a type outside this list is refused rather than
// written blind, because setHosts replaces the zone and a rejected type would
// fail the whole write after it had already been approved.
var recordTypes = map[string]bool{
	"A": true, "AAAA": true, "CNAME": true, "MX": true, "TXT": true,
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
	Hosts    xmlHostsResult    `xml:"CommandResponse>DomainDNSGetHostsResult"`
	SetHosts xmlSetHostsResult `xml:"CommandResponse>DomainDNSSetHostsResult"`
	Domains  []xmlDomain       `xml:"CommandResponse>DomainGetListResult>Domain"`
	Balances xmlBalancesResult `xml:"CommandResponse>UserGetBalancesResult"`
}

type xmlBalancesResult struct {
	Currency         string `xml:"Currency,attr"`
	AvailableBalance string `xml:"AvailableBalance,attr"`
	AccountBalance   string `xml:"AccountBalance,attr"`
}

type xmlHostsResult struct {
	Domain      string    `xml:"Domain,attr"`
	UsingOurDNS string    `xml:"IsUsingOurDNS,attr"`
	Hosts       []xmlHost `xml:"Host"`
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
		})
	}
	set.Revision = Revision(set.Records)
	return set, nil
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
	if after.Revision != want {
		return after, fmt.Errorf("records were written but the zone does not match the request; re-read before retrying")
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
func Changes(before, after []Record) []Diff {
	key := func(r Record) string { return canonicalKey(r) }
	old := map[string]Record{}
	newer := map[string]Record{}
	order := []string{}
	seen := map[string]bool{}
	for _, r := range before {
		k := key(r)
		old[k] = r
		if !seen[k] {
			seen[k] = true
			order = append(order, k)
		}
	}
	for _, r := range after {
		k := key(r)
		newer[k] = r
		if !seen[k] {
			seen[k] = true
			order = append(order, k)
		}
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
		case canonical(o) == canonical(n):
			rec := n
			out = append(out, Diff{Action: "unchanged", After: &rec})
		default:
			ob, af := o, n
			out = append(out, Diff{Action: "modify", Before: &ob, After: &af})
		}
	}
	return out
}

// canonicalKey identifies the record a change applies to: its name and type.
func canonicalKey(r Record) string {
	return strings.ToLower(hostName(r.Name)) + "\x1f" + defaultStr(strings.ToUpper(strings.TrimSpace(r.Type)), "A")
}

// canonical is the full value of a record, with Namecheap's defaults applied
// so an unset TTL and an explicit 1800 compare equal.
func canonical(r Record) string {
	return canonicalKey(r) + "\x1f" + strings.ToLower(strings.TrimSpace(r.Address)) +
		"\x1f" + strconv.Itoa(defaultInt(r.TTL, DefaultTTL)) +
		"\x1f" + strconv.Itoa(defaultInt(r.MXPref, DefaultMXPref))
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
		return xmlResponse{}, fmt.Errorf("Namecheap request failed; check connectivity or retry")
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if readErr != nil || len(raw) > maxBody {
		return xmlResponse{}, fmt.Errorf("Namecheap response could not be read")
	}
	if resp.StatusCode != http.StatusOK {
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
