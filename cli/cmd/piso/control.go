package main

import (
	"fmt"
	"net/http"
	"time"

	"piso/internal/hostauth"
)

// controlClient signs every control-plane request with the host identity key.
// The dashboard login gate is on by default, so a CLI call to the gateway must
// prove host possession, exactly like `piso gateway auth` already does. A
// request without the signature is refused with 401.
var controlClient = &http.Client{Transport: controlTransport{base: http.DefaultTransport}}

type controlTransport struct{ base http.RoundTripper }

func (t controlTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Sign when the host identity is present. Without it the request goes out
	// unsigned: a gateway with the login gate off still answers, and a gated one
	// returns 401 instead of a confusing filesystem error.
	if id, err := currentIdentity(); err == nil {
		if req.Body != nil && req.Body != http.NoBody && req.GetBody == nil {
			return nil, fmt.Errorf("control request body is not replayable")
		}
		if err := hostauth.Apply(req, id.SigningPrivateKey, time.Now()); err != nil {
			return nil, err
		}
	}
	return t.base.RoundTrip(req)
}
