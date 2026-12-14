package namecheap

import (
	"fmt"
	"strings"
)

// Op is one change in a delta proposal. A worker names only what changes; the
// gateway applies the ops to the live record set and stores the resulting full
// set, because Namecheap's setHosts replaces the whole host list.
//
// An op is one of:
//
//	add    - ensure this record exists. An exact duplicate is a no-op; adding a
//	         second record at the same name and type for a singleton type
//	         (CNAME, ALIAS, URL, URL301, FRAME) is an error.
//	set    - (name, type) ends up with exactly the records from the set ops that
//	         name it; every existing record at that name and type is replaced.
//	remove - drop records at (name, type), narrowed by address when one is
//	         given. A remove that matches nothing is an error, because it means
//	         the record set the worker believed it was changing has moved.
//
// Ops are applied in that order (remove, set, add). Records no op names are
// preserved. The address is the value Namecheap stores for the type: an IP, a
// hostname, a URL, or the record's text. For CAA and SRV it is the full RDATA
// exactly as namecheap_dns_get returned it (for example `0 issue "ca.example"`
// or `10 0 5060 sip.example.com`).
type Op struct {
	Op      string `json:"op"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Address string `json:"address,omitempty"`
	MXPref  int    `json:"mxPref,omitempty"`
	TTL     int    `json:"ttl,omitempty"`
}

// singletonTypes cannot hold more than one record at a name.
var singletonTypes = map[string]bool{
	"CNAME": true, "ALIAS": true, "URL": true, "URL301": true, "FRAME": true,
}

func opKind(o Op) string    { return strings.ToLower(strings.TrimSpace(o.Op)) }
func opName(o Op) string    { return hostName(o.Name) }
func opType(o Op) string    { return strings.ToUpper(strings.TrimSpace(o.Type)) }
func opAddress(o Op) string { return strings.TrimSpace(o.Address) }

func (o Op) key() string { return strings.ToLower(opName(o)) + "\x1f" + opType(o) }

func (o Op) record() Record {
	return Record{
		Name:    opName(o),
		Type:    opType(o),
		Address: opAddress(o),
		MXPref:  o.MXPref,
		TTL:     o.TTL,
	}
}

func recordKey(r Record) string {
	return strings.ToLower(hostName(r.Name)) + "\x1f" + strings.ToUpper(strings.TrimSpace(r.Type))
}

// ValidateOps checks each op's shape without a live zone, so a plan step or a
// proposal can be refused before any read.
func ValidateOps(ops []Op) error {
	if len(ops) == 0 {
		return fmt.Errorf("at least one op is required")
	}
	if len(ops) > 2*MaxRecords {
		return fmt.Errorf("too many ops")
	}
	for i, op := range ops {
		at := fmt.Sprintf("op %d", i+1)
		switch opKind(op) {
		case "add", "set", "remove":
		default:
			return fmt.Errorf("%s: op must be add, set or remove", at)
		}
		if strings.TrimSpace(op.Name) == "" {
			return fmt.Errorf("%s: name is required", at)
		}
		if strings.TrimSpace(op.Type) == "" {
			return fmt.Errorf("%s: type is required", at)
		}
		if opKind(op) != "remove" && opAddress(op) == "" {
			return fmt.Errorf("%s: address is required for %s", at, opKind(op))
		}
	}
	return nil
}

// ApplyOps returns the record set that results from applying ops to live, plus
// the diff for the approval card.
func ApplyOps(live []Record, ops []Op) ([]Record, []Diff, error) {
	if err := ValidateOps(ops); err != nil {
		return nil, nil, err
	}

	out := append([]Record{}, live...)

	// remove: drop matching records; a remove that matches nothing is a mistake.
	for _, op := range ops {
		if opKind(op) != "remove" {
			continue
		}
		matched := false
		kept := make([]Record, 0, len(out))
		for _, r := range out {
			if opMatches(op, r) {
				matched = true
				continue
			}
			kept = append(kept, r)
		}
		if !matched {
			return nil, nil, fmt.Errorf("remove %s %s matched no record", opName(op), opType(op))
		}
		out = kept
	}

	// set: group by name+type, then replace that name+type with the group.
	setGroups := map[string][]Record{}
	var setOrder []string
	for _, op := range ops {
		if opKind(op) != "set" {
			continue
		}
		k := op.key()
		if _, seen := setGroups[k]; !seen {
			setOrder = append(setOrder, k)
		}
		setGroups[k] = append(setGroups[k], op.record())
	}
	for _, k := range setOrder {
		records := setGroups[k]
		if len(records) > 1 && singletonTypes[records[0].Type] {
			return nil, nil, fmt.Errorf("set %s %s: a %s record cannot hold more than one value", records[0].Name, records[0].Type, records[0].Type)
		}
		kept := make([]Record, 0, len(out))
		for _, r := range out {
			if recordKey(r) != k {
				kept = append(kept, r)
			}
		}
		out = append(kept, records...)
	}

	// add: ensure present; exact duplicates are a no-op.
	for _, op := range ops {
		if opKind(op) != "add" {
			continue
		}
		rec := op.record()
		exact, sameKey := false, false
		for _, r := range out {
			if recordKey(r) != recordKey(rec) {
				continue
			}
			sameKey = true
			if canonical(r) == canonical(rec) {
				exact = true
			}
		}
		if exact {
			continue
		}
		if sameKey && singletonTypes[rec.Type] {
			return nil, nil, fmt.Errorf("add %s %s: a %s record already exists at that name", rec.Name, rec.Type, rec.Type)
		}
		out = append(out, rec)
	}

	if err := ValidateRecords(out); err != nil {
		return nil, nil, err
	}
	return out, Changes(live, out), nil
}

func opMatches(op Op, r Record) bool {
	if recordKey(r) != op.key() {
		return false
	}
	if a := opAddress(op); a != "" {
		return strings.EqualFold(strings.TrimSpace(r.Address), a)
	}
	return true
}
