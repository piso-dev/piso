// piso-egress is a development-only transparent HTTPS-to-CONNECT adapter.
package main

import (
	"log"
	"net"
	"os"
	"piso/internal/egress"
	"strings"
)

func main() {
	gateway := os.Getenv("PISO_EGRESS_GATEWAY")
	if gateway == "" {
		log.Fatal("PISO_EGRESS_GATEWAY is required")
	}
	token := ""
	if path := os.Getenv("PISO_EGRESS_TOKEN_FILE"); path != "" {
		b, e := os.ReadFile(path)
		if e != nil {
			log.Fatal("cannot read gateway token")
		}
		token = strings.TrimSpace(string(b))
	}
	adapter := egress.Adapter{Gateway: gateway, Token: token}
	listener, e := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4zero, Port: 15001})
	if e != nil {
		log.Fatal(e)
	}
	// Ready means the listener exists; firewall rules are installed by entrypoint.
	if e = os.WriteFile("/run/piso-egress/ready", []byte("ready"), 0600); e != nil {
		log.Fatal(e)
	}
	for {
		c, e := listener.AcceptTCP()
		if e != nil {
			log.Fatal("listener failed")
		}
		go func() {
			dst, e := egress.OriginalDestination(c)
			if e != nil {
				_ = c.Close()
				log.Print("original destination unavailable")
				return
			}
			if e = adapter.Handle(c, dst); e != nil {
				log.Print("HTTPS connection refused")
			}
		}()
	}
}
