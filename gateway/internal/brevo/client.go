package brevo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// maxBody bounds a response. Every reply this client reads is a small JSON
// document; anything larger is a proxy or an error page, not an API answer.
const maxBody = 8 << 20

// ErrUnconfirmed marks a call whose outcome is not known: the request may have
// reached Brevo and been applied. A caller must not retry one of these blindly,
// because a second attempt could act twice.
var ErrUnconfirmed = errors.New("the request was not confirmed; Brevo may have applied it")

// APIError is a structured upstream failure. It carries the call, Brevo's error
// code and message, and the HTTP status; it never carries the API key, the
// request headers, or a raw response body.
type APIError struct {
	Method  string
	Path    string
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	where := e.Method + " " + e.Path
	if e.Code != "" {
		return fmt.Sprintf("brevo %s failed (%s): %s", where, e.Code, e.Message)
	}
	if e.Status != 0 {
		return fmt.Sprintf("brevo %s failed: HTTP %d", where, e.Status)
	}
	return fmt.Sprintf("brevo %s failed: %s", where, e.Message)
}

// redact removes a credential from an upstream message. Brevo answers with
// structured errors rather than echoing headers, but a message that repeats the
// key must not reach the board.
func redact(message, key string) string {
	if key == "" {
		return message
	}
	return strings.ReplaceAll(message, key, "[redacted]")
}

// Domain is one sender domain. The id is left raw because the list endpoint
// returns it as a string (a Mongo ObjectId) and the create endpoint as a
// number, and nothing reads it.
type Domain struct {
	ID         json.RawMessage `json:"id,omitempty"`
	DomainName string          `json:"domain_name"`
	// DomainKey is the key the single-domain endpoint uses instead of domain_name.
	DomainKey     string `json:"domain,omitempty"`
	Authenticated bool   `json:"authenticated"`
	Verified      bool   `json:"verified,omitempty"`
	Provider      string `json:"provider,omitempty"`
}

// Name is the domain name, from whichever key the endpoint returned.
func (d Domain) Name() string {
	if d.DomainName != "" {
		return d.DomainName
	}
	return d.DomainKey
}

// DNSRecord is one record Brevo asks the operator to publish.
type DNSRecord struct {
	Type     string `json:"type"`
	Value    string `json:"value"`
	HostName string `json:"host_name"`
	Status   bool   `json:"status,omitempty"`
}

// DomainRecords is the record set Brevo returns for a domain.
type DomainRecords struct {
	DKIM      DNSRecord `json:"dkim_record"`
	BrevoCode DNSRecord `json:"brevo_code"`
	DMARC     DNSRecord `json:"dmarc_record"`
}

// DomainDetail is a domain with its record set.
type DomainDetail struct {
	Domain
	DNSRecords DomainRecords `json:"dns_records"`
}

// Sender is one authorised sending address.
type Sender struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

// Account is the read-only account probe.
type Account struct {
	Email       string `json:"email"`
	FirstName   string `json:"firstName"`
	LastName    string `json:"lastName"`
	CompanyName string `json:"companyName"`
	Relay       struct {
		Enabled bool `json:"enabled"`
		Data    struct {
			Relay    string `json:"relay"`
			Port     int    `json:"port"`
			UserName string `json:"userName"`
		} `json:"data"`
	} `json:"relay"`
}

// Verify checks that a saved connection's key is live. It is the read-only
// probe the dashboard uses on a saved connection.
func Verify(ctx context.Context, client *http.Client, cfg Config, key string) (Account, error) {
	return GetAccount(ctx, client, cfg, key)
}

// GetAccount reads the account details.
func GetAccount(ctx context.Context, client *http.Client, cfg Config, key string) (Account, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Account{}, err
	}
	raw, err := call(ctx, client, norm, key, http.MethodGet, "/account", nil, nil)
	if err != nil {
		return Account{}, err
	}
	var out Account
	if err := json.Unmarshal(raw, &out); err != nil {
		return Account{}, &APIError{Method: http.MethodGet, Path: "/account", Message: "response was not the expected JSON"}
	}
	return out, nil
}

// GetDomains lists the sender domains on the account.
func GetDomains(ctx context.Context, client *http.Client, cfg Config, key string) ([]Domain, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	raw, err := call(ctx, client, norm, key, http.MethodGet, "/senders/domains", nil, nil)
	if err != nil {
		return nil, err
	}
	var wrapper struct {
		Domains []Domain `json:"domains"`
	}
	if json.Unmarshal(raw, &wrapper) == nil && wrapper.Domains != nil {
		return wrapper.Domains, nil
	}
	var list []Domain
	if json.Unmarshal(raw, &list) == nil {
		return list, nil
	}
	return nil, &APIError{Method: http.MethodGet, Path: "/senders/domains", Message: "response was not the expected JSON"}
}

// GetDomain reads one sender domain with its DNS record set.
func GetDomain(ctx context.Context, client *http.Client, cfg Config, key, domain string) (DomainDetail, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return DomainDetail{}, err
	}
	name, err := NormalizeDomain(domain)
	if err != nil {
		return DomainDetail{}, err
	}
	raw, err := call(ctx, client, norm, key, http.MethodGet, "/senders/domains/"+url.PathEscape(name), nil, nil)
	if err != nil {
		return DomainDetail{}, err
	}
	var out DomainDetail
	if err := json.Unmarshal(raw, &out); err != nil {
		return DomainDetail{}, &APIError{Method: http.MethodGet, Path: "/senders/domains/" + name, Message: "response was not the expected JSON"}
	}
	if out.DomainName == "" {
		out.DomainName = firstNonEmptyString(out.DomainKey, name)
	}
	return out, nil
}

// CreateDomain adds a sender domain and returns the record set to publish. A
// domain that already exists is a success: it returns the existing record set
// and existed=true, so the call is idempotent.
func CreateDomain(ctx context.Context, client *http.Client, cfg Config, key, domain string) (DomainDetail, bool, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return DomainDetail{}, false, err
	}
	name, err := NormalizeDomain(domain)
	if err != nil {
		return DomainDetail{}, false, err
	}
	raw, err := call(ctx, client, norm, key, http.MethodPost, "/senders/domains", nil, map[string]string{"name": name})
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && strings.Contains(strings.ToLower(apiErr.Message), "already") {
			detail, gerr := GetDomain(ctx, client, norm, key, name)
			if gerr == nil {
				return detail, true, nil
			}
		}
		return DomainDetail{}, false, err
	}
	var out DomainDetail
	if err := json.Unmarshal(raw, &out); err != nil {
		return DomainDetail{}, false, &APIError{Method: http.MethodPost, Path: "/senders/domains", Message: "response was not the expected JSON"}
	}
	if out.DomainName == "" {
		out.DomainName = firstNonEmptyString(out.DomainKey, name)
	}
	return out, false, nil
}

// AuthenticateDomain asks Brevo to verify the domain's DNS records. The call is
// idempotent: it verifies the current records and flips the domain's
// authenticated flag on success. A 400 means the records are not visible yet,
// which the caller treats as "not ready" rather than a terminal failure.
func AuthenticateDomain(ctx context.Context, client *http.Client, cfg Config, key, domain string) error {
	norm, err := cfg.Normalize()
	if err != nil {
		return err
	}
	name, err := NormalizeDomain(domain)
	if err != nil {
		return err
	}
	_, err = call(ctx, client, norm, key, http.MethodPut, "/senders/domains/"+url.PathEscape(name)+"/authenticate", nil, nil)
	return err
}

// GetSenders lists the authorised sending addresses.
func GetSenders(ctx context.Context, client *http.Client, cfg Config, key string) ([]Sender, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	raw, err := call(ctx, client, norm, key, http.MethodGet, "/senders", nil, nil)
	if err != nil {
		return nil, err
	}
	var wrapper struct {
		Senders []Sender `json:"senders"`
	}
	if json.Unmarshal(raw, &wrapper) == nil && wrapper.Senders != nil {
		return wrapper.Senders, nil
	}
	var list []Sender
	if json.Unmarshal(raw, &list) == nil {
		return list, nil
	}
	return nil, &APIError{Method: http.MethodGet, Path: "/senders", Message: "response was not the expected JSON"}
}

// CreateSender adds an authorized from-address. A sender that already exists is
// a success: it returns the existing row and existed=true, so a retry after a
// lost response does not fail.
func CreateSender(ctx context.Context, client *http.Client, cfg Config, key, email, name string) (Sender, bool, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Sender{}, false, err
	}
	addr, err := NormalizeEmail(email)
	if err != nil {
		return Sender{}, false, err
	}
	name = strings.TrimSpace(name)
	raw, err := call(ctx, client, norm, key, http.MethodPost, "/senders", nil, map[string]string{"email": addr, "name": name})
	if err != nil {
		if IsDuplicate(err) {
			if senders, lerr := GetSenders(ctx, client, norm, key); lerr == nil {
				for _, s := range senders {
					if strings.EqualFold(s.Email, addr) {
						return s, true, nil
					}
				}
			}
		}
		return Sender{}, false, err
	}
	var out Sender
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	if out.Email == "" {
		out.Email = addr
	}
	if out.Name == "" {
		out.Name = name
	}
	return out, false, nil
}

// IsDuplicate reports whether a Brevo error means the object already exists,
// which a create treats as success.
func IsDuplicate(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		d := strings.ToLower(apiErr.Message)
		return strings.Contains(d, "already") || strings.Contains(d, "exists") || strings.Contains(d, "duplicate")
	}
	return false
}

// firstNonEmptyString returns the first non-blank value.
func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// call performs one Brevo request and returns its JSON body. The key is sent in
// the api-key header and is never logged.
func call(ctx context.Context, client *http.Client, cfg Config, key, method, path string, query url.Values, body any) (json.RawMessage, error) {
	if client == nil {
		client = http.DefaultClient
	}
	if strings.TrimSpace(key) == "" {
		return nil, fmt.Errorf("brevo API key is missing")
	}
	target := cfg.Endpoint() + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("could not build the Brevo request")
		}
		payload = bytes.NewReader(raw)
	}
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	req, err := http.NewRequestWithContext(ctx, method, target, payload)
	if err != nil {
		return nil, fmt.Errorf("could not build the Brevo request")
	}
	req.Header.Set("api-key", key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "piso-brevo")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := pinned.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: Brevo could not be reached", ErrUnconfirmed)
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if readErr != nil || len(raw) > maxBody {
		return nil, fmt.Errorf("%w: the Brevo response could not be read", ErrUnconfirmed)
	}
	if resp.StatusCode >= 500 {
		return nil, fmt.Errorf("%w: Brevo answered HTTP %d", ErrUnconfirmed, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var apiErr struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &apiErr) == nil && apiErr.Message != "" {
			return nil, &APIError{Method: method, Path: path, Status: resp.StatusCode, Code: apiErr.Code, Message: redact(apiErr.Message, key)}
		}
		return nil, &APIError{Method: method, Path: path, Status: resp.StatusCode, Message: "request was rejected"}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage("{}"), nil
	}
	if !json.Valid(raw) {
		return nil, &APIError{Method: method, Path: path, Status: resp.StatusCode, Message: "response was not valid JSON"}
	}
	return raw, nil
}
