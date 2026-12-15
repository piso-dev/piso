package zohomail

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxBody bounds a response. Every reply this client reads is a small JSON
// document; anything larger is a proxy or an error page, not an API answer.
const maxBody = 8 << 20

// Timeout bounds one Zoho API call.
const Timeout = 30 * time.Second

// ErrUnconfirmed marks a call whose outcome is not known: the request may have
// reached Zoho and been applied.
var ErrUnconfirmed = errors.New("the request was not confirmed; Zoho may have applied it")

// APIError is a structured upstream failure. It carries the call, Zoho's error
// code and description, and the HTTP status; it never carries the credential,
// the access token, or a raw response body.
type APIError struct {
	Method      string
	Path        string
	Status      int
	Code        int
	Description string
}

func (e *APIError) Error() string {
	where := e.Method + " " + e.Path
	if e.Code != 0 {
		return fmt.Sprintf("zoho %s failed (%d): %s", where, e.Code, e.Description)
	}
	if e.Status != 0 {
		return fmt.Sprintf("zoho %s failed: HTTP %d", where, e.Status)
	}
	return fmt.Sprintf("zoho %s failed: %s", where, e.Description)
}

// redact removes a credential from an upstream message.
func redact(message string, secrets ...string) string {
	for _, s := range secrets {
		if s != "" {
			message = strings.ReplaceAll(message, s, "[redacted]")
		}
	}
	return message
}

// envelope is Zoho's uniform response shape.
type envelope struct {
	Status struct {
		Code        int    `json:"code"`
		Description string `json:"description"`
	} `json:"status"`
	Data json.RawMessage `json:"data"`
}

// Org is what the probe and the organization read return. Zoho's
// organization-details endpoint needs a partner scope, so this is built from
// the organization's domain list instead of a summary document.
type Org struct {
	Zoid    int64    `json:"zoid"`
	Domains []Domain `json:"domains,omitempty"`
}

// DKIMDetail is one DKIM key on a domain.
type DKIMDetail struct {
	Selector   string `json:"selector"`
	PublicKey  string `json:"publicKey"`
	IsDefault  bool   `json:"isDefault"`
	IsVerified bool   `json:"isVerified"`
	DKIMID     string `json:"dkimId"`
}

// Domain is one mail domain.
type Domain struct {
	DomainName            string       `json:"domainName"`
	DomainID              string       `json:"domainId"`
	Zoid                  int64        `json:"zoid"`
	MXStatus              string       `json:"mxstatus"`
	SPFStatus             bool         `json:"spfstatus"`
	DKIMStatus            bool         `json:"dkimstatus"`
	VerificationStatus    bool         `json:"verificationStatus"`
	CNAMEVerificationCode string       `json:"CNAMEVerificationCode"`
	HTMLVerificationCode  string       `json:"HTMLVerificationCode"`
	DKIMDetailList        []DKIMDetail `json:"dkimDetailList"`
	CreatedTime           int64        `json:"createdTime"`
	IsExpired             bool         `json:"isExpired"`
}

// Verified reports whether Zoho considers the domain verified.
func (d Domain) Verified() bool { return d.VerificationStatus }

// MXActive reports whether Zoho considers the MX record correct. Zoho reports
// the MX state as a string, unlike the SPF and DKIM booleans.
func (d Domain) MXActive() bool { return strings.EqualFold(strings.TrimSpace(d.MXStatus), "active") }

// Account is one mailbox.
type Account struct {
	PrimaryEmailAddress string `json:"primaryEmailAddress"`
	DisplayName         string `json:"displayName"`
	FirstName           string `json:"firstName"`
	LastName            string `json:"lastName"`
	Status              bool   `json:"status"`
	MailboxStatus       string `json:"mailboxStatus"`
	Zoid                int64  `json:"zoid"`
	// PolicyID carries the organization id under "zoid" in the account-level
	// list, alongside arbitrary policy keys.
	PolicyID struct {
		Zoid int64 `json:"zoid"`
	} `json:"policyId"`
}

// OrganizationID returns the account's organization id. The account-level list
// nests it under policyId.zoid; some responses also carry a top-level zoid.
func (a Account) OrganizationID() int64 {
	if a.Zoid != 0 {
		return a.Zoid
	}
	return a.PolicyID.Zoid
}

// AddAccountRequest is the add-user payload.
type AddAccountRequest struct {
	PrimaryEmailAddress string `json:"primaryEmailAddress"`
	Password            string `json:"password"`
	FirstName           string `json:"firstName,omitempty"`
	LastName            string `json:"lastName,omitempty"`
	DisplayName         string `json:"displayName,omitempty"`
	Role                string `json:"role,omitempty"`
	OneTimePassword     bool   `json:"oneTimePassword,omitempty"`
	Country             string `json:"country,omitempty"`
	Language            string `json:"language,omitempty"`
	TimeZone            string `json:"timeZone,omitempty"`
}

// tokenEntry is one cached access token.
type tokenEntry struct {
	token   string
	expires time.Time
}

var (
	tokenMu    sync.Mutex
	tokenCache = map[string]tokenEntry{}
)

// accessToken returns a live access token, exchanging the refresh token when
// the cache is cold or stale. The cache key includes a hash of the refresh
// token, so two connections never share a token.
func accessToken(ctx context.Context, client *http.Client, cfg Config, cred Credential) (string, error) {
	sum := sha256.Sum256([]byte(cred.RefreshToken))
	key := cfg.ClientID + "|" + cfg.DataCenter + "|" + hex.EncodeToString(sum[:8])
	tokenMu.Lock()
	if t, ok := tokenCache[key]; ok && time.Now().Before(t.expires) {
		tokenMu.Unlock()
		return t.token, nil
	}
	tokenMu.Unlock()

	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {cfg.ClientID},
		"client_secret": {cred.ClientSecret},
		"refresh_token": {cred.RefreshToken},
	}
	out, err := postToken(ctx, client, cfg, form, cred.ClientSecret, cred.RefreshToken)
	if err != nil {
		return "", err
	}
	ttl := time.Duration(out.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = time.Hour
	}
	// Refresh a minute early, so a call never races the expiry.
	tokenMu.Lock()
	tokenCache[key] = tokenEntry{token: out.AccessToken, expires: time.Now().Add(ttl - time.Minute)}
	tokenMu.Unlock()
	return out.AccessToken, nil
}

// Token is the result of an OAuth code exchange.
type Token struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	APIDomain    string `json:"api_domain,omitempty"`
}

// ExchangeCode trades a one-time authorization code for an access token and a
// refresh token. It is the Self Client code flow; no redirect URI is needed.
func ExchangeCode(ctx context.Context, client *http.Client, cfg Config, clientSecret, code string) (Token, error) {
	if strings.TrimSpace(clientSecret) == "" {
		return Token{}, fmt.Errorf("the client secret is required")
	}
	if strings.TrimSpace(code) == "" {
		return Token{}, fmt.Errorf("the authorization code is required")
	}
	out, err := postToken(ctx, client, cfg, url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {cfg.ClientID},
		"client_secret": {strings.TrimSpace(clientSecret)},
		"code":          {strings.TrimSpace(code)},
	}, clientSecret, code)
	if err != nil {
		return Token{}, err
	}
	if out.RefreshToken == "" {
		return Token{}, &APIError{Method: http.MethodPost, Path: "/oauth/v2/token", Description: "Zoho did not return a refresh token; the client must be a Self Client, not a Web client"}
	}
	return Token{
		AccessToken:  out.AccessToken,
		RefreshToken: out.RefreshToken,
		ExpiresIn:    out.ExpiresIn,
		APIDomain:    out.APIDomain,
	}, nil
}

// tokenResponse is Zoho's OAuth token reply.
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	APIDomain    string `json:"api_domain"`
	Error        string `json:"error"`
}

// postToken performs one OAuth token call at the accounts host and returns the
// parsed reply. The secrets are redacted from any upstream message.
func postToken(ctx context.Context, client *http.Client, cfg Config, form url.Values, secrets ...string) (tokenResponse, error) {
	target := cfg.AccountsURL() + "/oauth/v2/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResponse{}, fmt.Errorf("could not build the Zoho token request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "piso-zohomail")
	if client == nil {
		client = http.DefaultClient
	}
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := pinned.Do(req)
	if err != nil {
		return tokenResponse{}, fmt.Errorf("%w: Zoho OAuth could not be reached", ErrUnconfirmed)
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if readErr != nil || len(raw) > maxBody {
		return tokenResponse{}, fmt.Errorf("%w: the Zoho OAuth response could not be read", ErrUnconfirmed)
	}
	if resp.StatusCode >= 500 {
		return tokenResponse{}, fmt.Errorf("%w: Zoho OAuth answered HTTP %d", ErrUnconfirmed, resp.StatusCode)
	}
	var out tokenResponse
	if json.Unmarshal(raw, &out) != nil {
		return tokenResponse{}, &APIError{Method: http.MethodPost, Path: "/oauth/v2/token", Status: resp.StatusCode, Description: "response was not valid JSON"}
	}
	if out.Error != "" {
		return tokenResponse{}, &APIError{Method: http.MethodPost, Path: "/oauth/v2/token", Status: resp.StatusCode, Description: redact(out.Error, secrets...)}
	}
	if out.AccessToken == "" {
		return tokenResponse{}, &APIError{Method: http.MethodPost, Path: "/oauth/v2/token", Status: resp.StatusCode, Description: "Zoho did not return an access token"}
	}
	return out, nil
}

// call performs one authenticated Zoho request and returns its data field.
func call(ctx context.Context, client *http.Client, cfg Config, cred Credential, method, path string, body any) (json.RawMessage, error) {
	token, err := accessToken(ctx, client, cfg, cred)
	if err != nil {
		return nil, err
	}
	return callWithToken(ctx, client, cfg, token, method, path, body, cred.ClientSecret, cred.RefreshToken)
}

// callWithToken performs one Zoho request with an access token that is already
// held, for a caller that just minted one (the code exchange) and wants to read
// the organization before the connection is saved.
func callWithToken(ctx context.Context, client *http.Client, cfg Config, token, method, path string, body any, secrets ...string) (json.RawMessage, error) {
	if client == nil {
		client = http.DefaultClient
	}
	target := cfg.MailHostURL() + "/api" + path
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("could not build the Zoho request")
		}
		payload = bytes.NewReader(raw)
	}
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, method, target, payload)
	if err != nil {
		return nil, fmt.Errorf("could not build the Zoho request")
	}
	req.Header.Set("Authorization", "Zoho-oauthtoken "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "piso-zohomail")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := pinned.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: Zoho could not be reached", ErrUnconfirmed)
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if readErr != nil || len(raw) > maxBody {
		return nil, fmt.Errorf("%w: the Zoho response could not be read", ErrUnconfirmed)
	}
	if resp.StatusCode >= 500 {
		return nil, fmt.Errorf("%w: Zoho answered HTTP %d", ErrUnconfirmed, resp.StatusCode)
	}
	var env envelope
	if json.Unmarshal(raw, &env) != nil {
		return nil, &APIError{Method: method, Path: path, Status: resp.StatusCode, Description: "response was not valid JSON"}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 || (env.Status.Code != 0 && (env.Status.Code < 200 || env.Status.Code > 299)) {
		code := env.Status.Code
		desc := redact(env.Status.Description, append([]string{token}, secrets...)...)
		if desc == "" {
			// Zoho sometimes answers with a bare error object instead of the
			// usual status envelope; surface its text so a 401 is diagnosable.
			var alt struct {
				Error   string `json:"error"`
				Message string `json:"message"`
			}
			if json.Unmarshal(raw, &alt) == nil {
				desc = alt.Message
				if desc == "" {
					desc = alt.Error
				}
			}
			desc = redact(desc, append([]string{token}, secrets...)...)
		}
		if desc == "" {
			desc = "request was rejected"
		}
		return nil, &APIError{Method: method, Path: path, Status: resp.StatusCode, Code: code, Description: desc}
	}
	return env.Data, nil
}

// GetOrg confirms the organization is reachable and returns its mail domains.
// It uses the domain list, whose scope (ZohoMail.organization.domains.ALL) a
// Self Client can grant; the organization-details endpoint needs a partner
// scope, so a normal token is refused with HTTP 401.
func GetOrg(ctx context.Context, client *http.Client, cfg Config, cred Credential) (Org, error) {
	domains, err := GetDomains(ctx, client, cfg, cred)
	if err != nil {
		return Org{}, err
	}
	zoid, _ := strconv.ParseInt(strings.TrimSpace(cfg.OrgID), 10, 64)
	return Org{Zoid: zoid, Domains: domains}, nil
}

// DiscoverOrg reads the organization id attached to an access token. It uses
// the account-level list, whose scope (ZohoMail.accounts.READ) any account can
// grant; the organization-details endpoint needs a partner scope. A Self Client
// can therefore learn its zoid before the connection is saved.
func DiscoverOrg(ctx context.Context, client *http.Client, cfg Config, accessToken string) (Org, error) {
	if strings.TrimSpace(accessToken) == "" {
		return Org{}, fmt.Errorf("an access token is required")
	}
	raw, err := callWithToken(ctx, client, cfg, accessToken, http.MethodGet, "/accounts", nil)
	if err != nil {
		return Org{}, err
	}
	var accounts []Account
	if json.Unmarshal(raw, &accounts) != nil {
		// A future response may wrap the list.
		var wrapper struct {
			Accounts []Account `json:"accounts"`
		}
		if json.Unmarshal(raw, &wrapper) != nil || wrapper.Accounts == nil {
			return Org{}, &APIError{Method: http.MethodGet, Path: "/accounts", Description: "response was not the expected JSON"}
		}
		accounts = wrapper.Accounts
	}
	for _, a := range accounts {
		if zoid := a.OrganizationID(); zoid != 0 {
			return Org{Zoid: zoid}, nil
		}
	}
	return Org{}, fmt.Errorf("no organization id was found for this credential")
}

// Verify checks that a saved connection is live.
func Verify(ctx context.Context, client *http.Client, cfg Config, cred Credential) (Org, error) {
	return GetOrg(ctx, client, cfg, cred)
}

// GetDomains lists the organization's mail domains.
func GetDomains(ctx context.Context, client *http.Client, cfg Config, cred Credential) ([]Domain, error) {
	raw, err := call(ctx, client, cfg, cred, http.MethodGet, "/organization/"+url.PathEscape(cfg.OrgID)+"/domains", nil)
	if err != nil {
		return nil, err
	}
	return decodeDomains(raw)
}

func decodeDomains(raw json.RawMessage) ([]Domain, error) {
	var wrapper struct {
		DomainVO []Domain `json:"domainVO"`
	}
	if json.Unmarshal(raw, &wrapper) == nil && wrapper.DomainVO != nil {
		return wrapper.DomainVO, nil
	}
	var list []Domain
	if json.Unmarshal(raw, &list) == nil {
		return list, nil
	}
	return nil, &APIError{Method: http.MethodGet, Path: "/domains", Description: "response was not the expected JSON"}
}

// GetDomain reads one domain with its record status and DKIM detail list.
func GetDomain(ctx context.Context, client *http.Client, cfg Config, cred Credential, domain string) (Domain, error) {
	name, err := NormalizeDomain(domain)
	if err != nil {
		return Domain{}, err
	}
	raw, err := call(ctx, client, cfg, cred, http.MethodGet, "/organization/"+url.PathEscape(cfg.OrgID)+"/domains/"+url.PathEscape(name), nil)
	if err != nil {
		return Domain{}, err
	}
	var out Domain
	if err := json.Unmarshal(raw, &out); err != nil {
		return Domain{}, &APIError{Method: http.MethodGet, Path: "/domains/" + name, Description: "response was not the expected JSON"}
	}
	if out.DomainName == "" {
		out.DomainName = name
	}
	return out, nil
}

// AddDomain adds a domain to the organization. A domain that already exists is
// a success: it returns the existing record and existed=true, so the call is
// idempotent.
func AddDomain(ctx context.Context, client *http.Client, cfg Config, cred Credential, domain string) (Domain, bool, error) {
	name, err := NormalizeDomain(domain)
	if err != nil {
		return Domain{}, false, err
	}
	raw, err := call(ctx, client, cfg, cred, http.MethodPost, "/organization/"+url.PathEscape(cfg.OrgID)+"/domains", map[string]string{"domainName": name})
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && strings.Contains(strings.ToLower(apiErr.Description), "already") {
			existing, gerr := GetDomain(ctx, client, cfg, cred, name)
			if gerr == nil {
				return existing, true, nil
			}
		}
		return Domain{}, false, err
	}
	var out Domain
	if err := json.Unmarshal(raw, &out); err != nil {
		return Domain{}, false, &APIError{Method: http.MethodPost, Path: "/domains", Description: "response was not the expected JSON"}
	}
	if out.DomainName == "" {
		out.DomainName = name
	}
	return out, false, nil
}

// VerifyDomain asks Zoho to verify the domain by one method.
func VerifyDomain(ctx context.Context, client *http.Client, cfg Config, cred Credential, domain, mode string) error {
	name, err := NormalizeDomain(domain)
	if err != nil {
		return err
	}
	if mode == "" {
		mode = "verifyDomainByTXT"
	}
	_, err = call(ctx, client, cfg, cred, http.MethodPut, "/organization/"+url.PathEscape(cfg.OrgID)+"/domains/"+url.PathEscape(name), map[string]string{"mode": mode})
	return err
}

// VerifyMX asks Zoho to verify the domain's MX records.
func VerifyMX(ctx context.Context, client *http.Client, cfg Config, cred Credential, domain string) error {
	return verifyMode(ctx, client, cfg, cred, domain, "verifyMxRecord")
}

// VerifySPF asks Zoho to verify the domain's SPF record.
func VerifySPF(ctx context.Context, client *http.Client, cfg Config, cred Credential, domain string) error {
	return verifyMode(ctx, client, cfg, cred, domain, "verifySpfRecord")
}

func verifyMode(ctx context.Context, client *http.Client, cfg Config, cred Credential, domain, mode string) error {
	name, err := NormalizeDomain(domain)
	if err != nil {
		return err
	}
	_, err = call(ctx, client, cfg, cred, http.MethodPut, "/organization/"+url.PathEscape(cfg.OrgID)+"/domains/"+url.PathEscape(name), map[string]string{"mode": mode})
	return err
}

// AddDKIM asks Zoho to create a DKIM key for a selector and returns it. The
// public key is what the operator publishes; Zoho generates it.
func AddDKIM(ctx context.Context, client *http.Client, cfg Config, cred Credential, domain, selector string, keySize int, isDefault bool) (DKIMDetail, error) {
	name, err := NormalizeDomain(domain)
	if err != nil {
		return DKIMDetail{}, err
	}
	if strings.TrimSpace(selector) == "" {
		selector = "zmail"
	}
	if keySize != 1024 && keySize != 2048 {
		keySize = 2048
	}
	raw, err := call(ctx, client, cfg, cred, http.MethodPut, "/organization/"+url.PathEscape(cfg.OrgID)+"/domains/"+url.PathEscape(name), map[string]any{
		"mode": "addDkimDetail", "selector": selector, "keySize": keySize, "isDefault": isDefault,
	})
	if err != nil {
		return DKIMDetail{}, err
	}
	var out DKIMDetail
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	if out.Selector == "" {
		out.Selector = selector
	}
	return out, nil
}

// VerifyDKIM asks Zoho to verify a DKIM key by id.
func VerifyDKIM(ctx context.Context, client *http.Client, cfg Config, cred Credential, domain, dkimID string) error {
	name, err := NormalizeDomain(domain)
	if err != nil {
		return err
	}
	_, err = call(ctx, client, cfg, cred, http.MethodPut, "/organization/"+url.PathEscape(cfg.OrgID)+"/domains/"+url.PathEscape(name), map[string]string{
		"mode": "verifyDkimKey", "dkimId": strings.TrimSpace(dkimID),
	})
	return err
}

// GetAccounts lists the mailboxes in the organization. The org-scoped path is
// the admin view; the account-level /accounts path lists only the caller's own
// accounts.
func GetAccounts(ctx context.Context, client *http.Client, cfg Config, cred Credential) ([]Account, error) {
	raw, err := call(ctx, client, cfg, cred, http.MethodGet, "/organization/"+url.PathEscape(cfg.OrgID)+"/accounts", nil)
	if err != nil {
		return nil, err
	}
	var list []Account
	if json.Unmarshal(raw, &list) == nil {
		return list, nil
	}
	var wrapper struct {
		Accounts []Account `json:"accounts"`
	}
	if json.Unmarshal(raw, &wrapper) == nil && wrapper.Accounts != nil {
		return wrapper.Accounts, nil
	}
	return nil, &APIError{Method: http.MethodGet, Path: "/accounts", Description: "response was not the expected JSON"}
}

// AddAccount creates one mailbox.
func AddAccount(ctx context.Context, client *http.Client, cfg Config, cred Credential, req AddAccountRequest) (Account, error) {
	raw, err := call(ctx, client, cfg, cred, http.MethodPost, "/organization/"+url.PathEscape(cfg.OrgID)+"/accounts", req)
	if err != nil {
		return Account{}, err
	}
	var out Account
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	if out.PrimaryEmailAddress == "" {
		out.PrimaryEmailAddress = req.PrimaryEmailAddress
	}
	return out, nil
}

// IsDuplicate reports whether an error means the object already exists, which a
// create call treats as success.
func IsDuplicate(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		d := strings.ToLower(apiErr.Description)
		return strings.Contains(d, "already") || strings.Contains(d, "exists") || strings.Contains(d, "duplicate")
	}
	return false
}
