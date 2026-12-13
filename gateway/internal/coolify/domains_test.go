package coolify

import (
	"encoding/json"
	"testing"
)

func TestComposeServiceNamesReadsTopLevelServices(t *testing.T) {
	raw := `version: "3"
services:
  ui:
    image: example/ui@sha256:abc
  api:
    image: example/api@sha256:def
    environment:
      A: b
volumes:
  data:
    driver: local
`
	got := ComposeServiceNames(raw)
	if len(got) != 2 || got[0] != "ui" || got[1] != "api" {
		t.Fatalf("services = %v", got)
	}
}

func TestComposeServiceNamesEmptyWhenUnknown(t *testing.T) {
	for _, raw := range []string{"", "version: \"3\"\n", "not: yaml\n  services: nested\n"} {
		if got := ComposeServiceNames(raw); len(got) != 0 {
			t.Fatalf("expected no names for %q, got %v", raw, got)
		}
	}
}

func TestDecodeComposeDomainsAcceptsEveryShape(t *testing.T) {
	obj := map[string]ComposeDomain{
		"ui": {Domain: "https://www.example.com:3000,https://example.com:3000", Redirect: "both"},
	}
	cases := []struct {
		name string
		raw  string
	}{
		{"object", `{"ui":{"domain":"https://www.example.com:3000,https://example.com:3000","redirect":"both"}}`},
		{"string", `"{\"ui\":{\"domain\":\"https://www.example.com:3000,https://example.com:3000\",\"redirect\":\"both\"}}"`},
		{"array", `[{"name":"ui","domain":"https://www.example.com:3000,https://example.com:3000","redirect":"both"}]`},
	}
	for _, tc := range cases {
		got, err := decodeComposeDomains(json.RawMessage(tc.raw))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got["ui"].Domain != obj["ui"].Domain || got["ui"].Redirect != obj["ui"].Redirect {
			t.Fatalf("%s: got %+v", tc.name, got)
		}
	}
	if got, err := decodeComposeDomains(json.RawMessage("null")); err != nil || len(got) != 0 {
		t.Fatalf("null: got %+v err %v", got, err)
	}
}

func TestValidDomainURL(t *testing.T) {
	for _, s := range []string{"https://example.com", "http://example.com:3000", "https://www.example.com:3000/path"} {
		if !ValidDomainURL(s) {
			t.Fatalf("expected valid: %q", s)
		}
	}
	for _, s := range []string{"", "example.com", "ftp://example.com", "https://", "https://a b.com", "https://x.com,https://y.com"} {
		if ValidDomainURL(s) {
			t.Fatalf("expected invalid: %q", s)
		}
	}
}
