package zohomail

import "strings"

// Record is one DNS record a plan step publishes. Host is the bare label, with
// "@" for the apex.
type Record struct {
	Type     string `json:"type"`
	Host     string `json:"host"`
	Value    string `json:"value"`
	Priority int    `json:"priority,omitempty"`
}

// Zoho's fixed mail records. The MX hosts and the SPF include are the same in
// every data center; only the verification and DKIM suffixes differ.
const (
	MXHost1  = "mx.zoho.com"
	MXHost2  = "mx2.zoho.com"
	MXHost3  = "mx3.zoho.com"
	SPFValue = "v=spf1 include:zohomail.com ~all"
)

// MailRecords returns the MX and SPF records every Zoho mail domain needs.
func (c Config) MailRecords() []Record {
	return []Record{
		{Type: "MX", Host: "@", Value: MXHost1, Priority: 10},
		{Type: "MX", Host: "@", Value: MXHost2, Priority: 20},
		{Type: "MX", Host: "@", Value: MXHost3, Priority: 50},
		{Type: "TXT", Host: "@", Value: SPFValue},
	}
}

// VerificationRecords returns the domain-verification record Zoho expects. The
// code comes from the domain record; the suffix is the data center's. A domain
// that Zoho already verified still returns its code, so the caller can publish
// it without a second read.
func (c Config) VerificationRecords(d Domain) []Record {
	code := strings.TrimSpace(d.CNAMEVerificationCode)
	if code == "" {
		code = strings.TrimSpace(d.HTMLVerificationCode)
	}
	if code == "" {
		return nil
	}
	suffix := c.verifySuffix()
	if suffix == "" {
		return nil
	}
	return []Record{{Type: "TXT", Host: "@", Value: "zoho-verification=" + code + ".zmverify." + suffix}}
}

// DKIMRecord returns the DKIM TXT record for a selector and the public key
// Zoho issued. A DKIM TXT record is not a fixed value, so it is pinned from the
// add-DKIM response rather than guessed.
func DKIMRecord(selector, publicKey string) Record {
	host := strings.TrimSpace(selector)
	if host == "" {
		host = "zmail"
	}
	if !strings.HasSuffix(host, "._domainkey") {
		host += "._domainkey"
	}
	return Record{Type: "TXT", Host: host, Value: strings.TrimSpace(publicKey)}
}
