package zohomail

import (
	"strings"
	"testing"
)

func TestConfigNormalize(t *testing.T) {
	cfg, err := (Config{ClientID: "1000.abc", DataCenter: "EU", OrgID: "699103332", Allow: []string{OpDomainWrite}}).Normalize()
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if cfg.DataCenter != "eu" || cfg.MailHostURL() != "https://mail.zoho.eu" || cfg.AccountsURL() != "https://accounts.zoho.eu" {
		t.Fatalf("unexpected hosts: %+v", cfg)
	}
	if len(cfg.AllowedHosts()) != 2 {
		t.Fatalf("want both hosts, got %v", cfg.AllowedHosts())
	}
	if cfg.AllowedHost() != "mail.zoho.eu" {
		t.Fatalf("unexpected AllowedHost %q", cfg.AllowedHost())
	}
	if cfg.verifySuffix() != "zoho.eu" {
		t.Fatalf("unexpected verify suffix %q", cfg.verifySuffix())
	}
}

func TestConfigRejectsBadInput(t *testing.T) {
	cases := []Config{
		{DataCenter: "com", OrgID: "1234"},                  // no client id
		{ClientID: "x", DataCenter: "mars", OrgID: "1234"},  // unknown dc
		{ClientID: "x", DataCenter: "com", OrgID: "notnum"}, // bad org
		{ClientID: "x", DataCenter: "com", OrgID: "1234", Allow: []string{"launch"}},
	}
	for i, c := range cases {
		if _, err := c.Normalize(); err == nil {
			t.Fatalf("case %d: want an error for %+v", i, c)
		}
	}
}

func TestConfigPermitsReadAlways(t *testing.T) {
	cfg, _ := (Config{ClientID: "x", DataCenter: "com", OrgID: "1234"}).Normalize()
	if !cfg.Permits(OpRead) {
		t.Fatal("read must always be permitted")
	}
	if cfg.Permits(OpMailboxCreate) {
		t.Fatal("mailbox create must be denied without a grant")
	}
	granted, _ := (Config{ClientID: "x", DataCenter: "com", OrgID: "1234", Allow: []string{OpMailboxCreate}}).Normalize()
	if !granted.Permits(OpMailboxCreate) {
		t.Fatal("mailbox create must be permitted when granted")
	}
}

func TestCredentialRoundTrip(t *testing.T) {
	plain, err := EncodeCredential(Credential{ClientSecret: "s", RefreshToken: "r"})
	if err != nil {
		t.Fatalf("EncodeCredential: %v", err)
	}
	cred, err := DecodeCredential(plain)
	if err != nil || cred.ClientSecret != "s" || cred.RefreshToken != "r" {
		t.Fatalf("unexpected credential %+v (%v)", cred, err)
	}
	if _, err := DecodeCredential(`{"clientSecret":"s"}`); err == nil {
		t.Fatal("want an error for a credential without a refresh token")
	}
}

func TestBundleRoundTrip(t *testing.T) {
	cfg, _ := (Config{ClientID: "x", DataCenter: "com", OrgID: "1234", Allow: []string{OpDomainWrite}}).Normalize()
	plain, err := Encode(cfg, Credential{ClientSecret: "s", RefreshToken: "r"}, []string{"piso"})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	b, err := Decode(plain)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if b.Credential.RefreshToken != "r" || len(b.Workers) != 1 || !b.Config.Permits(OpDomainWrite) {
		t.Fatalf("unexpected bundle %+v", b)
	}
}

func TestNormalizeAddress(t *testing.T) {
	got, err := NormalizeAddress("User@Example.com", "example.com")
	if err != nil || got != "user@example.com" {
		t.Fatalf("want user@example.com, got %q (%v)", got, err)
	}
	if _, err := NormalizeAddress("user@other.com", "example.com"); err == nil {
		t.Fatal("want an error for an address off the domain")
	}
	if _, err := NormalizeAddress("nope", ""); err == nil {
		t.Fatal("want an error for a non-address")
	}
}

func TestMailAndVerificationRecords(t *testing.T) {
	cfg, _ := (Config{ClientID: "x", DataCenter: "com", OrgID: "1234"}).Normalize()
	mail := cfg.MailRecords()
	if len(mail) != 4 {
		t.Fatalf("want 3 MX + 1 SPF, got %d", len(mail))
	}
	ver := cfg.VerificationRecords(Domain{CNAMEVerificationCode: "zb123"})
	if len(ver) != 1 || ver[0].Value != "zoho-verification=zb123.zmverify.zoho.com" {
		t.Fatalf("unexpected verification record %+v", ver)
	}
	dkim := DKIMRecord("zmail", "v=DKIM1; k=rsa; p=abc")
	if dkim.Host != "zmail._domainkey" || !strings.HasPrefix(dkim.Value, "v=DKIM1") {
		t.Fatalf("unexpected DKIM record %+v", dkim)
	}
	if DKIMRecord("", "k").Host != "zmail._domainkey" {
		t.Fatal("an empty selector must default to zmail")
	}
}
