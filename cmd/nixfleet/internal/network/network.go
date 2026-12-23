// Package network is the Model B backend for switches in nixfleet.
//
// It reads a switch through its HTTP API and compares the live state with the
// state declared in Nix under nixfleet.network. Fetch and Diff only read.
// Reconciler writes to a RouterOS switch. It never removes an object.
package network

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"os"
	"slices"
	"time"
)

// Config is the declared switch state, from
// `nix eval --json .#nixfleetConfigurations.<host>.network`.
type Config struct {
	Enable    bool   `json:"enable"`
	Vendor    string `json:"vendor"` // routeros | unifi
	Host      string `json:"host"`
	Port      int    `json:"port"`
	HTTPS     bool   `json:"https"`
	VerifyTLS bool   `json:"verifyTLS"`
	CAFile    string `json:"caFile"`
	User      string `json:"user"`
	Site      string `json:"site"`   // unifi only
	Device    string `json:"device"` // unifi only: switch MAC
	// ManagementPort is the port that carries management traffic to the API.
	// ponytail: The config declares the value; the CLI does not detect it. A wrong
	// value defeats the guard in reconcile. The owner must compare it with the switch.
	ManagementPort string     `json:"managementPort"`
	VLANs          []VLAN     `json:"vlans"`
	Ports          []PortSpec `json:"ports"`
	Bonds          []Bond     `json:"bonds"`
}

// VLAN is one 802.1Q VLAN.
type VLAN struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// PortSpec is a declared port.
type PortSpec struct {
	Name   string `json:"name"`
	Host   string `json:"host"`
	PVID   int    `json:"pvid"`
	Tagged []int  `json:"tagged"`
	MTU    int    `json:"mtu"` // 0 = do not check
}

// Bond is a link aggregation group.
type Bond struct {
	Name    string   `json:"name"`
	Members []string `json:"members"`
}

// Switch is the live state of a switch, the same shape for each vendor.
type Switch struct {
	Model    string
	Firmware string
	VLANs    []VLAN
	Ports    []Port
	Bonds    []Bond
}

// Port is a live port.
type Port struct {
	Name   string
	Up     bool
	MTU    int // 0 = the API does not report it
	PVID   int
	Tagged []int
}

// Fetcher reads the live state of one switch.
type Fetcher interface {
	Fetch(ctx context.Context) (*Switch, error)
}

// Validate rejects a config that cannot address a switch.
func (c Config) Validate() error {
	switch {
	case !c.Enable:
		return fmt.Errorf("nixfleet.network.enable is not true")
	case c.Host == "":
		return fmt.Errorf("nixfleet.network.host is empty")
	case c.Vendor == "unifi" && c.Device == "":
		return fmt.Errorf("nixfleet.network.device (switch MAC) is required for unifi")
	case c.Vendor != "unifi" && c.Vendor != "routeros":
		return fmt.Errorf("unknown nixfleet.network.vendor %q", c.Vendor)
	case (c.VerifyTLS || c.CAFile != "") && !c.HTTPS:
		return fmt.Errorf("TLS verification requires https = true")
	}
	return nil
}

// NewFetcher returns the client for the configured vendor.
func NewFetcher(cfg Config, password string) (Fetcher, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	hc, err := httpClient(cfg)
	if err != nil {
		return nil, err
	}
	scheme := "https"
	if !cfg.HTTPS {
		scheme = "http"
	}
	base := fmt.Sprintf("%s://%s:%d", scheme, cfg.Host, cfg.Port)
	if cfg.Vendor == "unifi" {
		return &uniFi{base: base, site: cfg.Site, device: cfg.Device, user: cfg.User, pass: password, http: hc}, nil
	}
	return &routerOS{base: base, user: cfg.User, pass: password, http: hc}, nil
}

func httpClient(cfg Config) (*http.Client, error) {
	verify := cfg.VerifyTLS || cfg.CAFile != ""
	// ponytail: The client accepts self-signed switch certificates by default, as the synology client does. Set verifyTLS when you trust the switch certificates.
	tlsConfig := &tls.Config{InsecureSkipVerify: !verify} //nolint:gosec // explicit compatibility mode
	if cfg.CAFile != "" {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read CA file: %w", err)
		}
		tlsConfig.RootCAs = x509.NewCertPool()
		if !tlsConfig.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("CA file contains no PEM certificates")
		}
	}
	jar, _ := cookiejar.New(nil) // UniFi keeps its session in a cookie
	return &http.Client{
		Timeout: 30 * time.Second,
		Jar:     jar,
		// Never replay credentials at a redirect target.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     &http.Transport{TLSClientConfig: tlsConfig, Proxy: http.ProxyFromEnvironment},
	}, nil
}

// Diff lists each way the live switch differs from the declared state.
// An empty result means no drift.
func Diff(want Config, got *Switch) []string {
	var out []string
	for _, v := range want.VLANs {
		// ponytail: VLAN 1 is the default VLAN on both vendors. Often the switch does not list it, so the check skips it.
		if v.ID != 1 && !slices.ContainsFunc(got.VLANs, func(g VLAN) bool { return g.ID == v.ID }) {
			out = append(out, fmt.Sprintf("vlan %d %s: missing", v.ID, v.Name))
		}
	}
	for _, p := range want.Ports {
		out = append(out, diffPort(p, got.Ports)...)
	}
	for _, b := range want.Bonds {
		i := slices.IndexFunc(got.Bonds, func(g Bond) bool { return g.Name == b.Name })
		if i < 0 {
			out = append(out, fmt.Sprintf("bond %s: missing", b.Name))
			continue
		}
		if !sameSet(b.Members, got.Bonds[i].Members) {
			out = append(out, fmt.Sprintf("bond %s: members %v, want %v", b.Name, got.Bonds[i].Members, b.Members))
		}
	}
	return out
}

func diffPort(want PortSpec, ports []Port) []string {
	label := want.Name
	if want.Host != "" {
		label += " (" + want.Host + ")"
	}
	i := slices.IndexFunc(ports, func(g Port) bool { return g.Name == want.Name })
	if i < 0 {
		return []string{fmt.Sprintf("port %s: not found", label)}
	}
	got := ports[i]
	var out []string
	if want.Host != "" && !got.Up {
		out = append(out, fmt.Sprintf("port %s: link down", label))
	}
	if want.PVID != 0 && got.PVID != want.PVID {
		out = append(out, fmt.Sprintf("port %s: pvid %d, want %d", label, got.PVID, want.PVID))
	}
	if !sameSet(want.Tagged, got.Tagged) {
		out = append(out, fmt.Sprintf("port %s: tagged %v, want %v", label, got.Tagged, want.Tagged))
	}
	switch {
	case want.MTU == 0:
	case got.MTU == 0:
		out = append(out, fmt.Sprintf("port %s: mtu not reported by the API, want %d", label, want.MTU))
	case got.MTU < want.MTU:
		out = append(out, fmt.Sprintf("port %s: mtu %d, want %d", label, got.MTU, want.MTU))
	}
	return out
}

func sameSet[T comparable](a, b []T) bool {
	if len(a) != len(b) {
		return false
	}
	for _, x := range a {
		if !slices.Contains(b, x) {
			return false
		}
	}
	return true
}
