package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"piso/cli/internal/pisoconfig"
)

// cmdHarden runs scripts/harden-host.sh on this host: key-only SSH, a
// role-shaped ufw policy, and automatic security updates. The script is the
// unit of work and stays self-contained, so it can also be piped over SSH or
// run from `make harden` on a host that has the repo but not the CLI (the
// coordinator). This command only locates it, resolves the role, and elevates.
func cmdHarden(args []string) error {
	fs := flag.NewFlagSet("harden", flag.ContinueOnError)
	role := fs.String("role", "", "gateway|worker|coordinator|gateway+worker|gateway+coordinator (default: detect)")
	adminIPs := fs.String("admin-ips", "", "IPs/CIDRs allowed to SSH (required; env ADMIN_IPS)")
	allowUsers := fs.String("allow-users", "", "users allowed over SSH (default: root)")
	wgIf := fs.String("wg-if", "", "WireGuard interface (default: detect)")
	dryRun := fs.Bool("dry-run", false, "print the resolved policy and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}

	script, err := hardenScriptPath()
	if err != nil {
		return err
	}

	admin := firstNonEmpty(*adminIPs, os.Getenv("ADMIN_IPS"))
	if strings.TrimSpace(admin) == "" {
		return errors.New("--admin-ips is required (or set ADMIN_IPS), for example --admin-ips 10.0.0.5")
	}

	resolvedRole := firstNonEmpty(*role, os.Getenv("ROLE"), detectPisoRole())

	shArgs := []string{script, "--admin-ips", admin, "--role", resolvedRole}
	if v := firstNonEmpty(*allowUsers, os.Getenv("ALLOW_USERS")); v != "" {
		shArgs = append(shArgs, "--allow-users", v)
	}
	if v := firstNonEmpty(*wgIf, os.Getenv("WG_IF")); v != "" {
		shArgs = append(shArgs, "--wg-if", v)
	}
	if *dryRun {
		shArgs = append(shArgs, "--dry-run")
	}

	cmd := startHardenCommand(shArgs)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// startHardenCommand elevates with sudo unless we are already root.
func startHardenCommand(shArgs []string) *exec.Cmd {
	if os.Geteuid() == 0 {
		return exec.Command("bash", shArgs...)
	}
	return exec.Command("sudo", append([]string{"--", "bash"}, shArgs...)...)
}

// hardenScriptPath finds scripts/harden-host.sh in the piso share/repo tree.
func hardenScriptPath() (string, error) {
	home, err := pisoconfig.Home()
	if err != nil {
		return "", err
	}
	p := filepath.Join(home, "scripts", "harden-host.sh")
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("harden script not found at %s; run `make install`", p)
	}
	return p, nil
}

// detectPisoRole reads this host's piso identity and running containers. It
// returns "auto" when it cannot tell, so the script decides or the operator
// passes --role. The coordinator is not a piso host: harden it with
// `make harden ROLE=coordinator` from the repo.
func detectPisoRole() string {
	gateway := pisoconfig.IsStandaloneGatewayHost()
	var names []string
	if out, err := exec.Command("docker", "ps", "--format", "{{.Names}}").Output(); err == nil {
		names = strings.Fields(string(out))
	}
	return hardenRole(gateway, names)
}

// hardenRole maps the host identity and running container names to a role.
func hardenRole(gateway bool, names []string) string {
	worker := false
	for _, name := range names {
		switch {
		case name == "piso-gateway":
			gateway = true
		case strings.HasPrefix(name, "piso-worker-"):
			worker = true
		}
	}
	switch {
	case gateway && worker:
		return "gateway+worker"
	case gateway:
		return "gateway"
	case worker:
		return "worker"
	default:
		return "auto"
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
