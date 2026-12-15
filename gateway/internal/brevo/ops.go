package brevo

import (
	"errors"
	"net/http"
	"strings"
)

// Host returns the record host without the trailing dot Brevo uses in its
// display form, or "@" for the apex. A DNS plan step needs the bare label.
func (r DNSRecord) Host() string {
	h := strings.TrimSpace(r.HostName)
	h = strings.TrimSuffix(h, ".")
	if h == "" {
		return "@"
	}
	return h
}

// NotReady reports whether an authenticate failure means the domain's DNS
// records are not visible yet. Brevo answers 400 in that case, which is a wait
// rather than a terminal failure; any other error is reported as it is.
func NotReady(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status == http.StatusBadRequest
	}
	return false
}

// Records returns the domain's record set in a fixed order, skipping any record
// Brevo left empty. It is the shape a DNS plan step consumes.
func (d DomainDetail) Records() []DNSRecord {
	out := make([]DNSRecord, 0, 3)
	for _, r := range []DNSRecord{d.DNSRecords.DKIM, d.DNSRecords.BrevoCode, d.DNSRecords.DMARC} {
		if strings.TrimSpace(r.Value) != "" {
			out = append(out, r)
		}
	}
	return out
}
