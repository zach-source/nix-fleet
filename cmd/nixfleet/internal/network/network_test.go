package network

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"
)

// serve starts a fake API and returns a config that points at it.
func serve(t *testing.T, vendor string, h http.Handler) Config {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	p, _ := strconv.Atoi(port)
	return Config{Enable: true, Vendor: vendor, Host: host, Port: p, User: "nixfleet", Site: "default", Device: "AA:BB:CC:00:00:01"}
}

func fetch(t *testing.T, cfg Config) *Switch {
	t.Helper()
	f, err := NewFetcher(cfg, "pw")
	if err != nil {
		t.Fatal(err)
	}
	sw, err := f.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return sw
}

func TestRouterOSFetch(t *testing.T) {
	fixtures := map[string]string{
		"/rest/system/resource": `{"board-name":"CRS326-24S+2Q+","version":"7.16.1 (stable)"}`,
		"/rest/interface": `[
			{"name":"sfp-sfpplus1","type":"ether","running":"true","mtu":"9000","actual-mtu":"9000"},
			{"name":"sfp-sfpplus2","type":"ether","running":"false","mtu":"1500"},
			{"name":"bridge","type":"bridge","running":"true","mtu":"auto"},
			{"name":"bond1","type":"bond","running":"true","mtu":"9000","actual-mtu":"9000"}]`,
		"/rest/interface/bridge/port": `[{"interface":"sfp-sfpplus1","pvid":"3"},{"interface":"bond1","pvid":"3"}]`,
		"/rest/interface/bridge/vlan": `[
			{"vlan-ids":"8","tagged":"bridge,sfp-sfpplus1,bond1","comment":"storage","disabled":"false"},
			{"vlan-ids":"100-101","tagged":"bond1","disabled":"false"},
			{"vlan-ids":"50","tagged":"sfp-sfpplus1","disabled":"true"}]`,
		"/rest/interface/bonding": `[{"name":"bond1","slaves":"sfp-sfpplus3,sfp-sfpplus4","mode":"802.3ad"}]`,
	}
	cfg := serve(t, "routeros", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "nixfleet" || p != "pw" || r.Method != http.MethodGet {
			http.Error(w, "denied", http.StatusUnauthorized)
			return
		}
		body, ok := fixtures[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	cfg.HTTPS = false

	got := fetch(t, cfg)
	want := &Switch{
		Model: "CRS326-24S+2Q+", Firmware: "7.16.1 (stable)",
		VLANs: []VLAN{{8, "storage"}, {100, ""}, {101, ""}},
		Ports: []Port{
			{Name: "sfp-sfpplus1", Up: true, MTU: 9000, PVID: 3, Tagged: []int{8}},
			{Name: "sfp-sfpplus2", MTU: 1500},
			{Name: "bond1", Up: true, MTU: 9000, PVID: 3, Tagged: []int{8, 100, 101}},
		},
		Bonds: []Bond{{"bond1", []string{"sfp-sfpplus3", "sfp-sfpplus4"}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

func TestUniFiFetch(t *testing.T) {
	const ok = `{"meta":{"rc":"ok"},"data":`
	fixtures := map[string]string{
		"/proxy/network/api/s/default/rest/networkconf": ok + `[
			{"_id":"lan","name":"Default","purpose":"corporate"},
			{"_id":"cl","name":"cluster","purpose":"corporate","vlan_enabled":true,"vlan":3},
			{"_id":"st","name":"storage","purpose":"vlan-only","vlan_enabled":true,"vlan":"8"},
			{"_id":"wan","name":"WAN","purpose":"wan"}]}`,
		"/proxy/network/api/s/default/rest/portconf": ok + `[{"_id":"p-trunk","native_networkconf_id":"cl","tagged_vlan_mgmt":"custom","excluded_networkconf_ids":["lan"]}]}`,
		"/proxy/network/api/s/default/stat/device/aa:bb:cc:00:00:01": ok + `[{
			"model":"USW-Pro-24","version":"7.1.26","jumboframe_enabled":true,
			"port_table":[
				{"port_idx":1,"up":true,"portconf_id":"p-trunk"},
				{"port_idx":2,"up":false,"native_networkconf_id":"cl","tagged_vlan_mgmt":"block_all"},
				{"port_idx":3,"up":true}],
			"port_overrides":[{"port_idx":3,"op_mode":"aggregate","aggregate_num_ports":2,"native_networkconf_id":"st","tagged_vlan_mgmt":"block_all"}]}]}`,
	}
	cfg := serve(t, "unifi", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth/login" && r.Method == http.MethodPost {
			http.SetCookie(w, &http.Cookie{Name: "TOKEN", Value: "t", Path: "/"})
			return
		}
		if c, err := r.Cookie("TOKEN"); err != nil || c.Value != "t" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"meta":{"rc":"error","msg":"api.err.LoginRequired"}}`))
			return
		}
		body, found := fixtures[r.URL.Path]
		if !found {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))

	got := fetch(t, cfg)
	want := &Switch{
		Model: "USW-Pro-24", Firmware: "7.1.26",
		VLANs: []VLAN{{1, "Default"}, {3, "cluster"}, {8, "storage"}},
		Ports: []Port{
			{Name: "port1", Up: true, MTU: 9216, PVID: 3, Tagged: []int{8}},
			{Name: "port2", MTU: 9216, PVID: 3},
			{Name: "port3", Up: true, MTU: 9216, PVID: 8},
		},
		Bonds: []Bond{{"lag3", []string{"port3", "port4"}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

func TestUniFiLoginFailure(t *testing.T) {
	cfg := serve(t, "unifi", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	f, _ := NewFetcher(cfg, "bad")
	if _, err := f.Fetch(context.Background()); err == nil {
		t.Fatal("want a login error")
	}
}

func TestDiff(t *testing.T) {
	live := &Switch{
		VLANs: []VLAN{{3, ""}, {8, ""}},
		Ports: []Port{
			{Name: "p1", Up: true, MTU: 9000, PVID: 3, Tagged: []int{8}},
			{Name: "p2", Up: false, MTU: 1500, PVID: 1},
			{Name: "p3", Up: true, PVID: 3},
		},
		Bonds: []Bond{{"bond1", []string{"p4", "p5"}}},
	}
	tests := []struct {
		name string
		want Config
		diff []string
	}{
		{"in sync", Config{
			VLANs: []VLAN{{1, "default"}, {3, ""}, {8, ""}},
			Ports: []PortSpec{{Name: "p1", Host: "hs-2", PVID: 3, Tagged: []int{8}, MTU: 9000}},
			Bonds: []Bond{{"bond1", []string{"p5", "p4"}}},
		}, nil},
		{"drift", Config{
			VLANs: []VLAN{{20, "mgmt"}},
			Ports: []PortSpec{
				{Name: "p2", Host: "hs-3", PVID: 3, Tagged: []int{8}, MTU: 9000},
				{Name: "p3", PVID: 3, MTU: 9000},
				{Name: "p9"},
			},
			Bonds: []Bond{{"bond1", []string{"p4"}}, {"bond2", nil}},
		}, []string{
			"vlan 20 mgmt: missing",
			"port p2 (hs-3): link down",
			"port p2 (hs-3): pvid 1, want 3",
			"port p2 (hs-3): tagged [], want [8]",
			"port p2 (hs-3): mtu 1500, want 9000",
			"port p3: mtu not reported by the API, want 9000",
			"port p9: not found",
			"bond bond1: members [p4 p5], want [p4]",
			"bond bond2: missing",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Diff(tt.want, live); !reflect.DeepEqual(got, tt.diff) {
				t.Fatalf("got  %q\nwant %q", got, tt.diff)
			}
		})
	}
}

func TestParseIDs(t *testing.T) {
	if got := parseIDs("8, 10,100-102,8,x"); !reflect.DeepEqual(got, []int{8, 10, 100, 101, 102}) {
		t.Fatal(got)
	}
}
