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

// routerOS reads a MikroTik switch over the RouterOS v7 REST API
// (https://help.mikrotik.com/docs/display/ROS/REST+API). The API returns
// each value as a string, booleans and numbers too.
type routerOS struct {
	base, user, pass string
	http             *http.Client
}

type rosResource struct {
	Board   string `json:"board-name"`
	Version string `json:"version"`
}

type rosInterface struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Running   string `json:"running"`
	MTU       string `json:"mtu"`
	ActualMTU string `json:"actual-mtu"`
}

type rosBridgePort struct {
	Interface string `json:"interface"`
	PVID      string `json:"pvid"`
}

type rosBridgeVLAN struct {
	VLANIDs  string `json:"vlan-ids"`
	Tagged   string `json:"tagged"`
	Comment  string `json:"comment"`
	Disabled string `json:"disabled"`
}

type rosBond struct {
	Name   string `json:"name"`
	Slaves string `json:"slaves"`
}

func (r *routerOS) get(ctx context.Context, path string, out any) error {
	return r.do(ctx, http.MethodGet, path, nil, out)
}

// do sends one request. A nil in sends no body. A nil out ignores the answer.
func (r *routerOS) do(ctx context.Context, method, path string, in, out any) error {
	var reqBody io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		reqBody = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, r.base+"/rest"+path, reqBody)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.SetBasicAuth(r.user, r.pass)
	resp, err := r.http.Do(req)
	if err != nil {
		return fmt.Errorf("RouterOS %s: %w", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("RouterOS %s: HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(body, out)
}

// Fetch reads the switch. It only sends GET requests.
func (r *routerOS) Fetch(ctx context.Context) (*Switch, error) {
	var (
		res    rosResource
		ifaces []rosInterface
		bports []rosBridgePort
		bvlans []rosBridgeVLAN
		bonds  []rosBond
	)
	for path, out := range map[string]any{
		"/system/resource":       &res,
		"/interface":             &ifaces,
		"/interface/bridge/port": &bports,
		"/interface/bridge/vlan": &bvlans,
		"/interface/bonding":     &bonds,
	} {
		if err := r.get(ctx, path, out); err != nil {
			return nil, err
		}
	}
	return buildRouterOS(res, ifaces, bports, bvlans, bonds), nil
}

func buildRouterOS(res rosResource, ifaces []rosInterface, bports []rosBridgePort, bvlans []rosBridgeVLAN, bonds []rosBond) *Switch {
	sw := &Switch{Model: res.Board, Firmware: res.Version}
	tagged := map[string][]int{}
	for _, v := range bvlans {
		if v.Disabled == "true" {
			continue
		}
		ids := parseIDs(v.VLANIDs)
		for _, id := range ids {
			sw.VLANs = append(sw.VLANs, VLAN{ID: id, Name: v.Comment})
		}
		for _, port := range splitList(v.Tagged) {
			tagged[port] = append(tagged[port], ids...)
		}
	}
	pvid := map[string]int{}
	for _, p := range bports {
		pvid[p.Interface], _ = strconv.Atoi(p.PVID)
	}
	for _, i := range ifaces {
		if i.Type != "ether" && i.Type != "bond" {
			continue
		}
		mtu, _ := strconv.Atoi(i.ActualMTU)
		if mtu == 0 {
			mtu, _ = strconv.Atoi(i.MTU) // "auto" stays 0
		}
		sw.Ports = append(sw.Ports, Port{Name: i.Name, Up: i.Running == "true", MTU: mtu, PVID: pvid[i.Name], Tagged: tagged[i.Name]})
	}
	for _, b := range bonds {
		sw.Bonds = append(sw.Bonds, Bond{Name: b.Name, Members: splitList(b.Slaves)})
	}
	return sw
}

func splitList(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// parseIDs reads a RouterOS VLAN ID list such as "8,10,100-102".
func parseIDs(s string) []int {
	var out []int
	for _, f := range splitList(s) {
		lo, hi, isRange := strings.Cut(f, "-")
		a, err := strconv.Atoi(lo)
		if err != nil {
			continue
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(hi); err != nil {
				continue
			}
		}
		for id := a; id <= b; id++ {
			if !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	return out
}
