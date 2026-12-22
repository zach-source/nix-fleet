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
		Short: "Read network switches over their API (Model B)",
		Long: `Compare a switch with the state declared in Nix under 'nixfleet.network'.

Vendors: routeros (MikroTik RouterOS v7 REST API) and unifi (the UniFi Network
controller on the UDM). This command only reads. It never changes a switch.
The API password comes from --password-command or $NETWORK_PASSWORD, never
from Nix.

Examples:
  nixfleet network status sw-core --password-command "op read 'op://<vault>/<item>/password'"`,
	}
	cmd.PersistentFlags().String("password-command", "",
		"Command whose stdout is the API password (falls back to $NETWORK_PASSWORD)")
	cmd.AddCommand(networkStatusCmd())
	return cmd
}

func networkStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status [host]",
		Short: "Show live VLANs, ports and bonds, and the drift from Nix",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			host := targetHost
			if len(args) > 0 {
				host = args[0]
			}
			if host == "" {
				return fmt.Errorf("specify a host: nixfleet network status <host> (or -H)")
			}
			cfg, err := networkLoadConfig(ctx, host)
			if err != nil {
				return err
			}
			pw, err := apiPassword(cmd, "NETWORK_PASSWORD", "switch API")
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
