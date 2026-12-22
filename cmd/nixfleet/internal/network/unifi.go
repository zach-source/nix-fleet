package network

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// uniFi reads one switch through the UniFi Network controller on a UniFi OS
// console (the UDM). After login, the console keeps the session in a cookie.
//
// ponytail: the JSON field names come from community API notes. No live UDM
// has confirmed them yet. The first live run must make sure of them (nixfleet-q5h.4).
type uniFi struct {
	base, site, device, user, pass string
	http                           *http.Client
}

// flexInt reads a number that the controller sends as a number or a string.
type flexInt int

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" || s == "false" {
		*f = 0
		return nil
	}
	n, err := strconv.Atoi(s)
	*f = flexInt(n)
	return err
}

type ufNetwork struct {
	ID          string  `json:"_id"`
	Name        string  `json:"name"`
	Purpose     string  `json:"purpose"`
	VLANEnabled bool    `json:"vlan_enabled"`
	VLAN        flexInt `json:"vlan"`
}

// ufPortConf holds the VLAN fields that a port, a port override and a port
// profile all share.
type ufPortConf struct {
	ID         string   `json:"_id"`
	PortConfID string   `json:"portconf_id"`
	Native     string   `json:"native_networkconf_id"`
	TaggedMgmt string   `json:"tagged_vlan_mgmt"` // auto | block_all | custom
	Excluded   []string `json:"excluded_networkconf_ids"`
}

type ufPort struct {
	ufPortConf
	Idx int  `json:"port_idx"`
	Up  bool `json:"up"`
}

type ufOverride struct {
	ufPortConf
	Idx      int    `json:"port_idx"`
	OpMode   string `json:"op_mode"` // switch | aggregate | mirror
	Members  []int  `json:"aggregate_members"`
	NumPorts int    `json:"aggregate_num_ports"`
}

type ufDevice struct {
	Model     string       `json:"model"`
	Version   string       `json:"version"`
	Jumbo     *bool        `json:"jumboframe_enabled"`
	Ports     []ufPort     `json:"port_table"`
	Overrides []ufOverride `json:"port_overrides"`
}

func (u *uniFi) login(ctx context.Context) error {
	body, _ := json.Marshal(map[string]string{"username": u.user, "password": u.pass})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.base+"/api/auth/login", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := u.http.Do(req)
	if err != nil {
		return fmt.Errorf("UniFi login: %w", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("UniFi login for %s: HTTP %d", u.user, resp.StatusCode)
	}
	return nil
}

func (u *uniFi) get(ctx context.Context, path string, out any) error {
	url := u.base + "/proxy/network/api/s/" + u.site + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := u.http.Do(req)
	if err != nil {
		return fmt.Errorf("UniFi %s: %w", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	var env struct {
		Meta struct{ RC, Msg string } `json:"meta"`
		Data json.RawMessage          `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("UniFi %s: HTTP %d: decode: %w", path, resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK || env.Meta.RC != "ok" {
		return fmt.Errorf("UniFi %s: HTTP %d: %s", path, resp.StatusCode, env.Meta.Msg)
	}
	return json.Unmarshal(env.Data, out)
}

// Fetch logs in and reads the switch. It sends only the login POST and GET requests.
func (u *uniFi) Fetch(ctx context.Context) (*Switch, error) {
	if err := u.login(ctx); err != nil {
		return nil, err
	}
	var (
		nets     []ufNetwork
		profiles []ufPortConf
		devs     []ufDevice
	)
	for path, out := range map[string]any{
		"/rest/networkconf":                         &nets,
		"/rest/portconf":                            &profiles,
		"/stat/device/" + strings.ToLower(u.device): &devs,
	} {
		if err := u.get(ctx, path, out); err != nil {
			return nil, err
		}
	}
	if len(devs) == 0 {
		return nil, fmt.Errorf("UniFi controller has no device %s", u.device)
	}
	return buildUniFi(nets, profiles, devs[0]), nil
}

func buildUniFi(nets []ufNetwork, profiles []ufPortConf, dev ufDevice) *Switch {
	sw := &Switch{Model: dev.Model, Firmware: dev.Version}
	vlanOf := map[string]int{}
	for _, n := range nets {
		if n.Purpose == "wan" {
			continue
		}
		id := 1 // a network with no VLAN is the untagged default LAN
		if n.VLANEnabled && n.VLAN > 0 {
			id = int(n.VLAN)
		}
		vlanOf[n.ID] = id
		sw.VLANs = append(sw.VLANs, VLAN{ID: id, Name: n.Name})
	}
	mtu := 0
	if dev.Jumbo != nil {
		mtu = 1500
		if *dev.Jumbo {
			mtu = 9216 // UniFi jumbo frame size
		}
	}
	overrides := map[int]ufOverride{}
	for _, o := range dev.Overrides {
		overrides[o.Idx] = o
		if o.OpMode == "aggregate" {
			sw.Bonds = append(sw.Bonds, ufBond(o))
		}
	}
	for _, p := range dev.Ports {
		conf := effectiveConf(p.ufPortConf, overrides[p.Idx].ufPortConf, profiles)
		pvid, tagged := vlans(conf, vlanOf)
		sw.Ports = append(sw.Ports, Port{Name: fmt.Sprintf("port%d", p.Idx), Up: p.Up, MTU: mtu, PVID: pvid, Tagged: tagged})
	}
	return sw
}

// effectiveConf merges port_table, then port_overrides, then the port profile.
// A field set earlier wins.
func effectiveConf(live, override ufPortConf, profiles []ufPortConf) ufPortConf {
	c := live
	if override.PortConfID != "" || override.Native != "" || override.TaggedMgmt != "" {
		c = override
	}
	i := slices.IndexFunc(profiles, func(p ufPortConf) bool { return p.ID == c.PortConfID })
	if i < 0 {
		return c
	}
	p := profiles[i]
	if c.Native == "" {
		c.Native = p.Native
	}
	if c.TaggedMgmt == "" {
		c.TaggedMgmt, c.Excluded = p.TaggedMgmt, p.Excluded
	}
	return c
}

// vlans turns a port config into its PVID and tagged VLAN IDs.
func vlans(c ufPortConf, vlanOf map[string]int) (int, []int) {
	pvid, ok := vlanOf[c.Native]
	if !ok {
		pvid = 1
	}
	if c.TaggedMgmt == "block_all" {
		return pvid, nil
	}
	var tagged []int
	for id, v := range vlanOf {
		if v == pvid || (c.TaggedMgmt == "custom" && slices.Contains(c.Excluded, id)) {
			continue
		}
		tagged = append(tagged, v)
	}
	slices.Sort(tagged)
	return pvid, slices.Compact(tagged)
}

func ufBond(o ufOverride) Bond {
	idx := o.Members
	if len(idx) == 0 { // older controllers: a run of ports from port_idx
		for i := range max(o.NumPorts, 1) {
			idx = append(idx, o.Idx+i)
		}
	}
	b := Bond{Name: fmt.Sprintf("lag%d", o.Idx)}
	for _, i := range idx {
		b.Members = append(b.Members, fmt.Sprintf("port%d", i))
	}
	return b
}
