package cloudflare

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// recordTypes is the set a proposal may name. It is an allowlist rather than a
// denylist so a type Cloudflare adds later has to be considered before it can
// be written through the gateway.
var recordTypes = map[string]bool{
	"A": true, "AAAA": true, "CAA": true, "CNAME": true, "DNSKEY": true,
	"DS": true, "HTTPS": true, "MX": true, "NS": true, "PTR": true,
	"SOA": true, "SRV": true, "SVCB": true, "TLSA": true, "TXT": true, "URI": true,
}

// proxiedTypes are the record types Cloudflare can serve through its proxy.
var proxiedTypes = map[string]bool{"A": true, "AAAA": true, "CNAME": true}

// priorityTypes are the record types that carry a priority value.
var priorityTypes = map[string]bool{"MX": true, "SRV": true, "URI": true}

// immutableTypes are records Cloudflare manages for the zone. A proposal may
// not create, change or delete them: they are how the zone itself resolves, so
// a mistake there takes the whole zone down rather than one name.
var immutableTypes = map[string]bool{"SOA": true, "NS": true}

// ManagedByCloudflare reports whether a record type is the zone's own. It
// answers for a type read from a zone, which is why it is separate from
// ValidateRecord.
func ManagedByCloudflare(recordType string) bool {
	return immutableTypes[strings.ToUpper(strings.TrimSpace(recordType))]
}

// NormalizeRecord lower-cases a record's type and name and fills the defaults
// Cloudflare applies, so the pinned proposal says exactly what will be written.
func NormalizeRecord(r DNSRecord) DNSRecord {
	r.Type = strings.ToUpper(strings.TrimSpace(r.Type))
	r.Name = strings.ToLower(strings.TrimSpace(r.Name))
	r.Content = strings.TrimSpace(r.Content)
	r.Comment = strings.TrimSpace(r.Comment)
	if r.TTL == 0 {
		r.TTL = 1 // 1 means "automatic" to Cloudflare.
	}
	if !proxiedTypes[r.Type] {
		r.Proxied = nil
	}
	if !priorityTypes[r.Type] {
		r.Priority = nil
	}
	return r
}

// ValidateRecord rejects a record Cloudflare would refuse, before a human is
// asked to approve anything. It refuses the zone's own records outright: a
// proposal that could delete the apex NS or SOA record could take the zone off
// the air, and no DNS change is worth that risk.
func ValidateRecord(r DNSRecord) error {
	rec := NormalizeRecord(r)
	if rec.Type == "" {
		return fmt.Errorf("each record needs a type")
	}
	if !recordTypes[rec.Type] {
		return fmt.Errorf("%s is not a record type Cloudflare accepts", rec.Type)
	}
	if immutableTypes[rec.Type] {
		return fmt.Errorf("%s records are managed by Cloudflare and cannot be proposed", rec.Type)
	}
	if rec.Name == "" {
		return fmt.Errorf("each record needs a name; use @ for the zone itself")
	}
	if !validRecordName(rec.Name) {
		return fmt.Errorf("%s is not a record name", rec.Name)
	}
	if rec.Content == "" {
		return fmt.Errorf("the %s record for %s needs content", rec.Type, rec.Name)
	}
	if utf8.RuneCountInString(rec.Content) > 2048 {
		return fmt.Errorf("the %s record for %s has content that is too long", rec.Type, rec.Name)
	}
	if rec.TTL != 1 && (rec.TTL < 60 || rec.TTL > 86400) {
		return fmt.Errorf("the TTL for %s must be 1 (automatic) or between 60 and 86400 seconds", rec.Name)
	}
	if rec.Proxied != nil && !proxiedTypes[rec.Type] {
		return fmt.Errorf("%s records cannot be proxied", rec.Type)
	}
	if rec.Priority != nil {
		if !priorityTypes[rec.Type] {
			return fmt.Errorf("%s records do not carry a priority", rec.Type)
		}
		if *rec.Priority < 0 || *rec.Priority > 65535 {
			return fmt.Errorf("the priority for %s must be between 0 and 65535", rec.Name)
		}
	}
	return nil
}

// labelRe matches one DNS label.
var labelRe = regexp.MustCompile(`^[a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?$`)

// validRecordName accepts the apex marker, a single label, a relative name, or
// a fully qualified name.
func validRecordName(name string) bool {
	if name == "@" {
		return true
	}
	if strings.ContainsAny(name, " \t/\\?#") {
		return false
	}
	if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") {
		return false
	}
	if len(name) > 255 {
		return false
	}
	return strings.Contains(name, ".") || labelRe.MatchString(name)
}

// RecordsRevision is a short digest of a record set. A proposal pins the digest
// of the zone it was built against; execution re-reads the zone and refuses if
// the digest moved, so an approval can never overwrite a change nobody saw.
//
// The record id is deliberately excluded. A record deleted and recreated with
// the same content is the same record as far as a proposal is concerned, and
// including the id would turn that into a spurious conflict.
func RecordsRevision(records []DNSRecord) string {
	lines := make([]string, 0, len(records))
	for _, r := range records {
		rec := NormalizeRecord(r)
		lines = append(lines, strings.Join([]string{
			rec.Type,
			rec.Name,
			rec.Content,
			strconv.Itoa(rec.TTL),
			proxiedValue(rec.Proxied),
			priorityValue(rec.Priority),
		}, "\x1f"))
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])[:16]
}

func proxiedValue(p *bool) string {
	if p == nil {
		return "unset"
	}
	if *p {
		return "true"
	}
	return "false"
}

func priorityValue(p *int) string {
	if p == nil {
		return "unset"
	}
	return strconv.Itoa(*p)
}

// SameRecord reports whether two records agree on everything a proposal pins.
// The id is ignored, so a record that was recreated counts as unchanged.
func SameRecord(a, b DNSRecord) bool {
	x, y := NormalizeRecord(a), NormalizeRecord(b)
	return x.Type == y.Type &&
		x.Name == y.Name &&
		x.Content == y.Content &&
		x.TTL == y.TTL &&
		proxiedValue(x.Proxied) == proxiedValue(y.Proxied) &&
		priorityValue(x.Priority) == priorityValue(y.Priority)
}

// RecordKey identifies a record within a zone. Cloudflare allows one record per
// type and name, so the pair is the identity a diff matches on.
func RecordKey(r DNSRecord) string {
	rec := NormalizeRecord(r)
	return rec.Type + "\x1f" + rec.Name
}
