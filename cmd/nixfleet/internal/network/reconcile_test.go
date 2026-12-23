package network

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
)

type row = map[string]string

// fakeROS is a RouterOS switch that keeps the writes and records each request.
type fakeROS struct {
	t      *testing.T
	tables map[string][]row
	writes []string
	fail   string // path prefix of a write that returns HTTP 400
	noRead string // path of a GET that returns HTTP 500
	short  string // path of a GET whose answer stops early
	drop   string // path prefix of a write that closes the connection
	ignore bool   // accept each write but do not change the state
	after  func() // runs when a write arrives
	nextID int
}

func newFakeROS(t *testing.T) *fakeROS {
	iface := func(name, typ string) row {
		return row{"name": name, "type": typ, "running": "true", "mtu": "1500", "actual-mtu": "1500"}
	}
	ether := func(id, name string) row {
		return row{".id": id, "name": name, "mtu": "1500", "l2mtu": "9216"}
	}
	f := &fakeROS{t: t, tables: map[string][]row{
		"/rest/interface": {
			iface("ether1", "ether"), iface("sfp1", "ether"), iface("sfp2", "ether"), iface("sfp3", "ether"),
			iface("sfp4", "ether"), iface("sfp5", "ether"), iface("sfp6", "ether"),
			iface("bridge", "bridge"), iface("bond1", "bond"),
		},
		"/rest/interface/ethernet": {
			ether("*1", "ether1"), ether("*2", "sfp1"), ether("*3", "sfp2"), ether("*4", "sfp3"),
			ether("*5", "sfp4"), ether("*6", "sfp5"), ether("*7", "sfp6"),
		},
		"/rest/interface/bridge": {{".id": "*B", "name": "bridge", "vlan-filtering": "true"}},
		"/rest/interface/bridge/port": {
			{".id": "*P1", "interface": "ether1", "pvid": "99", "bridge": "bridge"},
			{".id": "*P2", "interface": "sfp1", "pvid": "1", "bridge": "bridge"},
			{".id": "*P3", "interface": "sfp2", "pvid": "1", "bridge": "bridge"},
			{".id": "*P4", "interface": "bond1", "pvid": "1", "bridge": "bridge"},
		},
		"/rest/interface/bridge/vlan": {
			{".id": "*V99", "vlan-ids": "99", "tagged": "bridge", "untagged": "ether1"},
			{".id": "*V8", "vlan-ids": "8", "tagged": "bridge,sfp1", "comment": "storage"},
		},
		"/rest/interface/bonding": {{".id": "*A", "name": "bond1", "slaves": "sfp5,sfp6", "mtu": "1500"}},
	}}
	return f
}

// row returns the row of a table that has the key and value.
func (f *fakeROS) row(table, key, val string) row {
	for _, r := range f.tables["/rest"+table] {
		if r[key] == val {
			return r
		}
	}
	f.t.Fatalf("fake: no row %s=%s in %s", key, val, table)
	return nil
}

func (f *fakeROS) add(table string, r row) {
	f.tables["/rest"+table] = append(f.tables["/rest"+table], r)
}

func (f *fakeROS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		if r.URL.Path == f.noRead {
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}
		if r.ContentLength != 0 || r.Header.Get("Content-Type") != "" {
			f.t.Errorf("fake: GET %s has a body", r.URL.Path)
		}
		if r.URL.Path == f.short {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte("[]"))
			return
		}
		rows, ok := f.tables[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(rows)
		return
	}
	body := row{}
	_ = json.NewDecoder(r.Body).Decode(&body)
	b, _ := json.Marshal(body)
	f.writes = append(f.writes, fmt.Sprintf("%s %s %s", r.Method, r.URL.Path, b))
	if r.Header.Get("Content-Type") != "application/json" { // RouterOS needs it
		http.Error(w, "not JSON", http.StatusUnsupportedMediaType)
		return
	}
	if f.after != nil {
		f.after()
	}
	if f.drop != "" && strings.HasPrefix(r.URL.Path, f.drop) {
		panic(http.ErrAbortHandler)
	}
	if f.fail != "" && strings.HasPrefix(r.URL.Path, f.fail) {
		http.Error(w, `{"detail":"nope"}`, http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPut:
		if !f.ignore {
			f.nextID++
			body[".id"] = fmt.Sprintf("*N%d", f.nextID)
			f.tables[r.URL.Path] = append(f.tables[r.URL.Path], body)
			if r.URL.Path == "/rest/interface/bonding" {
				f.add("/interface", row{"name": body["name"], "type": "bond", "running": "true", "mtu": body["mtu"]})
			}
		}
		w.WriteHeader(http.StatusCreated)
	case http.MethodPatch:
		i := strings.LastIndex(r.URL.Path, "/")
		table, id := r.URL.Path[:i], r.URL.Path[i+1:]
		target := f.row(strings.TrimPrefix(table, "/rest"), ".id", id)
		if f.ignore {
			return
		}
		for k, v := range body {
			target[k] = v
		}
		if mtu := body["mtu"]; mtu != "" {
			iface := f.row("/interface", "name", target["name"])
			iface["mtu"], iface["actual-mtu"] = mtu, mtu
		}
	default:
		f.t.Errorf("fake: forbidden method %s %s", r.Method, r.URL.Path)
	}
}

// baseConfig matches newFakeROS: the plan has no change.
func baseConfig() Config {
	return Config{
		ManagementPort: "ether1",
		VLANs:          []VLAN{{8, "storage"}, {99, "mgmt"}},
		Ports:          []PortSpec{{Name: "sfp1", PVID: 1, Tagged: []int{8}}},
		Bonds:          []Bond{{"bond1", []string{"sfp5", "sfp6"}}},
	}
}

type scenario struct {
	name string
	cfg  func(c *Config)
	sw   func(f *fakeROS)
}

func (s scenario) start(t *testing.T) (*fakeROS, *Reconciler) {
	t.Helper()
	f := newFakeROS(t)
	if s.sw != nil {
		s.sw(f)
	}
	addr := serve(t, "routeros", f)
	cfg := baseConfig()
	cfg.Enable, cfg.Vendor, cfg.Host, cfg.Port, cfg.User = true, addr.Vendor, addr.Host, addr.Port, addr.User
	if s.cfg != nil {
		s.cfg(&cfg)
	}
	r, err := NewReconciler(cfg, "pw")
	if err != nil {
		t.Fatal(err)
	}
	return f, r
}

func writes(p Plan) []string {
	var out []string
	for _, c := range p.Changes {
		b, _ := json.Marshal(c.body)
		out = append(out, fmt.Sprintf("%s /rest%s %s", c.method, c.path, b))
	}
	return out
}

func containsAll(t *testing.T, label string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %q, want %q", label, got, want)
	}
	for i := range want {
		if !strings.Contains(got[i], want[i]) {
			t.Fatalf("%s[%d]: got %q, want it to contain %q", label, i, got[i], want[i])
		}
	}
}

func port(c *Config, p PortSpec) { c.Ports = append(c.Ports, p) }

func TestReconcilePlan(t *testing.T) {
	tests := []struct {
		scenario
		want []string // planned writes, in order
		kept []string // items that must be in Kept
		note []string // items that must be in Notes, with no other note
		all  []string // when set, the full Kept list
	}{
		{scenario: scenario{name: "no drift"},
			all: []string{"port ether1: not declared", "port sfp2: not declared", "port sfp3: not declared", "port sfp4: not declared"}},
		{scenario: scenario{name: "vlan writes are in ID order", cfg: func(c *Config) { c.VLANs = append(c.VLANs, VLAN{30, ""}, VLAN{20, ""}) }},
			want: []string{
				`PUT /rest/interface/bridge/vlan {"bridge":"bridge","vlan-ids":"20"}`,
				`PUT /rest/interface/bridge/vlan {"bridge":"bridge","vlan-ids":"30"}`,
			}},
		{scenario: scenario{name: "missing vlan", cfg: func(c *Config) { c.VLANs = append(c.VLANs, VLAN{20, "lab"}) }},
			want: []string{`PUT /rest/interface/bridge/vlan {"bridge":"bridge","comment":"lab","vlan-ids":"20"}`}},
		{scenario: scenario{name: "vlan 1 is not created", cfg: func(c *Config) { c.VLANs = append(c.VLANs, VLAN{1, "default"}) }}},
		{scenario: scenario{name: "missing tagged membership", cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", PVID: 1, Tagged: []int{8}}) }},
			want: []string{`PATCH /rest/interface/bridge/vlan/*V8 {"tagged":"bridge,sfp1,sfp2"}`}},
		{scenario: scenario{name: "duplicate tagged ID", cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", Tagged: []int{8, 8}}) }},
			want: []string{`PATCH /rest/interface/bridge/vlan/*V8 {"tagged":"bridge,sfp1,sfp2"}`}},
		{scenario: scenario{name: "duplicate tagged ID on a new vlan", cfg: func(c *Config) {
			c.VLANs = append(c.VLANs, VLAN{20, ""})
			port(c, PortSpec{Name: "sfp2", Tagged: []int{20, 20}})
		}}, want: []string{`PUT /rest/interface/bridge/vlan {"bridge":"bridge","tagged":"sfp2","vlan-ids":"20"}`}},
		{scenario: scenario{name: "tag on a vlan with only a dynamic entry",
			cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", Tagged: []int{30}}) },
			sw: func(f *fakeROS) {
				f.add("/interface/bridge/vlan", row{".id": "*D", "vlan-ids": "30", "dynamic": "true", "current-tagged": "bridge"})
			}},
			want: []string{`PUT /rest/interface/bridge/vlan {"bridge":"bridge","tagged":"sfp2","vlan-ids":"30"}`}},
		{scenario: scenario{name: "range entry where the port takes all IDs",
			cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", Tagged: []int{40, 41}}) },
			sw: func(f *fakeROS) {
				f.add("/interface/bridge/vlan", row{".id": "*R", "vlan-ids": "40-41", "tagged": "bridge"})
			}},
			want: []string{`PATCH /rest/interface/bridge/vlan/*R {"tagged":"bridge,sfp2"}`}},
		{scenario: scenario{name: "pvid drift", cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", PVID: 8}) }},
			want: []string{`PATCH /rest/interface/bridge/port/*P3 {"pvid":"8"}`}},
		{scenario: scenario{name: "pvid back to 1", cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", PVID: 1}) },
			sw: func(f *fakeROS) { f.row("/interface/bridge/port", ".id", "*P3")["pvid"] = "8" }},
			want: []string{`PATCH /rest/interface/bridge/port/*P3 {"pvid":"1"}`}},
		{scenario: scenario{name: "two ports on a new vlan", cfg: func(c *Config) {
			c.VLANs = append(c.VLANs, VLAN{20, ""})
			c.Ports[0].Tagged = []int{8, 20}
			port(c, PortSpec{Name: "sfp2", Tagged: []int{20}})
		}}, want: []string{`PUT /rest/interface/bridge/vlan {"bridge":"bridge","tagged":"sfp1,sfp2","vlan-ids":"20"}`}},
		{scenario: scenario{name: "new bond without an mtu, link not known", cfg: func(c *Config) {
			c.Bonds = append(c.Bonds, Bond{"bond2", []string{"sfp3", "sfp4"}})
			port(c, PortSpec{Name: "bond2", Host: "hs-3"})
		}}, want: []string{
			`PUT /rest/interface/bonding {"mode":"802.3ad","name":"bond2","slaves":"sfp3,sfp4"}`,
			`PUT /rest/interface/bridge/port {"bridge":"bridge","interface":"bond2","pvid":"1"}`,
		}},
		{scenario: scenario{name: "link up is not a note", cfg: func(c *Config) { c.Ports[0].Host = "hs-2" }}},
		{scenario: scenario{name: "the actual mtu decides", cfg: func(c *Config) { c.Ports[0].MTU = 9000 },
			sw: func(f *fakeROS) { f.row("/interface", "name", "sfp1")["mtu"] = "9000" }},
			want: []string{`PATCH /rest/interface/ethernet/*2 {"mtu":"9000"}`}},
		{scenario: scenario{name: "mtu too low", cfg: func(c *Config) { c.Ports[0].MTU = 9000 }},
			want: []string{`PATCH /rest/interface/ethernet/*2 {"mtu":"9000"}`}},
		{scenario: scenario{name: "bond mtu too low", cfg: func(c *Config) { port(c, PortSpec{Name: "bond1", MTU: 9000}) }},
			want: []string{`PATCH /rest/interface/bonding/*A {"mtu":"9000"}`}},
		{scenario: scenario{name: "missing bond", cfg: func(c *Config) {
			c.Bonds = append(c.Bonds, Bond{"bond2", []string{"sfp3", "sfp4"}})
			port(c, PortSpec{Name: "bond2", PVID: 8, MTU: 9000})
		}}, want: []string{
			`PUT /rest/interface/bonding {"mode":"802.3ad","mtu":"9000","name":"bond2","slaves":"sfp3,sfp4"}`,
			`PUT /rest/interface/bridge/port {"bridge":"bridge","interface":"bond2","pvid":"8"}`,
		}},
		{scenario: scenario{name: "missing bond member", cfg: func(c *Config) { c.Bonds[0].Members = []string{"sfp5", "sfp6", "sfp3"} }},
			want: []string{`PATCH /rest/interface/bonding/*A {"slaves":"sfp5,sfp6,sfp3"}`}},
		{scenario: scenario{name: "undeclared objects are kept", sw: func(f *fakeROS) {
			f.add("/interface/bridge/vlan", row{".id": "*V50", "vlan-ids": "50", "tagged": "sfp1"})
			f.add("/interface", row{"name": "bond9", "type": "bond"})
			f.add("/interface/bonding", row{".id": "*C", "name": "bond9", "slaves": "sfp3,sfp4"})
		}}, kept: []string{"vlan 50: not declared", "port sfp2: not declared", "bond bond9: not declared", "port sfp1: tagged vlan 50 is not declared"}},
		{scenario: scenario{name: "extra bond member is kept", cfg: func(c *Config) { c.Bonds[0].Members = []string{"sfp5"} }},
			kept: []string{"bond bond1: member sfp6 is not declared"}},
		{scenario: scenario{name: "higher mtu is kept", cfg: func(c *Config) { c.Ports[0].MTU = 1400 }},
			kept: []string{"port sfp1: mtu 1500 is higher than 1400"}},
		{scenario: scenario{name: "link down is a note", cfg: func(c *Config) { c.Ports[0].Host = "hs-2" },
			sw: func(f *fakeROS) { f.row("/interface", "name", "sfp1")["running"] = "false" }},
			note: []string{"port sfp1: link down"}},
		{scenario: scenario{name: "mtu not reported is a note", cfg: func(c *Config) { c.Ports[0].MTU = 9000 },
			sw: func(f *fakeROS) {
				i := f.row("/interface", "name", "sfp1")
				i["mtu"], i["actual-mtu"] = "auto", ""
			}}, note: []string{"port sfp1: the API does not report the mtu"}},
		{scenario: scenario{name: "configured mtu higher than actual is not lowered", cfg: func(c *Config) { c.Ports[0].MTU = 9000 },
			sw: func(f *fakeROS) { f.row("/interface/ethernet", "name", "sfp1")["mtu"] = "9500" }},
			note: []string{"port sfp1: the configured mtu is 9500 but the actual mtu is 1500"}},
		{scenario: scenario{name: "vlan filtering off is a note",
			sw: func(f *fakeROS) { f.row("/interface/bridge", "name", "bridge")["vlan-filtering"] = "false" }},
			note: []string{"bridge bridge: vlan-filtering is off"}},
		{scenario: scenario{name: "limit values are accepted", sw: func(f *fakeROS) {
			// A RouterOS bridge with vlan-filtering lists a dynamic VLAN 1.
			f.add("/interface/bridge/vlan", row{".id": "*L", "vlan-ids": "1,4094", "dynamic": "true"})
			f.row("/interface/bridge/port", ".id", "*P3")["pvid"] = "4094"
			f.row("/interface", "name", "sfp3")["mtu"] = "0"
		}}},
		{scenario: scenario{name: "new bond whose port entry is first", cfg: func(c *Config) {
			c.Bonds = append(c.Bonds, Bond{"bond2", []string{"sfp3", "sfp4"}})
			c.Ports = append([]PortSpec{{Name: "bond2", PVID: 8, MTU: 9000}}, c.Ports...)
		}}, want: []string{
			`PUT /rest/interface/bonding {"mode":"802.3ad","mtu":"9000","name":"bond2","slaves":"sfp3,sfp4"}`,
			`PUT /rest/interface/bridge/port {"bridge":"bridge","interface":"bond2","pvid":"8"}`,
		}},
		{scenario: scenario{name: "mtu only with no bridge", cfg: func(c *Config) { c.Ports[0].MTU = 9000 },
			sw: func(f *fakeROS) { f.tables["/rest/interface/bridge"] = []row{} }},
			want: []string{`PATCH /rest/interface/ethernet/*2 {"mtu":"9000"}`}},
		{scenario: scenario{name: "mtu only with two bridges", cfg: func(c *Config) { c.Ports[0].MTU = 9000 },
			sw: func(f *fakeROS) { f.add("/interface/bridge", row{".id": "*B2", "name": "br2"}) }},
			want: []string{`PATCH /rest/interface/ethernet/*2 {"mtu":"9000"}`}},
		{scenario: scenario{name: "equal mtu is not kept", cfg: func(c *Config) { c.Ports[0].MTU = 1500 }},
			all: []string{"port ether1: not declared", "port sfp2: not declared", "port sfp3: not declared", "port sfp4: not declared"}},
		{scenario: scenario{name: "configured mtu equal to declared is written", cfg: func(c *Config) { c.Ports[0].MTU = 9000 },
			sw: func(f *fakeROS) { f.row("/interface/ethernet", "name", "sfp1")["mtu"] = "9000" }},
			want: []string{`PATCH /rest/interface/ethernet/*2 {"mtu":"9000"}`}},
		{scenario: scenario{name: "l2mtu just large enough", cfg: func(c *Config) { c.Ports[0].MTU = 9000 },
			sw: func(f *fakeROS) { f.row("/interface/ethernet", "name", "sfp1")["l2mtu"] = "9004" }},
			want: []string{`PATCH /rest/interface/ethernet/*2 {"mtu":"9000"}`}},
		{scenario: scenario{name: "link down on a port without a host",
			sw: func(f *fakeROS) { f.row("/interface", "name", "sfp1")["running"] = "false" }}},
		{scenario: scenario{name: "the first enabled entry of a VLAN gets the tag",
			cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", Tagged: []int{8}}) },
			sw: func(f *fakeROS) {
				f.add("/interface/bridge/vlan", row{".id": "*Y", "vlan-ids": "8", "tagged": "bridge"})
			}},
			want: []string{`PATCH /rest/interface/bridge/vlan/*V8 {"tagged":"bridge,sfp1,sfp2"}`}},
		{scenario: scenario{name: "routed port with default pvid needs nothing",
			cfg: func(c *Config) { port(c, PortSpec{Name: "sfp3", PVID: 1}) }}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, r := tt.start(t)
			p, err := r.Plan(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(p.Refused) != 0 {
				t.Fatalf("refused: %q", p.Refused)
			}
			if got := writes(p); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got  %q\nwant %q", got, tt.want)
			}
			for label, want := range map[string][2][]string{"kept": {p.Kept, tt.kept}, "note": {p.Notes, tt.note}} {
				for _, w := range want[1] {
					if !slices.ContainsFunc(want[0], func(s string) bool { return strings.Contains(s, w) }) {
						t.Fatalf("%s: %q is not in %q", label, w, want[0])
					}
				}
			}
			if len(p.Notes) != len(tt.note) {
				t.Fatalf("notes: got %q, want %q", p.Notes, tt.note)
			}
			if tt.all != nil && !reflect.DeepEqual(p.Kept, tt.all) {
				t.Fatalf("kept: got %q, want %q", p.Kept, tt.all)
			}
			// A port without a declared mtu has no mtu to keep.
			if slices.ContainsFunc(p.Kept, func(s string) bool { return strings.Contains(s, "higher than 0") }) {
				t.Fatalf("kept: %q", p.Kept)
			}
			if len(f.writes) != 0 {
				t.Fatalf("a plan wrote: %q", f.writes)
			}
		})
	}
}

func TestReconcileGuard(t *testing.T) {
	bonded := func(f *fakeROS) { // ether1 is a slave of bondm
		f.add("/interface", row{"name": "bondm", "type": "bond", "mtu": "1500"})
		f.add("/interface/bonding", row{".id": "*M", "name": "bondm", "slaves": "ether1,sfp3"})
	}
	bondCfg := func(c *Config) { c.Bonds = append(c.Bonds, Bond{"bondm", []string{"ether1", "sfp3", "sfp4"}}) }
	mgmtBond := func(c *Config) { c.ManagementPort = "bond1" }
	tests := []struct {
		scenario
		refused []string // empty = the plan is permitted
		changes int
	}{
		{scenario: scenario{name: "pvid of the port", cfg: func(c *Config) { port(c, PortSpec{Name: "ether1", PVID: 8}) }},
			refused: []string{"management port guard: port ether1: pvid"}},
		{scenario: scenario{name: "mtu of the port", cfg: func(c *Config) { port(c, PortSpec{Name: "ether1", MTU: 9000}) }},
			refused: []string{"management port guard: port ether1: mtu"}},
		{scenario: scenario{name: "tagged vlan added to the port", cfg: func(c *Config) { port(c, PortSpec{Name: "ether1", PVID: 99, Tagged: []int{8}}) }},
			refused: []string{"management port guard: vlan 8"}},
		{scenario: scenario{name: "change to a bond that contains the port", cfg: bondCfg, sw: func(f *fakeROS) {
			bonded(f)
			f.add("/interface/bridge/port", row{".id": "*PM", "interface": "bondm", "pvid": "1"})
			f.tables["/rest/interface/bridge/port"] = f.tables["/rest/interface/bridge/port"][1:]
		}},
			refused: []string{"management port guard: bond bondm"}},
		{scenario: scenario{name: "mtu of a bond that contains the port", sw: bonded,
			cfg: func(c *Config) { port(c, PortSpec{Name: "bondm", MTU: 9000}) }},
			refused: []string{"management port guard: port bondm: mtu"}},
		{scenario: scenario{name: "live member that Nix does not declare", sw: bonded,
			cfg: func(c *Config) {
				c.Bonds = append(c.Bonds, Bond{"bondm", []string{"sfp3"}})
				port(c, PortSpec{Name: "bondm", MTU: 9000})
			}},
			refused: []string{"management port guard: bond bondm: add to bridge", "management port guard: port bondm: mtu"}},
		{scenario: scenario{name: "port as a member of a new bond",
			cfg: func(c *Config) { c.Bonds = append(c.Bonds, Bond{"bond2", []string{"ether1", "sfp3"}}) },
			sw: func(f *fakeROS) { // without a bridge port, only the guard can refuse
				f.tables["/rest/interface/bridge/port"] = f.tables["/rest/interface/bridge/port"][1:]
			}},
			refused: []string{"management port guard: bond bond2", "management port guard: bond bond2"}},
		{scenario: scenario{name: "port as a new member of an existing bond",
			cfg: func(c *Config) { c.Bonds[0].Members = []string{"sfp5", "sfp6", "ether1"} },
			sw: func(f *fakeROS) {
				f.tables["/rest/interface/bridge/port"] = f.tables["/rest/interface/bridge/port"][1:]
			}},
			refused: []string{"management port guard: bond bond1"}},
		{scenario: scenario{name: "management bond, change to a slave",
			cfg: func(c *Config) {
				mgmtBond(c)
				port(c, PortSpec{Name: "sfp5", MTU: 9000})
			}}, refused: []string{"management port guard: port sfp5: mtu"}},
		{scenario: scenario{name: "another port added to the entry of the port",
			cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", Tagged: []int{99}}) }},
			refused: []string{"management port guard: vlan 99"}},
		{scenario: scenario{name: "entry that the port is in through a tagged list",
			cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", Tagged: []int{8}}) },
			sw:  func(f *fakeROS) { f.row("/interface/bridge/vlan", ".id", "*V8")["tagged"] = "bridge,ether1" }},
			refused: []string{"management port guard: vlan 8"}},
		{scenario: scenario{name: "dynamic entry protects the VLAN",
			cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", Tagged: []int{30}}) },
			sw: func(f *fakeROS) {
				f.add("/interface/bridge/vlan", row{".id": "*D", "vlan-ids": "30", "dynamic": "true", "current-untagged": "ether1"})
			}}, refused: []string{"management port guard: vlan 30"}},
		{scenario: scenario{name: "disabled entry protects the VLAN",
			cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", Tagged: []int{8}}) },
			sw: func(f *fakeROS) {
				f.add("/interface/bridge/vlan", row{".id": "*X", "vlan-ids": "8", "current-tagged": "ether1", "disabled": "true"})
			}}, refused: []string{"management port guard: vlan 8"}},
		{scenario: scenario{name: "pvid of the port protects the VLAN",
			cfg: func(c *Config) { c.VLANs = append(c.VLANs, VLAN{77, ""}) },
			sw:  func(f *fakeROS) { f.row("/interface/bridge/port", ".id", "*P1")["pvid"] = "77" }},
			refused: []string{"management port guard: vlan 77"}},

		{scenario: scenario{name: "the port tagged on a new entry", cfg: func(c *Config) {
			c.VLANs = append(c.VLANs, VLAN{20, "lab"})
			port(c, PortSpec{Name: "ether1", PVID: 99, Tagged: []int{20}})
		}}, refused: []string{"management port guard: vlan 20"}},
		{scenario: scenario{name: "entry that the port is in untagged",
			cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", Tagged: []int{8}}) },
			sw:  func(f *fakeROS) { f.row("/interface/bridge/vlan", ".id", "*V8")["untagged"] = "ether1" }},
			refused: []string{"management port guard: vlan 8"}},
		{scenario: scenario{name: "second entry of the VLAN has the port tagged",
			cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", Tagged: []int{8}}) },
			sw: func(f *fakeROS) {
				f.add("/interface/bridge/vlan", row{".id": "*Y", "vlan-ids": "8", "tagged": "ether1"})
			}}, refused: []string{"management port guard: vlan 8"}},
		// Another live bond holds a member of the management bond. The guard must
		// refuse each write that names it, as the member check does.
		{scenario: scenario{name: "management bond member in a new bond", cfg: func(c *Config) {
			mgmtBond(c)
			c.Bonds = []Bond{{"bond2", []string{"sfp5", "sfp3"}}}
		}}, refused: []string{"bond bond2: sfp5 is a member of bond bond1", "management port guard: bond bond2: create"}},
		{scenario: scenario{name: "management bond member in a changed bond", cfg: func(c *Config) {
			mgmtBond(c)
			c.Bonds = []Bond{{"bond1", []string{"sfp5", "sfp6", "sfp3"}}, {"bond2", []string{"sfp4"}}}
		}, sw: func(f *fakeROS) {
			f.add("/interface", row{"name": "bond2", "type": "bond"})
			f.add("/interface/bonding", row{".id": "*C", "name": "bond2", "slaves": "sfp3"})
		}}, refused: []string{
			"bond bond1: sfp3 is a member of bond bond2",
			"management port guard: bond bond1: add member sfp3",
			"management port guard: bond bond2: add member sfp4",
		}},

		{scenario: scenario{name: "another port, another VLAN", cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", PVID: 8, Tagged: []int{8}, MTU: 9000}) }},
			changes: 3},
		{scenario: scenario{name: "pvid of another port set to the management VLAN", cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", PVID: 99}) }},
			changes: 1},
		{scenario: scenario{name: "tag on the pvid VLAN of another port",
			cfg: func(c *Config) {
				c.Ports[0].PVID = 8
				port(c, PortSpec{Name: "sfp2", Tagged: []int{8}})
			},
			sw: func(f *fakeROS) { f.row("/interface/bridge/port", ".id", "*P2")["pvid"] = "8" }},
			changes: 1},
		{scenario: scenario{name: "management port declared without drift", cfg: func(c *Config) { port(c, PortSpec{Name: "ether1", PVID: 99}) }}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, r := tt.start(t)
			p, err := r.Plan(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			containsAll(t, "refused", p.Refused, tt.refused)
			for _, c := range p.Changes {
				if slices.Contains(p.Refused, "management port guard: "+c.Desc) {
					t.Fatalf("refused, but still a change: %q", c.Desc)
				}
			}
			if len(tt.refused) == 0 && len(p.Changes) != tt.changes {
				t.Fatalf("changes: %q", writes(p))
			}
			if len(tt.refused) != 0 {
				if _, err := r.Apply(context.Background(), p); err == nil {
					t.Fatal("apply: want an error")
				}
			}
			if len(f.writes) != 0 {
				t.Fatalf("wrote: %q", f.writes)
			}
		})
	}

	for _, tt := range []struct {
		scenario
		err string
	}{
		{scenario{name: "empty managementPort", cfg: func(c *Config) { c.ManagementPort = "" }}, "managementPort is empty"},
		{scenario{name: "managementPort is a bridge", cfg: func(c *Config) { c.ManagementPort = "bridge" }}, "not a live ether or bond"},
		{scenario{name: "managementPort is a vlan", cfg: func(c *Config) { c.ManagementPort = "vlan99" },
			sw: func(f *fakeROS) { f.add("/interface", row{"name": "vlan99", "type": "vlan"}) }}, "not a live ether or bond"},
		{scenario{name: "managementPort is unknown", cfg: func(c *Config) { c.ManagementPort = "ether9" }}, "not a live ether or bond"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, r := tt.start(t)
			if _, err := r.Plan(context.Background()); err == nil || !strings.Contains(err.Error(), tt.err) {
				t.Fatalf("got %v, want %q", err, tt.err)
			}
			if len(f.writes) != 0 {
				t.Fatalf("wrote: %q", f.writes)
			}
		})
	}
}

func TestReconcileRejects(t *testing.T) {
	if r, err := NewReconciler(Config{Vendor: "acme"}, "pw"); err == nil || r != nil {
		t.Fatalf("unknown vendor: %v, %v", r, err)
	}
	set := func(table, id, key, val string) func(*fakeROS) {
		return func(f *fakeROS) { f.row(table, ".id", id)[key] = val }
	}
	// Each row needs a change, so that the planner reads the .id.
	mtu := func(c *Config) { c.Ports[0].MTU = 9000 }
	errs := []struct {
		scenario
		err string
	}{
		{scenario{name: "empty .id of a port", cfg: mtu, sw: func(f *fakeROS) { f.row("/interface/ethernet", "name", "sfp1")[".id"] = "" }}, ".id"},
		{scenario{name: "empty .id of a vlan entry", cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", Tagged: []int{8}}) }, sw: set("/interface/bridge/vlan", "*V8", ".id", "")}, ".id"},
		{scenario{name: "empty .id of a bridge port", cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", PVID: 8}) }, sw: set("/interface/bridge/port", "*P3", ".id", "")}, ".id"},
		{scenario{name: "empty .id of a bond", cfg: func(c *Config) { c.Bonds[0].Members = []string{"sfp5", "sfp6", "sfp3"} }, sw: set("/interface/bonding", "*A", ".id", "")}, ".id"},
		{scenario{name: "disabled", sw: set("/interface/bridge/vlan", "*V8", "disabled", "yes")}, "disabled"},
		{scenario{name: "dynamic", sw: set("/interface/bridge/vlan", "*V8", "dynamic", "1")}, "dynamic"},
		{scenario{name: "vlan-filtering", sw: set("/interface/bridge", "*B", "vlan-filtering", "on")}, "vlan-filtering"},
		{scenario{name: "vlan-ids word", sw: set("/interface/bridge/vlan", "*V8", "vlan-ids", "8,x")}, "vlan-ids"},
		{scenario{name: "vlan-ids zero", sw: set("/interface/bridge/vlan", "*V8", "vlan-ids", "0")}, "vlan-ids"},
		{scenario{name: "vlan-ids high", sw: set("/interface/bridge/vlan", "*V8", "vlan-ids", "4095")}, "vlan-ids"},
		{scenario{name: "vlan-ids reversed", sw: set("/interface/bridge/vlan", "*V8", "vlan-ids", "9-8")}, "vlan-ids"},
		{scenario{name: "vlan-ids half range", sw: set("/interface/bridge/vlan", "*V8", "vlan-ids", "8-")}, "vlan-ids"},
		{scenario{name: "vlan-ids empty", sw: set("/interface/bridge/vlan", "*V8", "vlan-ids", "")}, "vlan-ids"},
		{scenario{name: "pvid zero", sw: set("/interface/bridge/port", "*P2", "pvid", "0")}, "pvid"},
		{scenario{name: "pvid absent", sw: set("/interface/bridge/port", "*P2", "pvid", "")}, "pvid"},
		{scenario{name: "pvid high", sw: set("/interface/bridge/port", "*P2", "pvid", "4095")}, "pvid"},
		{scenario{name: "mtu", sw: func(f *fakeROS) { f.row("/interface", "name", "sfp1")["mtu"] = "big" }}, "mtu"},
		{scenario{name: "actual-mtu", sw: func(f *fakeROS) { f.row("/interface", "name", "sfp1")["actual-mtu"] = "-1" }}, "actual-mtu"},
		{scenario{name: "l2mtu", sw: set("/interface/ethernet", "*2", "l2mtu", "9k")}, "l2mtu"},
		{scenario{name: "tagged interface list", sw: set("/interface/bridge/vlan", "*V8", "tagged", "bridge,LAN")}, "LAN"},
		{scenario{name: "untagged orphan", sw: set("/interface/bridge/vlan", "*V8", "untagged", "*1A")}, "*1A"},
		{scenario{name: "current-tagged", sw: set("/interface/bridge/vlan", "*V8", "current-tagged", "nope")}, "nope"},
		{scenario{name: "current-untagged", sw: set("/interface/bridge/vlan", "*V8", "current-untagged", "sfp1,")}, "current-untagged"},
		{scenario{name: "slaves", sw: set("/interface/bonding", "*A", "slaves", "sfp5,*1A")}, "*1A"},
		{scenario{name: "bridge port interface", sw: set("/interface/bridge/port", "*P2", "interface", "*1A")}, "*1A"},

		{scenario{name: "empty port name", cfg: func(c *Config) { port(c, PortSpec{}) }}, "name"},
		{scenario{name: "comma in a bond name", cfg: func(c *Config) { c.Bonds[0].Name = "a,b" }}, "name"},
		{scenario{name: "comma in a member", cfg: func(c *Config) { c.Bonds[0].Members = []string{"sfp5,sfp6"} }}, "name"},
		{scenario{name: "duplicate vlan", cfg: func(c *Config) { c.VLANs = append(c.VLANs, VLAN{8, "x"}) }}, "twice"},
		{scenario{name: "duplicate port", cfg: func(c *Config) { port(c, PortSpec{Name: "sfp1"}) }}, "twice"},
		{scenario{name: "duplicate bond", cfg: func(c *Config) { c.Bonds = append(c.Bonds, Bond{"bond1", []string{"sfp3"}}) }}, "twice"},
		{scenario{name: "bond without members", cfg: func(c *Config) { c.Bonds[0].Members = nil }}, "no members"},
		{scenario{name: "member in two bonds", cfg: func(c *Config) { c.Bonds = append(c.Bonds, Bond{"bond2", []string{"sfp5"}}) }}, "two bonds"},
	}
	for _, tt := range errs {
		t.Run(tt.name, func(t *testing.T) {
			f, r := tt.start(t)
			p, err := r.Plan(context.Background())
			if err == nil || !strings.Contains(err.Error(), tt.err) {
				t.Fatalf("got %v (plan %q), want an error with %q", err, writes(p), tt.err)
			}
			if len(p.Changes) != 0 || len(f.writes) != 0 {
				t.Fatalf("changes %q, writes %q", writes(p), f.writes)
			}
		})
	}

	entry := func(r row) func(*fakeROS) {
		return func(f *fakeROS) { f.add("/interface/bridge/vlan", r) }
	}
	tag := func(name string, ids ...int) func(*Config) {
		return func(c *Config) { port(c, PortSpec{Name: name, Tagged: ids}) }
	}
	newBond := func(members ...string) func(*Config) {
		return func(c *Config) { c.Bonds = append(c.Bonds, Bond{"bond2", members}) }
	}
	// The changes that a refused plan still lists. The other rows list none.
	bond2 := func(members string) []string {
		return []string{"bond bond2: create with " + members, "bond bond2: add to bridge bridge with pvid 1"}
	}
	planned := map[string][]string{
		"no bridge":                       {"vlan 20: create"},
		"two bridges":                     {"vlan 20: create"},
		"new bond with no bridge":         {"bond bond2: create with sfp3", "bond bond2: add to bridge  with pvid 1"},
		"slave of a new bond with tagged": bond2("sfp3"),
		"new member is a bridge port":     bond2("sfp2, sfp3"),
		"new member is a slave":           bond2("sfp5, sfp3"),
		"new member does not exist":       bond2("sfp9"),
		"new member is not ether":         bond2("bond1"),
		"l2mtu too small":                 {"port sfp1: mtu 1500 -> 9000"},
		"l2mtu of a live bond member":     {"port bond1: mtu 1500 -> 9000"},
		"l2mtu only in /interface":        {"port sfp1: mtu 1500 -> 9000"},
		"l2mtu of a live bond":            {"port bond1: mtu 1500 -> 9000"},
		"pvid with two bridges":           {"port sfp2: pvid 1 -> 8"},
		"l2mtu of a new bond member":      bond2("sfp3"),
	}
	refused := []struct {
		scenario
		want string
	}{
		{scenario{name: "port does not exist", cfg: func(c *Config) { port(c, PortSpec{Name: "sfp9", PVID: 8}) }}, "port sfp9: not found"},
		{scenario{name: "declared port is a bridge", cfg: func(c *Config) { port(c, PortSpec{Name: "bridge"}) }}, "port bridge: not found"},
		{scenario{name: "no bridge", cfg: func(c *Config) { c.VLANs = append(c.VLANs, VLAN{20, ""}) },
			sw: func(f *fakeROS) { f.tables["/rest/interface/bridge"] = []row{} }}, "exactly one bridge"},
		{scenario{name: "new bond with no bridge", cfg: newBond("sfp3"),
			sw: func(f *fakeROS) { f.tables["/rest/interface/bridge"] = []row{} }}, "exactly one bridge"},
		{scenario{name: "two bridges", cfg: func(c *Config) { c.VLANs = append(c.VLANs, VLAN{20, ""}) },
			sw: func(f *fakeROS) { f.add("/interface/bridge", row{".id": "*B2", "name": "br2"}) }}, "exactly one bridge"},
		{scenario{name: "pvid with two bridges", cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", PVID: 8}) },
			sw: func(f *fakeROS) { f.add("/interface/bridge", row{".id": "*B2", "name": "br2"}) }}, "exactly one bridge"},
		{scenario{name: "routed port with pvid 2", cfg: func(c *Config) { port(c, PortSpec{Name: "sfp3", PVID: 2}) }}, "port sfp3: not in the bridge"},
		{scenario{name: "routed port", cfg: func(c *Config) { port(c, PortSpec{Name: "sfp3", PVID: 8}) }}, "port sfp3: not in the bridge"},
		{scenario{name: "slave of a live bond with pvid", cfg: func(c *Config) { port(c, PortSpec{Name: "sfp5", PVID: 8}) }}, "declare pvid and tagged on bond bond1"},
		{scenario{name: "slave of a new bond with tagged", cfg: func(c *Config) {
			newBond("sfp3")(c)
			port(c, PortSpec{Name: "sfp3", Tagged: []int{8}})
		}}, "declare pvid and tagged on bond bond2"},
		{scenario{name: "new member is a bridge port", cfg: newBond("sfp2", "sfp3")}, "sfp2 is a bridge port"},
		{scenario{name: "new member is a slave", cfg: func(c *Config) { c.Bonds = []Bond{{"bond2", []string{"sfp5", "sfp3"}}} }}, "sfp5 is a member of bond bond1"},
		{scenario{name: "new member does not exist", cfg: newBond("sfp9")}, "sfp9 is not a live ether port"},
		{scenario{name: "new member is not ether", cfg: newBond("bond1")}, "bond1 is not a live ether port"},
		{scenario{name: "bond name in use", cfg: func(c *Config) { c.Bonds = append(c.Bonds, Bond{"sfp4", []string{"sfp3"}}) }}, "bond sfp4: the name is in use"},
		{scenario{name: "unknown pvid", cfg: func(c *Config) { port(c, PortSpec{Name: "sfp2", PVID: 55}) }}, "vlan 55 is not declared and not live"},
		{scenario{name: "unknown tagged", cfg: tag("sfp2", 55)}, "vlan 55 is not declared and not live"},
		{scenario{name: "disabled entry", cfg: tag("sfp2", 60), sw: entry(row{".id": "*X", "vlan-ids": "60", "disabled": "true"})}, "declared and not live"},
		{scenario{name: "declared VLAN with a disabled entry", cfg: func(c *Config) { c.VLANs = append(c.VLANs, VLAN{60, ""}) },
			sw: entry(row{".id": "*X", "vlan-ids": "60", "disabled": "true"})}, "vlan 60: its static entry is disabled"},
		{scenario{name: "range entry", cfg: tag("sfp2", 40), sw: entry(row{".id": "*R", "vlan-ids": "40-41"})}, "must not carry all"},
		{scenario{name: "range entry where the port does not take all IDs", cfg: func(c *Config) {
			c.Ports[0].Tagged = []int{8, 41}
			port(c, PortSpec{Name: "sfp2", Tagged: []int{40}})
		}, sw: entry(row{".id": "*R", "vlan-ids": "40-41", "tagged": "bridge"})}, "vlan 40-41: port sfp2 must not carry all IDs of this entry"},
		{scenario{name: "l2mtu too small", cfg: mtu, sw: func(f *fakeROS) { // two tables, one refusal
			f.row("/interface", "name", "sfp1")["l2mtu"] = "9003"
			f.row("/interface/ethernet", "name", "sfp1")["l2mtu"] = "9003"
		}}, "l2mtu 9003"},
		{scenario{name: "l2mtu only in /interface", cfg: mtu,
			sw: func(f *fakeROS) { f.row("/interface", "name", "sfp1")["l2mtu"] = "9003" }}, "port sfp1: l2mtu 9003"},
		{scenario{name: "l2mtu of a live bond", cfg: func(c *Config) { port(c, PortSpec{Name: "bond1", MTU: 9000}) },
			sw: set("/interface/bonding", "*A", "l2mtu", "1598")}, "port bond1: l2mtu 1598"},
		{scenario{name: "l2mtu of a live bond member", cfg: func(c *Config) { port(c, PortSpec{Name: "bond1", MTU: 9000}) },
			sw: set("/interface/ethernet", "*6", "l2mtu", "1598")}, "port sfp5: l2mtu 1598"},
		{scenario{name: "l2mtu of a new bond member", cfg: func(c *Config) {
			newBond("sfp3")(c)
			port(c, PortSpec{Name: "bond2", MTU: 9000})
		}, sw: set("/interface/ethernet", "*4", "l2mtu", "1598")}, "l2mtu 1598"},
	}
	for _, tt := range refused {
		t.Run(tt.name, func(t *testing.T) {
			f, r := tt.start(t)
			p, err := r.Plan(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			containsAll(t, "refused", p.Refused, []string{tt.want})
			var changes []string
			for _, c := range p.Changes {
				changes = append(changes, c.Desc)
			}
			if !reflect.DeepEqual(changes, planned[tt.name]) {
				t.Fatalf("changes: got %q, want %q", changes, planned[tt.name])
			}
			if _, err := r.Apply(context.Background(), p); err == nil || len(f.writes) != 0 {
				t.Fatalf("apply: err %v, writes %q", err, f.writes)
			}
		})
	}
}

func TestReconcileApply(t *testing.T) {
	all := scenario{cfg: func(c *Config) {
		c.VLANs = append(c.VLANs, VLAN{20, "lab"})
		c.Bonds[0].Members = []string{"sfp5", "sfp6"}
		c.Bonds = append(c.Bonds, Bond{"bond2", []string{"sfp3", "sfp4"}})
		port(c, PortSpec{Name: "bond2", PVID: 20, Tagged: []int{8}, MTU: 9000})
		port(c, PortSpec{Name: "sfp2", PVID: 8, Tagged: []int{20}, MTU: 9000})
	}}
	want := []string{
		`PUT /rest/interface/bonding {"mode":"802.3ad","mtu":"9000","name":"bond2","slaves":"sfp3,sfp4"}`,
		`PUT /rest/interface/bridge/port {"bridge":"bridge","interface":"bond2","pvid":"20"}`,
		`PUT /rest/interface/bridge/vlan {"bridge":"bridge","comment":"lab","tagged":"sfp2","vlan-ids":"20"}`,
		`PATCH /rest/interface/bridge/vlan/*V8 {"tagged":"bridge,sfp1,bond2"}`,
		`PATCH /rest/interface/bridge/port/*P3 {"pvid":"8"}`,
		`PATCH /rest/interface/ethernet/*3 {"mtu":"9000"}`,
	}
	descs := []string{
		"bond bond2: create with sfp3, sfp4",
		"bond bond2: add to bridge bridge with pvid 20",
		"vlan 20: create with tagged sfp2",
		`vlan 8: tagged "bridge,sfp1" -> "bridge,sfp1,bond2"`,
		"port sfp2: pvid 1 -> 8",
		"port sfp2: mtu 1500 -> 9000",
	}
	ctx := context.Background()
	apply := func(t *testing.T, r *Reconciler) ([]string, error) {
		t.Helper()
		p, err := r.Plan(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return r.Apply(ctx, p)
	}

	t.Run("all kinds, then no change", func(t *testing.T) {
		f, r := all.start(t)
		done, err := apply(t, r)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(f.writes, want) || !reflect.DeepEqual(done, descs) {
			t.Fatalf("got  %q\nwant %q\ndone %q", f.writes, want, done)
		}
		if done, err := apply(t, r); err != nil || len(done) != 0 || len(f.writes) != len(want) {
			t.Fatalf("second run: %v, %q, %q", err, done, f.writes)
		}
	})

	t.Run("status shows no drift after apply", func(t *testing.T) {
		f, r := all.start(t)
		if _, err := apply(t, r); err != nil {
			t.Fatal(err)
		}
		live := buildRouterOS(rosResource{}, decode[rosInterface](t, f, "/interface"), decode[rosBridgePort](t, f, "/interface/bridge/port"),
			decode[rosBridgeVLAN](t, f, "/interface/bridge/vlan"), decode[rosBond](t, f, "/interface/bonding"))
		if drift := Diff(r.cfg, live); len(drift) != 0 {
			t.Fatalf("drift: %q", drift)
		}
	})

	t.Run("a write fails", func(t *testing.T) {
		f, r := scenario{cfg: all.cfg, sw: func(f *fakeROS) { f.fail = "/rest/interface/bridge/vlan" }}.start(t)
		done, err := apply(t, r)
		if err == nil || !strings.Contains(err.Error(), "HTTP 400") {
			t.Fatal(err)
		}
		if len(done) != 2 || !reflect.DeepEqual(f.writes, want[:3]) {
			t.Fatalf("done %q, writes %q", done, f.writes)
		}
	})

	t.Run("a read fails", func(t *testing.T) {
		for _, path := range []string{"/interface", "/interface/ethernet", "/interface/bridge", "/interface/bridge/port", "/interface/bridge/vlan", "/interface/bonding"} {
			f, r := all.start(t)
			f.noRead = "/rest" + path
			if _, err := r.Plan(ctx); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
				t.Fatalf("%s: err %v", path, err)
			}
		}
	})

	t.Run("a read stops early", func(t *testing.T) {
		// Without this error the guard would use an empty VLAN list.
		f, r := all.start(t)
		f.short = "/rest/interface/bridge/vlan"
		if _, err := r.Plan(ctx); err == nil || !strings.Contains(err.Error(), "unexpected EOF") {
			t.Fatalf("err %v", err)
		}
	})

	t.Run("a host that is not valid", func(t *testing.T) {
		_, r := scenario{cfg: func(c *Config) { c.Host = "bad host" }}.start(t)
		if _, err := r.Plan(ctx); err == nil || !strings.Contains(err.Error(), "invalid character") {
			t.Fatalf("err %v", err)
		}
	})

	t.Run("the check after apply cannot read", func(t *testing.T) {
		f, r := all.start(t)
		f.after = func() { f.noRead = "/rest/interface" }
		done, err := apply(t, r)
		if err == nil || !strings.Contains(err.Error(), "check after apply") || len(done) != len(want) {
			t.Fatalf("done %q, err %v", done, err)
		}
	})

	t.Run("a write loses the connection", func(t *testing.T) {
		f, r := scenario{cfg: all.cfg, sw: func(f *fakeROS) { f.drop = "/rest/interface/bridge/vlan" }}.start(t)
		done, err := apply(t, r)
		if err == nil || !strings.Contains(err.Error(), "vlan 20: create") || len(done) != 2 || !reflect.DeepEqual(f.writes, want[:3]) {
			t.Fatalf("done %q, writes %q, err %v", done, f.writes, err)
		}
	})

	t.Run("the state does not change", func(t *testing.T) {
		_, r := scenario{cfg: func(c *Config) { c.Ports[0].MTU = 9000 }, sw: func(f *fakeROS) { f.ignore = true }}.start(t)
		done, err := apply(t, r)
		if err == nil || !strings.Contains(err.Error(), "did not converge") || len(done) != 1 {
			t.Fatalf("done %q, err %v", done, err)
		}
	})

	t.Run("the check after apply refuses an item", func(t *testing.T) {
		f, r := scenario{cfg: func(c *Config) {
			port(c, PortSpec{Name: "sfp2", PVID: 8})
			port(c, PortSpec{Name: "sfp3"})
		}}.start(t)
		f.after = func() { // sfp3 goes away, so the next plan has only a refused item
			f.tables["/rest/interface"] = slices.DeleteFunc(f.tables["/rest/interface"], func(i row) bool { return i["name"] == "sfp3" })
		}
		done, err := apply(t, r)
		if err == nil || !strings.Contains(err.Error(), "did not converge: port sfp3: not found") || len(done) != 1 {
			t.Fatalf("done %q, err %v", done, err)
		}
	})

	t.Run("one refused item stops all writes", func(t *testing.T) {
		f, r := scenario{cfg: func(c *Config) {
			port(c, PortSpec{Name: "sfp2", PVID: 8})
			port(c, PortSpec{Name: "sfp9"})
		}}.start(t)
		done, err := apply(t, r)
		if err == nil || len(done) != 0 || len(f.writes) != 0 {
			t.Fatalf("done %q, writes %q, err %v", done, f.writes, err)
		}
	})
}

func decode[T any](t *testing.T, f *fakeROS, table string) []T {
	t.Helper()
	b, err := json.Marshal(f.tables["/rest"+table])
	if err != nil {
		t.Fatal(err)
	}
	var out []T
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
