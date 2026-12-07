package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"piso/gateway/internal/store"
	"piso/gateway/internal/technocore"
	tc "piso/internal/technocore"
)

// repairSealedCmd converges the sealed gateway-only connections that an earlier
// stamp bug left duplicated on the coordinator and in the local vault.
//
// It is a dry run by default and prints a JSON report: for each connection the
// resource to keep, the resources to revoke, the local rows to delete, and the
// row to stamp. Nothing is changed until -apply is passed with
// -confirm-all-gateways-upgraded.
//
// Stop the gateway before running it. The command writes state.json through the
// store, and a running gateway holds its own copy that would overwrite it.
func repairSealedCmd(args []string) int {
	fs := flag.NewFlagSet("repair-sealed", flag.ExitOnError)
	statePath := fs.String("state", envOr("PISO_STATE_FILE", ".piso/state.json"), "state file")
	logPath := fs.String("log", envOr("PISO_LOG_FILE", ".piso/requests.jsonl"), "request log (not written by the repair; the store constructor needs it)")
	patternsPath := fs.String("patterns", envOr("PISO_PATTERNS_FILE", ".piso/patterns.json"), "credential pattern library")
	apply := fs.Bool("apply", false, "revoke resources, delete duplicate rows and stamp the survivor. Without it the run only reports")
	confirm := fs.Bool("confirm-all-gateways-upgraded", false, "required with -apply: every gateway is on the build that stamps sealed rows")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	dataDir := filepath.Dir(*statePath)
	st, err := store.New(*statePath, *logPath, *patternsPath, "", 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "store: %v\n", err)
		return 1
	}
	id, err := tc.Load(tc.Path(dataDir))
	if err != nil {
		fmt.Fprintf(os.Stderr, "not enrolled: %v\n", err)
		return 1
	}
	report, err := technocore.RepairSealedConnections(st, dataDir, id, technocore.RepairOptions{
		Apply:                      *apply,
		ConfirmAllGatewaysUpgraded: *confirm,
	})
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(report)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	if report.DryRun {
		fmt.Fprintln(os.Stderr, "dry run: nothing was changed. Re-run with -apply -confirm-all-gateways-upgraded to converge.")
	}
	return 0
}
