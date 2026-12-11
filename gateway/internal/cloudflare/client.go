package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// maxBody bounds a response. Every reply this client reads is a small JSON
// document; anything larger is a proxy or an error page, not an API answer.
const maxBody = 8 << 20

// Pagination bounds. A read is capped rather than followed forever, and a
// truncated read says so instead of looking complete.
const (
	maxPages     = 5
	zonesPerPage = 50
	itemsPerPage = 100
	dnsPerPage   = 100
)

// ErrBucketNameTaken means the name belongs to another Cloudflare account. R2
// bucket names are globally unique, so this is not transient: retrying the same
// name cannot succeed, and the fix is a different name.
var ErrBucketNameTaken = errors.New("that bucket name is already taken by another Cloudflare account")

// ErrUnconfirmed marks a call whose outcome is not known: the request may have
// reached Cloudflare and been applied. A caller must not retry one of these
// blindly, because for a billable or destructive call a second attempt would
// act twice.
var ErrUnconfirmed = errors.New("the request was not confirmed; Cloudflare may have applied it")

// APIError is a structured upstream failure. It carries the call, Cloudflare's
// error code and message, and the HTTP status; it never carries the API token,
// the request headers, or a raw response body.
type APIError struct {
	Method  string
	Path    string
	Status  int
	Code    int
	Message string
}

func (e *APIError) Error() string {
	where := e.Method + " " + e.Path
	if e.Code != 0 {
		return fmt.Sprintf("cloudflare %s failed (%d): %s", where, e.Code, e.Message)
	}
	if e.Status != 0 {
		return fmt.Sprintf("cloudflare %s failed: HTTP %d", where, e.Status)
	}
	return fmt.Sprintf("cloudflare %s failed: %s", where, e.Message)
}

// redact removes a credential from an upstream message. Cloudflare answers with
// structured errors rather than echoing headers, but a message that repeats the
// token must not reach the board, so every upstream string is passed through
// here before it becomes an error.
func redact(message, token string) string {
	if token == "" {
		return message
	}
	return strings.ReplaceAll(message, token, "[redacted]")
}

// Zone is one row of the account's zone list.
type Zone struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Status      string   `json:"status"`
	Paused      bool     `json:"paused"`
	Type        string   `json:"type,omitempty"`
	Plan        string   `json:"plan,omitempty"`
	NameServers []string `json:"nameServers,omitempty"`
}

// ZoneSet is a bounded page of zones.
type ZoneSet struct {
	Zones      []Zone `json:"zones"`
	TotalCount int    `json:"totalCount"`
	Truncated  bool   `json:"truncated,omitempty"`
}

// Bucket is one R2 bucket.
type Bucket struct {
	Name      string `json:"name"`
	CreatedAt string `json:"createdAt,omitempty"`
	Location  string `json:"location,omitempty"`
}

// BucketSet is a bounded page of buckets.
type BucketSet struct {
	Buckets   []Bucket `json:"buckets"`
	Truncated bool     `json:"truncated,omitempty"`
}

// TokenStatus is the result of verifying the API token.
type TokenStatus struct {
	ID     string `json:"id,omitempty"`
	Status string `json:"status"`
}

// DNSRecord is one record in a zone, in the shape both the list and the batch
// endpoints use. The id is what a patch or a delete names.
type DNSRecord struct {
	ID       string   `json:"id,omitempty"`
	Type     string   `json:"type"`
	Name     string   `json:"name"`
	Content  string   `json:"content"`
	TTL      int      `json:"ttl,omitempty"`
	Proxied  *bool    `json:"proxied,omitempty"`
	Priority *int     `json:"priority,omitempty"`
	Comment  string   `json:"comment,omitempty"`
	Tags     []string `json:"tags,omitempty"`
}

// DNSBatch is one batch call: Cloudflare applies deletes, then patches, then
// puts, then posts, inside a single database transaction. Deletes and
// patches/puts name an existing record by id; posts create one.
type DNSBatch struct {
	Deletes []DNSRecord `json:"deletes,omitempty"`
	Patches []DNSRecord `json:"patches,omitempty"`
	Puts    []DNSRecord `json:"puts,omitempty"`
	Posts   []DNSRecord `json:"posts,omitempty"`
}

// DNSBatchResult is what the batch endpoint reports it applied. It is not a
// read-back: the zone is the truth, and the caller compares against it.
type DNSBatchResult struct {
	Deletes []DNSRecord `json:"deletes,omitempty"`
	Patches []DNSRecord `json:"patches,omitempty"`
	Puts    []DNSRecord `json:"puts,omitempty"`
	Posts   []DNSRecord `json:"posts,omitempty"`
}

// Pricing is what Cloudflare quotes for a registration.
type Pricing struct {
	Currency         string `json:"currency,omitempty"`
	RegistrationCost string `json:"registration_cost,omitempty"`
	RenewalCost      string `json:"renewal_cost,omitempty"`
}

// DomainCheck is one availability answer. Registrable is the verdict; Reason
// explains a refusal in Cloudflare's own words (an unsupported extension, a
// premium name, a name already registered).
type DomainCheck struct {
	Name        string  `json:"name"`
	Registrable bool    `json:"registrable"`
	Tier        string  `json:"tier,omitempty"`
	Reason      string  `json:"reason,omitempty"`
	Pricing     Pricing `json:"pricing,omitempty"`
}

// RegistrationAmount is the registration cost as a number, for a price limit
// that can be compared. A quote that is missing or not a number is an error,
// never a zero that would slip past a limit.
func (c DomainCheck) RegistrationAmount() (float64, error) {
	raw := strings.TrimSpace(c.Pricing.RegistrationCost)
	if raw == "" {
		return 0, fmt.Errorf("Cloudflare did not quote a registration price for %s", c.Name)
	}
	amount, err := strconv.ParseFloat(raw, 64)
	if err != nil || amount <= 0 {
		return 0, fmt.Errorf("Cloudflare quoted %q for %s, which is not a price", raw, c.Name)
	}
	return amount, nil
}

// Workflow is the status of a registration. Cloudflare runs it as a workflow,
// so the answer is a state rather than a single result.
type Workflow struct {
	Completed bool           `json:"completed"`
	State     string         `json:"state"`
	Context   map[string]any `json:"context,omitempty"`
	Error     *WorkflowError `json:"error,omitempty"`
	Links     struct {
		Resource string `json:"resource,omitempty"`
		Self     string `json:"self,omitempty"`
	} `json:"links,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

// WorkflowError explains a failed registration.
type WorkflowError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// RegistrantContact is the registrant Cloudflare records, in the shape the API
// takes. The stored profile (Config.Registrant) is converted into it at the
// edge, so the wire shape and the saved shape can differ without either
// leaking into the other.
type RegistrantContact struct {
	Email      string `json:"email"`
	Phone      string `json:"phone"`
	PostalInfo struct {
		Name         string `json:"name"`
		Organization string `json:"organization,omitempty"`
		Address      struct {
			Street      string `json:"street"`
			City        string `json:"city"`
			State       string `json:"state"`
			PostalCode  string `json:"postal_code"`
			CountryCode string `json:"country_code"`
		} `json:"address"`
	} `json:"postal_info"`
}

// RegisterRequest is one registration. Years and AutoRenew are pinned by the
// proposal; Contacts is omitted when the account has a default address book
// entry, which is Cloudflare's express mode.
type RegisterRequest struct {
	DomainName  string                       `json:"domain_name"`
	Years       int                          `json:"years,omitempty"`
	AutoRenew   bool                         `json:"auto_renew"`
	PrivacyMode string                       `json:"privacy_mode,omitempty"`
	Contacts    map[string]RegistrantContact `json:"contacts,omitempty"`
}

// ContactsFor builds the registrant contact for a connection. It returns nil
// when the connection has no profile, which is Cloudflare's express mode: the
// account's default address book entry is used instead.
func ContactsFor(cfg Config) map[string]RegistrantContact {
	if cfg.Registrant == nil {
		return nil
	}
	c := cfg.Registrant
	contact := RegistrantContact{Email: c.Email, Phone: c.Phone}
	contact.PostalInfo.Name = c.Name
	contact.PostalInfo.Organization = c.Organization
	contact.PostalInfo.Address.Street = c.Street
	contact.PostalInfo.Address.City = c.City
	contact.PostalInfo.Address.State = c.State
	contact.PostalInfo.Address.PostalCode = c.PostalCode
	contact.PostalInfo.Address.CountryCode = c.CountryCode()
	return map[string]RegistrantContact{"registrant": contact}
}

type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type envelope struct {
	Success  bool            `json:"success"`
	Errors   []apiError      `json:"errors"`
	Messages []apiError      `json:"messages"`
	Result   json.RawMessage `json:"result"`
	Info     struct {
		Page       int    `json:"page"`
		PerPage    int    `json:"per_page"`
		TotalPages int    `json:"total_pages"`
		Count      int    `json:"count"`
		TotalCount int    `json:"total_count"`
		Cursor     string `json:"cursor"`
	} `json:"result_info"`
}

// VerifyToken checks that a saved connection's token is live and reports its
// status. It is the read-only probe the dashboard uses on a saved connection.
func VerifyToken(ctx context.Context, client *http.Client, cfg Config, token string) (TokenStatus, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return TokenStatus{}, err
	}
	return verifyToken(ctx, client, norm, token)
}

// ProbeToken checks a token the operator has not saved yet. A Cloudflare
// connection always pins one account, so the token is verified against that
// account. The reply says what the token can see, which is what the operator
// needs before saving it.
func ProbeToken(ctx context.Context, client *http.Client, accountID, token string) (TokenStatus, error) {
	cfg, err := Config{AccountID: accountID}.Normalize()
	if err != nil {
		return TokenStatus{}, err
	}
	return verifyToken(ctx, client, cfg, token)
}

// verifyToken checks a token at the account endpoint, then falls back to the
// user endpoint. An account-owned token is not valid at the user endpoint and a
// user-owned token is not valid at the account endpoint, so both token types
// verify without the caller having to know which one it holds. The account
// endpoint is tried first because a connection is bound to one account.
func verifyToken(ctx context.Context, client *http.Client, cfg Config, token string) (TokenStatus, error) {
	accountPath := "/accounts/" + cfg.AccountID + "/tokens/verify"
	out, err := verifyTokenAt(ctx, client, cfg, token, accountPath)
	if err == nil {
		return out, nil
	}
	// Fall back only on a definite Cloudflare answer. A transport failure would
	// fail the user endpoint the same way, and the account error is the useful
	// one to report.
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return TokenStatus{}, err
	}
	if userOut, userErr := verifyTokenAt(ctx, client, cfg, token, "/user/tokens/verify"); userErr == nil {
		return userOut, nil
	}
	return TokenStatus{}, err
}

// verifyTokenAt performs the verify call for one endpoint and checks that the
// token is active. The path is carried into the error so a failure names the
// endpoint Cloudflare rejected.
func verifyTokenAt(ctx context.Context, client *http.Client, cfg Config, token, path string) (TokenStatus, error) {
	env, err := call(ctx, client, cfg, token, http.MethodGet, path, nil, nil)
	if err != nil {
		return TokenStatus{}, err
	}
	var out TokenStatus
	if err := json.Unmarshal(env.Result, &out); err != nil {
		return TokenStatus{}, &APIError{Method: http.MethodGet, Path: path, Message: "response was not the expected JSON"}
	}
	if !strings.EqualFold(out.Status, "active") {
		return out, &APIError{Method: http.MethodGet, Path: path, Message: "token status is " + out.Status}
	}
	return out, nil
}

// ListZones lists the zones this token can see. It is a bounded read: at most
// maxPages pages are fetched, and a truncated result says so rather than
// looking complete.
func ListZones(ctx context.Context, client *http.Client, cfg Config, token string) (ZoneSet, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return ZoneSet{}, err
	}
	out := ZoneSet{Zones: []Zone{}}
	for page := 1; ; page++ {
		env, err := call(ctx, client, norm, token, http.MethodGet, "/zones", url.Values{
			"page":     {strconv.Itoa(page)},
			"per_page": {strconv.Itoa(zonesPerPage)},
		}, nil)
		if err != nil {
			return ZoneSet{}, err
		}
		var zones []Zone
		if err := json.Unmarshal(env.Result, &zones); err != nil {
			return ZoneSet{}, &APIError{Method: http.MethodGet, Path: "/zones", Message: "response was not the expected JSON"}
		}
		out.Zones = append(out.Zones, zones...)
		if env.Info.TotalCount > 0 {
			out.TotalCount = env.Info.TotalCount
		} else {
			out.TotalCount = len(out.Zones)
		}
		if len(zones) == 0 || len(out.Zones) >= out.TotalCount {
			break
		}
		if page >= maxPages {
			out.Truncated = true
			break
		}
	}
	return out, nil
}

// ListBuckets lists the account's R2 buckets. It is a bounded read, like
// ListZones.
func ListBuckets(ctx context.Context, client *http.Client, cfg Config, token string) (BucketSet, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return BucketSet{}, err
	}
	out := BucketSet{Buckets: []Bucket{}}
	cursor := ""
	for page := 1; ; page++ {
		query := url.Values{"per_page": {strconv.Itoa(itemsPerPage)}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		env, err := call(ctx, client, norm, token, http.MethodGet, "/accounts/"+norm.AccountID+"/r2/buckets", query, nil)
		if err != nil {
			return BucketSet{}, err
		}
		buckets, next, err := decodeBuckets(env.Result)
		if err != nil {
			return BucketSet{}, &APIError{Method: http.MethodGet, Path: "/accounts/" + norm.AccountID + "/r2/buckets", Message: err.Error()}
		}
		out.Buckets = append(out.Buckets, buckets...)
		if next == "" || len(buckets) == 0 {
			break
		}
		if page >= maxPages {
			out.Truncated = true
			break
		}
		cursor = next
	}
	return out, nil
}

// decodeBuckets accepts both shapes Cloudflare has used for this endpoint: the
// current {"buckets": [...]} object and a bare array.
func decodeBuckets(raw json.RawMessage) ([]Bucket, string, error) {
	var object struct {
		Buckets []Bucket `json:"buckets"`
	}
	if err := json.Unmarshal(raw, &object); err == nil && object.Buckets != nil {
		return object.Buckets, "", nil
	}
	var list []Bucket
	if err := json.Unmarshal(raw, &list); err == nil {
		return list, "", nil
	}
	return nil, "", fmt.Errorf("response was not the expected JSON")
}

// GetBucket reads one bucket. The boolean reports whether it exists, so a
// caller can tell "absent" from "failed" without matching on an error string.
func GetBucket(ctx context.Context, client *http.Client, cfg Config, token, name string) (Bucket, bool, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Bucket{}, false, err
	}
	if err := ValidateBucketName(name); err != nil {
		return Bucket{}, false, err
	}
	path := "/accounts/" + norm.AccountID + "/r2/buckets/" + url.PathEscape(name)
	env, err := call(ctx, client, norm, token, http.MethodGet, path, nil, nil)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
			return Bucket{}, false, nil
		}
		return Bucket{}, false, err
	}
	var bucket Bucket
	if err := json.Unmarshal(env.Result, &bucket); err != nil {
		return Bucket{}, false, &APIError{Method: http.MethodGet, Path: path, Message: "response was not the expected JSON"}
	}
	if bucket.Name == "" {
		bucket.Name = name
	}
	return bucket, true, nil
}

// CreateBucket creates an R2 bucket, or reports that it already exists.
//
// The boolean is true when the bucket was already there, which makes the call
// safe to repeat: an ambiguous failure (the connection dropped after the write)
// cannot create a second bucket, because the existence check runs first and
// again after a rejected create. A name that is taken by another account is
// reported as ErrBucketNameTaken rather than as a transient failure.
func CreateBucket(ctx context.Context, client *http.Client, cfg Config, token, name, location string) (Bucket, bool, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Bucket{}, false, err
	}
	if err := ValidateBucketName(name); err != nil {
		return Bucket{}, false, err
	}
	if err := ValidateLocation(location); err != nil {
		return Bucket{}, false, err
	}
	if existing, found, err := GetBucket(ctx, client, norm, token, name); err != nil {
		return Bucket{}, false, err
	} else if found {
		return existing, true, nil
	}
	body := map[string]any{"name": name}
	if loc := NormalizeLocation(location); loc != "auto" {
		body["location"] = loc
	}
	path := "/accounts/" + norm.AccountID + "/r2/buckets"
	env, err := call(ctx, client, norm, token, http.MethodPost, path, nil, body)
	if err != nil {
		// The name may have been taken between the read and the write. Re-read
		// before reporting: if it is ours now, the postcondition holds and a
		// retry would be wrong to fail.
		if again, found, readErr := GetBucket(ctx, client, norm, token, name); readErr == nil && found {
			return again, true, nil
		}
		if nameTaken(err) {
			return Bucket{}, false, ErrBucketNameTaken
		}
		return Bucket{}, false, err
	}
	var bucket Bucket
	if err := json.Unmarshal(env.Result, &bucket); err != nil || bucket.Name == "" {
		bucket = Bucket{Name: name, Location: NormalizeLocation(location)}
	}
	return bucket, false, nil
}

// GetZoneByName reads one zone by its exact name. The boolean reports whether
// it exists, so a caller can tell "absent" from "failed" without matching on an
// error string.
func GetZoneByName(ctx context.Context, client *http.Client, cfg Config, token, name string) (Zone, bool, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Zone{}, false, err
	}
	domain, err := NormalizeDomain(name)
	if err != nil {
		return Zone{}, false, err
	}
	path := "/zones"
	env, err := call(ctx, client, norm, token, http.MethodGet, path, url.Values{
		"name":     {domain},
		"per_page": {strconv.Itoa(zonesPerPage)},
	}, nil)
	if err != nil {
		return Zone{}, false, err
	}
	var zones []Zone
	if err := json.Unmarshal(env.Result, &zones); err != nil {
		return Zone{}, false, &APIError{Method: http.MethodGet, Path: path, Message: "response was not the expected JSON"}
	}
	for _, zone := range zones {
		if strings.EqualFold(zone.Name, domain) {
			return zone, true, nil
		}
	}
	return Zone{}, false, nil
}

// CreateZone adds a zone for a domain to this account, or reports that the
// account already has one.
//
// The boolean is true when the zone was already there, which makes the call
// safe to repeat: an ambiguous failure cannot add a second zone, because the
// lookup runs first and again after a rejected create. A name owned by another
// Cloudflare account is a definite refusal, not a transient failure.
func CreateZone(ctx context.Context, client *http.Client, cfg Config, token, name string, jumpStart bool) (Zone, bool, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Zone{}, false, err
	}
	domain, err := NormalizeDomain(name)
	if err != nil {
		return Zone{}, false, err
	}
	if existing, found, err := GetZoneByName(ctx, client, norm, token, domain); err != nil {
		return Zone{}, false, err
	} else if found {
		return existing, true, nil
	}
	body := map[string]any{"name": domain, "account": map[string]string{"id": norm.AccountID}}
	if jumpStart {
		body["jump_start"] = true
	}
	path := "/zones"
	env, err := call(ctx, client, norm, token, http.MethodPost, path, nil, body)
	if err != nil {
		// The zone may have been added between the read and the write. Re-read
		// before reporting: if it is there now, the postcondition holds.
		if again, found, readErr := GetZoneByName(ctx, client, norm, token, domain); readErr == nil && found {
			return again, true, nil
		}
		if zoneTaken(err) {
			return Zone{}, false, ErrZoneNameTaken
		}
		return Zone{}, false, err
	}
	var zone Zone
	if err := json.Unmarshal(env.Result, &zone); err != nil {
		return Zone{}, false, &APIError{Method: http.MethodPost, Path: path, Message: "response was not the expected JSON"}
	}
	if zone.Name == "" {
		zone.Name = domain
	}
	return zone, false, nil
}

// ErrZoneNameTaken means the domain is already a zone in another Cloudflare
// account, which no retry can fix.
var ErrZoneNameTaken = errors.New("that domain is already a zone in another Cloudflare account")

// zoneTaken recognises Cloudflare's "zone already exists" answer. Cloudflare
// reports it as code 1061; the message check covers a renumbered reply.
func zoneTaken(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.Code == 1061 || strings.Contains(strings.ToLower(apiErr.Message), "already exists")
}

// ListDNSRecords reads every record in a zone. It is a bounded read: at most
// maxPages pages are fetched, and a truncated result says so rather than
// looking complete.
func ListDNSRecords(ctx context.Context, client *http.Client, cfg Config, token, zoneID string) ([]DNSRecord, bool, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return nil, false, err
	}
	if err := ValidateZoneID(zoneID); err != nil {
		return nil, false, err
	}
	path := "/zones/" + strings.ToLower(zoneID) + "/dns_records"
	out := []DNSRecord{}
	truncated := false
	for page := 1; ; page++ {
		env, err := call(ctx, client, norm, token, http.MethodGet, path, url.Values{
			"page":     {strconv.Itoa(page)},
			"per_page": {strconv.Itoa(dnsPerPage)},
		}, nil)
		if err != nil {
			return nil, false, err
		}
		var records []DNSRecord
		if err := json.Unmarshal(env.Result, &records); err != nil {
			return nil, false, &APIError{Method: http.MethodGet, Path: path, Message: "response was not the expected JSON"}
		}
		out = append(out, records...)
		if len(records) == 0 {
			break
		}
		total := env.Info.TotalCount
		if total == 0 {
			total = env.Info.Count
		}
		if total > 0 && len(out) >= total {
			break
		}
		if page >= maxPages {
			truncated = true
			break
		}
	}
	return out, truncated, nil
}

// ApplyDNSRecords sends one batch to a zone. Cloudflare applies it in a single
// transaction, in the order deletes, patches, puts, posts.
func ApplyDNSRecords(ctx context.Context, client *http.Client, cfg Config, token, zoneID string, batch DNSBatch) (DNSBatchResult, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return DNSBatchResult{}, err
	}
	if err := ValidateZoneID(zoneID); err != nil {
		return DNSBatchResult{}, err
	}
	path := "/zones/" + strings.ToLower(zoneID) + "/dns_records/batch"
	env, err := call(ctx, client, norm, token, http.MethodPost, path, nil, batch)
	if err != nil {
		return DNSBatchResult{}, err
	}
	var out DNSBatchResult
	if err := json.Unmarshal(env.Result, &out); err != nil {
		return DNSBatchResult{}, &APIError{Method: http.MethodPost, Path: path, Message: "response was not the expected JSON"}
	}
	return out, nil
}

// CheckDomains asks Cloudflare Registrar whether names can be registered, and
// what they would cost. It is a read: the endpoint accepts a POST body but
// creates nothing. Cloudflare caps a check at 20 names.
func CheckDomains(ctx context.Context, client *http.Client, cfg Config, token string, domains []string) ([]DomainCheck, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	if len(domains) == 0 || len(domains) > 20 {
		return nil, fmt.Errorf("check between 1 and 20 domains at a time")
	}
	clean := make([]string, 0, len(domains))
	for _, name := range domains {
		domain, err := NormalizeDomain(name)
		if err != nil {
			return nil, err
		}
		clean = append(clean, domain)
	}
	path := "/accounts/" + norm.AccountID + "/registrar/domain-check"
	env, err := call(ctx, client, norm, token, http.MethodPost, path, nil, map[string]any{"domains": clean})
	if err != nil {
		return nil, err
	}
	var out struct {
		Domains []DomainCheck `json:"domains"`
	}
	if err := json.Unmarshal(env.Result, &out); err != nil {
		return nil, &APIError{Method: http.MethodPost, Path: path, Message: "response was not the expected JSON"}
	}
	return out.Domains, nil
}

// RegisterDomain starts a registration. It asks for an immediate answer rather
// than waiting on the registry, so the gateway records a handle and polls it.
//
// This call is billable. Any error it returns may be an ErrUnconfirmed one: the
// request may have been applied and charged. A caller must re-read the
// registration before deciding anything.
func RegisterDomain(ctx context.Context, client *http.Client, cfg Config, token string, req RegisterRequest) (Workflow, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Workflow{}, err
	}
	domain, err := NormalizeDomain(req.DomainName)
	if err != nil {
		return Workflow{}, err
	}
	if err := ValidateYears(req.Years); err != nil {
		return Workflow{}, err
	}
	req.DomainName = domain
	path := "/accounts/" + norm.AccountID + "/registrar/registrations"
	env, err := callWith(ctx, client, norm, token, http.MethodPost, path, nil, req, map[string]string{"Prefer": "respond-async"})
	if err != nil {
		return Workflow{}, err
	}
	var out Workflow
	if err := json.Unmarshal(env.Result, &out); err != nil {
		return Workflow{}, &APIError{Method: http.MethodPost, Path: path, Message: "response was not the expected JSON"}
	}
	if out.State == "" {
		return Workflow{}, &APIError{Method: http.MethodPost, Path: path, Message: "the registration answer carried no state"}
	}
	return out, nil
}

// RegistrationStatus reads the state of one registration. It is the poll a
// gateway resumes after a restart, so it is also how an unconfirmed create is
// resolved without a second charge.
func RegistrationStatus(ctx context.Context, client *http.Client, cfg Config, token, domain string) (Workflow, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Workflow{}, err
	}
	name, err := NormalizeDomain(domain)
	if err != nil {
		return Workflow{}, err
	}
	path := "/accounts/" + norm.AccountID + "/registrar/registrations/" + url.PathEscape(name) + "/registration-status"
	env, err := call(ctx, client, norm, token, http.MethodGet, path, nil, nil)
	if err != nil {
		return Workflow{}, err
	}
	var out Workflow
	if err := json.Unmarshal(env.Result, &out); err != nil {
		return Workflow{}, &APIError{Method: http.MethodGet, Path: path, Message: "response was not the expected JSON"}
	}
	return out, nil
}

// nameTaken recognises R2's "name already in use" answer. Cloudflare reports it
// as code 10004; the message check covers a renumbered or proxied reply.
func nameTaken(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.Code == 10004 || strings.Contains(strings.ToLower(apiErr.Message), "already")
}

// call performs one API request against the pinned origin. Redirects are never
// followed, the body is bounded, and errors are sanitized.
func call(ctx context.Context, client *http.Client, cfg Config, token, method, path string, query url.Values, body any) (envelope, error) {
	return callWith(ctx, client, cfg, token, method, path, query, body, nil)
}

// callWith is call with extra request headers, which the registrar uses to ask
// for an immediate answer instead of waiting on a registry.
func callWith(ctx context.Context, client *http.Client, cfg Config, token, method, path string, query url.Values, body any, headers map[string]string) (envelope, error) {
	if client == nil {
		client = http.DefaultClient
	}
	if strings.TrimSpace(token) == "" {
		return envelope{}, fmt.Errorf("cloudflare API token is missing")
	}
	target := cfg.Endpoint() + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return envelope{}, fmt.Errorf("could not build the Cloudflare request")
		}
		payload = bytes.NewReader(raw)
	}
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	req, err := http.NewRequestWithContext(ctx, method, target, payload)
	if err != nil {
		return envelope{}, fmt.Errorf("could not build the Cloudflare request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "piso-cloudflare")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := pinned.Do(req)
	if err != nil {
		// The request may or may not have arrived. Saying so is what stops a
		// billable call from being retried into a second charge.
		return envelope{}, fmt.Errorf("%w: Cloudflare could not be reached", ErrUnconfirmed)
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if readErr != nil || len(raw) > maxBody {
		return envelope{}, fmt.Errorf("%w: the Cloudflare response could not be read", ErrUnconfirmed)
	}
	var env envelope
	parsed := json.Unmarshal(raw, &env) == nil
	if !parsed {
		return envelope{}, &APIError{Method: method, Path: path, Status: resp.StatusCode, Message: "response was not valid JSON"}
	}
	if resp.StatusCode >= 500 {
		return envelope{}, fmt.Errorf("%w: Cloudflare answered HTTP %d", ErrUnconfirmed, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 || !env.Success {
		if len(env.Errors) > 0 {
			return envelope{}, &APIError{Method: method, Path: path, Status: resp.StatusCode, Code: env.Errors[0].Code, Message: redact(env.Errors[0].Message, token)}
		}
		return envelope{}, &APIError{Method: method, Path: path, Status: resp.StatusCode, Message: "request was rejected"}
	}
	return env, nil
}
