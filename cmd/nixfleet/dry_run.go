package main

import (
	"fmt"

	"github.com/spf13/cobra"
)

// dryRunCommands lists each command that reads only, or that stops before its
// first write when --dry-run is set. Each other command refuses the flag, so a
// new command fails closed until a person adds it here.
var dryRunCommands = map[string]bool{
	"nixfleet plan":                        true,
	"nixfleet apply":                       true,
	"nixfleet rollback":                    true,
	"nixfleet status":                      true,
	"nixfleet os-update apply":             true,
	"nixfleet os-update rollback":          true,
	"nixfleet os-update policy":            true,
	"nixfleet os-update release-upgrade":   true,
	"nixfleet nix update":                  true,
	"nixfleet reboot status":               true,
	"nixfleet reboot now":                  true,
	"nixfleet cache push":                  true,
	"nixfleet secrets rekey":               true,
	"nixfleet secrets decrypt":             true,
	"nixfleet secrets add":                 true,
	"nixfleet secrets host-key":            true,
	"nixfleet drift check":                 true,
	"nixfleet drift fix":                   true,
	"nixfleet drift status":                true,
	"nixfleet pull-mode install":           true,
	"nixfleet pull-mode uninstall":         true,
	"nixfleet pull-mode trigger":           true,
	"nixfleet pull-mode status":            true,
	"nixfleet pull-mode webhook-signature": true,
	"nixfleet host onboard":                true,
	"nixfleet pki status":                  true,
	"nixfleet pki export":                  true,
	"nixfleet pki install-timer":           true,
	"nixfleet pki certmanager export":      true,
	"nixfleet pki certmanager issuer":      true,
	"nixfleet k0s status":                  true,
	"nixfleet k0s kubeconfig":              true,
	"nixfleet node-status":                 true,
	"nixfleet agents monitor":              true,
	"nixfleet spire status":                true,
	"nixfleet state adopt":                 true,
	"nixfleet synology status":             true,
	"nixfleet synology reconcile":          true,
	"nixfleet network status":              true,
	"nixfleet network reconcile":           true,
}

// refuseDryRun is the root PersistentPreRunE. A command must not set its own,
// because cobra then skips this one.
func refuseDryRun(cmd *cobra.Command, _ []string) error {
	if !dryRun {
		return nil
	}
	if !dryRunCommands[cmd.CommandPath()] {
		return fmt.Errorf("%q does not support --dry-run", cmd.CommandPath())
	}
	if output := cmd.Flags().Lookup("output"); output != nil && output.Value.String() != "" {
		return fmt.Errorf("%q does not support --dry-run with --output", cmd.CommandPath())
	}
	return nil
}
