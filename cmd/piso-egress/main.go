// piso-egress is a development-only transparent HTTPS-to-CONNECT adapter.
package main

import (
	"context"
	"log"
	"net"
	"os"
	"os/exec"
	"piso/internal/egress"
	"strings"
	"time"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "configure-local" {
		rules, err := egress.LocalRules(os.Getenv("PISO_EGRESS_LOCAL_TCP"), os.Getenv("PISO_EGRESS_INBOUND_TCP"), os.Getenv("PISO_EGRESS_GATEWAY"), net.LookupIP)
		if err != nil {
			log.Fatal(err)
		}
		for _, args := range rules {
			if err := exec.Command("iptables", args...).Run(); err != nil {
				log.Fatal("cannot configure local TCP allowance")
			}
		}
		return
	}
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
	if token == "" {
		log.Fatal("application token file is required; run piso up in the project")
	}
	// Keep readiness absent while waiting; applications must not start early.
	for {
		if err := egress.Checkin(context.Background(), gateway, token); err == nil {
			break
		}
		log.Print("waiting for authenticated application registration")
		time.Sleep(3 * time.Second)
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
	go func() {
		for range time.Tick(10 * time.Second) {
			if err := egress.Checkin(context.Background(), gateway, token); err != nil {
				_ = os.Remove("/run/piso-egress/ready")
				log.Fatal("application registration lost; restarting fail-closed")
			}
		}
	}()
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
				// Name the reason and the destination: the generic message hid
				// which hop failed (dial vs CONNECT vs SNI vs internal target).
				log.Printf("HTTPS refused dst=%s: %v", dst, e)
			}
		}()
	}
}
