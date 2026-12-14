package cloudflare

import (
	"fmt"
	"strings"
)

// Op is one change in a delta proposal. A worker names only what changes; the
// gateway reads the live zone, applies the ops, and stores the resulting full
// set, because a proposal replaces the managed record set.
//
// An op is one of:
//
//	add    - ensure this record exists. An exact duplicate is a no-op; a
//	         different record at the same type and name is an error, because
//	         Cloudflare holds one record per type and name.
//	set    - (type, name) ends up with exactly this record, replacing whatever
//	         is there.
//	remove - drop the record at (type, name). A remove that matches nothing is
//	         an error, because it means the zone the worker believed it was
//	         changing has moved.
//
// Ops are applied in that order (remove, set, add). Records no op names are
// preserved.
type Op struct {
	Op       string `json:"op"`
	Type     string `json:"type"`
	Name     string `json:"name"`
	Value    string `json:"value,omitempty"`
	TTL      int    `json:"ttl,omitempty"`
	Proxied  *bool  `json:"proxied,omitempty"`
	Priority *int   `json:"priority,omitempty"`
}

func opKind(o Op) string { return strings.ToLower(strings.TrimSpace(o.Op)) }

func (o Op) record() DNSRecord {
	return DNSRecord{
		Type:     o.Type,
		Name:     o.Name,
		Content:  o.Value,
		TTL:      o.TTL,
		Proxied:  o.Proxied,
		Priority: o.Priority,
	}
}

// ValidateOps checks each op's shape without a live zone, so a plan step can be
// refused before any read.
func ValidateOps(ops []Op) error {
	if len(ops) == 0 {
		return fmt.Errorf("at least one op is required")
	}
	for i, op := range ops {
		at := fmt.Sprintf("op %d", i+1)
		switch opKind(op) {
		case "add", "set", "remove":
		default:
			return fmt.Errorf("%s: op must be add, set or remove", at)
		}
		if strings.TrimSpace(op.Type) == "" {
			return fmt.Errorf("%s: type is required", at)
		}
		if strings.TrimSpace(op.Name) == "" {
			return fmt.Errorf("%s: name is required", at)
		}
		if opKind(op) != "remove" {
			if err := ValidateRecord(op.record()); err != nil {
				return fmt.Errorf("%s: %w", at, err)
			}
		}
	}
	return nil
}

// ApplyOps returns the managed record set that results from applying ops to
// live. The zone's own NS and SOA records are never part of it: the caller
// passes only managed records, and every op is validated.
func ApplyOps(live []DNSRecord, ops []Op) ([]DNSRecord, error) {
	if err := ValidateOps(ops); err != nil {
		return nil, err
	}

	out := make([]DNSRecord, 0, len(live))
	for _, r := range live {
		out = append(out, NormalizeRecord(r))
	}

	for _, op := range ops {
		if opKind(op) != "remove" {
			continue
		}
		key := RecordKey(op.record())
		matched := false
		kept := out[:0:0]
		for _, r := range out {
			if RecordKey(r) == key {
				matched = true
				continue
			}
			kept = append(kept, r)
		}
		if !matched {
			return nil, fmt.Errorf("remove %s %s matched no record", op.Name, op.Type)
		}
		out = kept
	}

	for _, op := range ops {
		if opKind(op) != "set" {
			continue
		}
		rec := NormalizeRecord(op.record())
		key := RecordKey(rec)
		kept := make([]DNSRecord, 0, len(out))
		for _, r := range out {
			if RecordKey(r) != key {
				kept = append(kept, r)
			}
		}
		out = append(kept, rec)
	}

	for _, op := range ops {
		if opKind(op) != "add" {
			continue
		}
		rec := NormalizeRecord(op.record())
		key := RecordKey(rec)
		exists := false
		for _, r := range out {
			if RecordKey(r) != key {
				continue
			}
			exists = true
			if SameRecord(r, rec) {
				break
			}
			return nil, fmt.Errorf("add %s %s: a different record already exists at that type and name; use set", rec.Name, rec.Type)
		}
		if !exists {
			out = append(out, rec)
		}
	}

	for _, r := range out {
		if err := ValidateRecord(r); err != nil {
			return nil, err
		}
	}
	return out, nil
}
