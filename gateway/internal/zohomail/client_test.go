package zohomail

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

type zohoRoundTrip func(*http.Request) (*http.Response, error)

func (f zohoRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonReply(status int, body string) zohoRoundTrip {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
		}, nil
	}
}

func resetTokenCache() {
	tokenMu.Lock()
	tokenCache = map[string]tokenEntry{}
	tokenMu.Unlock()
}

func testCfg(t *testing.T) Config {
	t.Helper()
	cfg, err := (Config{ClientID: "1000.test", DataCenter: "com", OrgID: "699103332"}).Normalize()
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	return cfg
}

var testCred = Credential{ClientSecret: "secret", RefreshToken: "refresh"}

// client routes the OAuth endpoint and the API endpoint separately, counting
// token exchanges so a test can prove the cache works.
func client(api zohoRoundTrip, tokenCalls *int) *http.Client {
	return &http.Client{Transport: zohoRoundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Host, "accounts.") {
			if tokenCalls != nil {
				*tokenCalls++
			}
			return jsonReply(200, `{"access_token":"tok","expires_in":3600}`)(r)
		}
		return api(r)
	})}
}

func TestAccessTokenIsCached(t *testing.T) {
	resetTokenCache()
	calls := 0
	api := func(r *http.Request) (*http.Response, error) {
		return jsonReply(200, `{"status":{"code":200,"description":"success"},"data":{"domainVO":[{"domainName":"example.com"}]}}`)(r)
	}
	c := client(api, &calls)
	cfg := testCfg(t)
	for i := 0; i < 2; i++ {
		if _, err := GetOrg(context.Background(), c, cfg, testCred); err != nil {
			t.Fatalf("GetOrg: %v", err)
		}
	}
	if calls != 1 {
		t.Fatalf("want one token exchange, got %d", calls)
	}
}

func TestGetDomainsWrapper(t *testing.T) {
	resetTokenCache()
	api := func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/organization/699103332/domains" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		return jsonReply(200, `{"status":{"code":200},"data":{"domainVO":[{"domainName":"example.com","verificationStatus":true,"mxstatus":"active","spfstatus":true,"dkimstatus":true}]}}`)(r)
	}
	domains, err := GetDomains(context.Background(), client(api, nil), testCfg(t), testCred)
	if err != nil {
		t.Fatalf("GetDomains: %v", err)
	}
	if len(domains) != 1 || !domains[0].Verified() || !domains[0].MXActive() {
		t.Fatalf("unexpected domains %+v", domains)
	}
}

func TestAddDomainIsIdempotent(t *testing.T) {
	resetTokenCache()
	var sawGet bool
	api := func(r *http.Request) (*http.Response, error) {
		switch r.Method {
		case http.MethodPost:
			return jsonReply(200, `{"status":{"code":400,"description":"Domain already exists"},"data":{}}`)(r)
		case http.MethodGet:
			sawGet = true
			return jsonReply(200, `{"status":{"code":200},"data":{"domainName":"example.com","CNAMEVerificationCode":"zb1"}}`)(r)
		}
		return jsonReply(404, `{}`)(r)
	}
	d, existed, err := AddDomain(context.Background(), client(api, nil), testCfg(t), testCred, "example.com")
	if err != nil {
		t.Fatalf("AddDomain: %v", err)
	}
	if !existed || !sawGet || d.DomainName != "example.com" {
		t.Fatalf("want an idempotent read-back, got existed=%v sawGet=%v d=%+v", existed, sawGet, d)
	}
}

func TestVerifyModesSendMode(t *testing.T) {
	resetTokenCache()
	var gotMode string
	api := func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPut {
			t.Fatalf("unexpected method %s", r.Method)
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"mode"`) {
			t.Fatalf("no mode in body %s", body)
		}
		if strings.Contains(string(body), "verifySpfRecord") {
			gotMode = "spf"
		}
		if strings.Contains(string(body), "verifyMxRecord") {
			gotMode = "mx"
		}
		return jsonReply(200, `{"status":{"code":200},"data":{"spfstatus":true}}`)(r)
	}
	c := client(api, nil)
	if err := VerifySPF(context.Background(), c, testCfg(t), testCred, "example.com"); err != nil {
		t.Fatalf("VerifySPF: %v", err)
	}
	if gotMode != "spf" {
		t.Fatalf("want spf, got %q", gotMode)
	}
}

func TestAddDKIMReadsPublicKey(t *testing.T) {
	resetTokenCache()
	api := func(r *http.Request) (*http.Response, error) {
		return jsonReply(200, `{"status":{"code":200},"data":{"selector":"zmail","publicKey":"v=DKIM1; k=rsa; p=abc","dkimId":"9"}}`)(r)
	}
	d, err := AddDKIM(context.Background(), client(api, nil), testCfg(t), testCred, "example.com", "zmail", 2048, true)
	if err != nil {
		t.Fatalf("AddDKIM: %v", err)
	}
	if d.DKIMID != "9" || d.PublicKey == "" || d.Selector != "zmail" {
		t.Fatalf("unexpected detail %+v", d)
	}
}

func TestAddAccountPostsPayload(t *testing.T) {
	resetTokenCache()
	var path string
	api := func(r *http.Request) (*http.Response, error) {
		path = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "user@example.com") {
			t.Fatalf("payload missing address: %s", body)
		}
		return jsonReply(200, `{"status":{"code":200},"data":{"primaryEmailAddress":"user@example.com","status":true}}`)(r)
	}
	a, err := AddAccount(context.Background(), client(api, nil), testCfg(t), testCred, AddAccountRequest{PrimaryEmailAddress: "user@example.com", Password: "pw"})
	if err != nil {
		t.Fatalf("AddAccount: %v", err)
	}
	if a.PrimaryEmailAddress != "user@example.com" || path != "/api/organization/699103332/accounts" {
		t.Fatalf("unexpected account %+v path %s", a, path)
	}
}

func TestGetAccountsUsesOrgPath(t *testing.T) {
	resetTokenCache()
	api := func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/organization/699103332/accounts" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		return jsonReply(200, `{"status":{"code":200},"data":[{"primaryEmailAddress":"a@example.com","status":true}]}`)(r)
	}
	accounts, err := GetAccounts(context.Background(), client(api, nil), testCfg(t), testCred)
	if err != nil {
		t.Fatalf("GetAccounts: %v", err)
	}
	if len(accounts) != 1 || accounts[0].PrimaryEmailAddress != "a@example.com" {
		t.Fatalf("unexpected accounts %+v", accounts)
	}
}

func TestExchangeCode(t *testing.T) {
	resetTokenCache()
	var got url.Values
	c := &http.Client{Transport: zohoRoundTrip(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		got, _ = url.ParseQuery(string(body))
		return jsonReply(200, `{"access_token":"acc","refresh_token":"ref-new","expires_in":3600,"api_domain":"https://www.zohoapis.com"}`)(r)
	})}
	tok, err := ExchangeCode(context.Background(), c, testCfg(t), "cs", "code-1")
	if err != nil {
		t.Fatalf("ExchangeCode: %v", err)
	}
	if tok.RefreshToken != "ref-new" || tok.AccessToken != "acc" {
		t.Fatalf("unexpected token %+v", tok)
	}
	if got.Get("grant_type") != "authorization_code" || got.Get("code") != "code-1" || got.Get("client_secret") != "cs" {
		t.Fatalf("wrong exchange form: %v", got)
	}
	// A Self Client exchange must not send a redirect_uri.
	if got.Get("redirect_uri") != "" {
		t.Fatalf("a Self Client exchange sent redirect_uri=%q", got.Get("redirect_uri"))
	}
}

func TestExchangeCodeRequiresRefreshToken(t *testing.T) {
	resetTokenCache()
	c := &http.Client{Transport: jsonReply(200, `{"access_token":"acc"}`)}
	if _, err := ExchangeCode(context.Background(), c, testCfg(t), "cs", "code"); err == nil {
		t.Fatal("want an error when Zoho returns no refresh token")
	}
}

func TestDiscoverOrgReadsZoid(t *testing.T) {
	cases := map[string]string{
		// Zoho's real shape: the org id is nested under policyId.
		"nested policyId": `[{"primaryEmailAddress":"a@example.com","policyId":{"1082700000003462021":"home POLICY1.","zoid":3226386}}]`,
		// Some responses also carry a top-level zoid.
		"top-level zoid": `[{"primaryEmailAddress":"a@example.com","zoid":3226386}]`,
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			resetTokenCache()
			c := &http.Client{Transport: zohoRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/api/accounts" || r.Header.Get("Authorization") != "Zoho-oauthtoken acc" {
					t.Fatalf("unexpected call path=%q auth=%q", r.URL.Path, r.Header.Get("Authorization"))
				}
				return jsonReply(200, `{"status":{"code":200},"data":`+data+`}`)(r)
			})}
			org, err := DiscoverOrg(context.Background(), c, testCfg(t), "acc")
			if err != nil {
				t.Fatalf("DiscoverOrg: %v", err)
			}
			if org.Zoid != 3226386 {
				t.Fatalf("unexpected org %+v", org)
			}
		})
	}
}

func TestCallRedactsSecrets(t *testing.T) {
	resetTokenCache()
	api := func(r *http.Request) (*http.Response, error) {
		return jsonReply(200, `{"status":{"code":401,"description":"bad TOKENXYZ for SECRETXYZ and REFRESHXYZ"},"data":{}}`)(r)
	}
	c := &http.Client{Transport: zohoRoundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Host, "accounts.") {
			return jsonReply(200, `{"access_token":"TOKENXYZ","expires_in":3600}`)(r)
		}
		return api(r)
	})}
	cred := Credential{ClientSecret: "SECRETXYZ", RefreshToken: "REFRESHXYZ"}
	_, err := GetOrg(context.Background(), c, testCfg(t), cred)
	if err == nil {
		t.Fatal("want an error")
	}
	for _, secret := range []string{"TOKENXYZ", "SECRETXYZ", "REFRESHXYZ"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaked %s: %v", secret, err)
		}
	}
}
