package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/nixfleet/nixfleet/internal/network"
	"github.com/nixfleet/nixfleet/internal/nix"
	"github.com/spf13/cobra"
)

func networkCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "network",
		Short: "Manage network switches over their API (Model B)",
		Long: `Compare a switch with the state declared in Nix under 'nixfleet.network'.

Vendors: routeros (MikroTik RouterOS v7 REST API) and unifi (the UniFi Network
controller on the UDM). 'status' only reads. 'reconcile' is a dry run unless
you give --apply. It writes to routeros switches only, and it never removes an
object or a value. The API password comes from --password-command or
$NETWORK_PASSWORD, never from Nix.

Examples:
  nixfleet network status sw-core --password-command "op read 'op://<vault>/<item>/password'"
  nixfleet network reconcile sw-core
  nixfleet network reconcile sw-core --apply`,
	}
	cmd.PersistentFlags().String("password-command", "",
		"Command whose stdout is the API password (falls back to $NETWORK_PASSWORD)")
	cmd.AddCommand(networkStatusCmd(), networkReconcileCmd())
	return cmd
}

func networkStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status [host]",
		Short: "Show live VLANs, ports and bonds, and the drift from Nix",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			host, cfg, pw, err := networkTarget(cmd, args)
			if err != nil {
				return err
			}
			f, err := network.NewFetcher(*cfg, pw)
			if err != nil {
				return fmt.Errorf("host %q: %w", host, err)
			}
			sw, err := f.Fetch(ctx)
			if err != nil {
				return err
			}
			drift := network.Diff(*cfg, sw)
			fmt.Print(renderSwitch(host, cfg, sw, drift))
			if len(drift) > 0 {
				return fmt.Errorf("%s: %d drift item(s)", host, len(drift))
			}
			return nil
		},
	}
}

// networkTarget returns the host name, its declared state and the API password.
func networkTarget(cmd *cobra.Command, args []string) (string, *network.Config, string, error) {
	host := targetHost
	if len(args) > 0 {
		host = args[0]
	}
	if host == "" {
		return "", nil, "", fmt.Errorf("specify a host: nixfleet network %s <host> (or -H)", cmd.Name())
	}
	cfg, err := networkLoadConfig(cmd.Context(), host)
	if err != nil {
		return "", nil, "", err
	}
	pw, err := apiPassword(cmd, "NETWORK_PASSWORD", "switch API")
	if err != nil {
		return "", nil, "", err
	}
	return host, cfg, pw, nil
}

func networkReconcileCmd() *cobra.Command {
	var apply bool
	cmd := &cobra.Command{
		Use:   "reconcile [host]",
		Short: "Show the writes that make a RouterOS switch match Nix, optionally apply them",
		Long: `Plan VLANs, port settings (pvid, tagged, mtu) and LACP bonds from Nix.

Without --apply, or with --dry-run, the command sends only GET requests. It never removes an object
or a value, and it refuses each change to nixfleet.network.managementPort. If
one item is refused, it writes nothing.`,
		Args: cobra.MaximumNArgs(1),
		// The plan is the output. The usage text after an error only hides it.
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			host, cfg, pw, err := networkTarget(cmd, args)
			if err != nil {
				return err
			}
			r, err := network.NewReconciler(*cfg, pw)
			if err != nil {
				return fmt.Errorf("host %q: %w", host, err)
			}
			plan, err := r.Plan(ctx)
			if err != nil {
				return fmt.Errorf("host %q: %w", host, err)
			}
			out := cmd.OutOrStdout()
			fmt.Fprint(out, renderPlan(host, plan))
			if len(plan.Refused) > 0 {
				return fmt.Errorf("%s: %d refused item(s): nothing changed", host, len(plan.Refused))
			}
			if !apply || dryRun {
				if len(plan.Changes) > 0 {
					fmt.Fprintln(out, "\n(dry run: run again with --apply and without --dry-run to make the changes)")
				}
				return nil
			}
			done, err := r.Apply(ctx, plan)
			for _, d := range done {
				fmt.Fprintf(out, "applied: %s\n", d)
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&apply, "apply", false, "Make changes (default: dry run)")
	return cmd
}

func renderPlan(host string, plan network.Plan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Reconcile plan for %q:\n", host)
	changes := make([]string, len(plan.Changes))
	for i, c := range plan.Changes {
		changes[i] = c.Desc
	}
	if len(changes) == 0 {
		b.WriteString("\nNo changes.\n")
	}
	for _, s := range []struct {
		title string
		items []string
	}{
		{"Changes", changes},
		{"Refused", plan.Refused},
		{"Kept, not changed", plan.Kept},
		{"Notes", plan.Notes},
	} {
		if len(s.items) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n%s (%d):\n", s.title, len(s.items))
		for _, item := range s.items {
			fmt.Fprintf(&b, "  - %s\n", item)
		}
	}
	return b.String()
}

func networkLoadConfig(ctx context.Context, host string) (*network.Config, error) {
	flake, err := nix.ResolveFlakePath(flakePath)
	if err != nil {
		return nil, err
	}
	ev, err := nix.NewEvaluator(flake)
	if err != nil {
		return nil, err
	}
	raw, err := ev.EvalAttrJSON(ctx, fmt.Sprintf("nixfleetConfigurations.%s.network", host))
	if err != nil {
		return nil, err
	}
	var cfg network.Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("decode network config for %s: %w", host, err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("host %q: %w", host, err)
	}
	return &cfg, nil
}

func renderSwitch(host string, cfg *network.Config, sw *network.Switch, drift []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Switch %q  %s %s  (%s via %s)\n\n", host, sw.Model, sw.Firmware, cfg.Vendor, cfg.Host)
	fmt.Fprintf(&b, "VLANs (%d):\n", len(sw.VLANs))
	for _, v := range sw.VLANs {
		fmt.Fprintf(&b, "  %-5d %s\n", v.ID, v.Name)
	}
	hostOf := map[string]string{}
	for _, p := range cfg.Ports {
		hostOf[p.Name] = p.Host
	}
	fmt.Fprintf(&b, "\nPorts (%d):\n", len(sw.Ports))
	for _, p := range sw.Ports {
		link := "down"
		if p.Up {
			link = "up"
		}
		mtu := "-"
		if p.MTU > 0 {
			mtu = fmt.Sprint(p.MTU)
		}
		fmt.Fprintf(&b, "  %-16s %-4s mtu %-5s pvid %-4d tagged %-14v %s\n", p.Name, link, mtu, p.PVID, p.Tagged, hostOf[p.Name])
	}
	if len(sw.Bonds) > 0 {
		fmt.Fprintf(&b, "\nBonds (%d):\n", len(sw.Bonds))
		for _, bd := range sw.Bonds {
			fmt.Fprintf(&b, "  %-10s %s\n", bd.Name, strings.Join(bd.Members, ", "))
		}
	}
	if len(drift) == 0 {
		b.WriteString("\nNo drift from Nix.\n")
		return b.String()
	}
	fmt.Fprintf(&b, "\nDrift from Nix (%d):\n", len(drift))
	for _, d := range drift {
		fmt.Fprintf(&b, "  - %s\n", d)
	}
	return b.String()
}
