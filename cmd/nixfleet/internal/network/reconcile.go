package network

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// Plan is the difference between Nix and the switch, as ordered writes.
// Apply writes nothing when Refused is not empty.
type Plan struct {
	Changes []Change
	Refused []string // declared state that reconcile does not write
	Kept    []string // live objects and values that Nix does not declare
	Notes   []string
}

// Change is one write to the switch.
type Change struct {
	Desc         string
	method, path string
	body         map[string]string
	refs         []string // interfaces that the write changes or names
	vlans        []int    // IDs of the VLAN entry that the write changes
}

// Reconciler writes the declared state to a RouterOS switch. It never removes
// an object or a value.
type Reconciler struct {
	cfg Config
	ros *routerOS
}

// NewReconciler returns a reconciler for a RouterOS switch.
func NewReconciler(cfg Config, password string) (*Reconciler, error) {
	if cfg.Vendor == "unifi" {
		return nil, fmt.Errorf("reconcile does not write to unifi switches yet (nixfleet-bng)")
	}
	f, err := NewFetcher(cfg, password)
	if err != nil {
		return nil, err
	}
	return &Reconciler{cfg: cfg, ros: f.(*routerOS)}, nil
}

type rosRow = map[string]string

// rosState is the live data that the planner uses.
type rosState struct {
	ifaces, ethers, bridges, bridgePorts, bridgeVLANs, bonds []rosRow
}

// read gets the live data. It rejects each value that is not in the accepted
// form, because the guard cannot trust a list that it cannot read in full.
func (r *Reconciler) read(ctx context.Context) (rosState, error) {
	var s rosState
	names := map[string]bool{}
	// /interface is first: the other tables refer to its names.
	for _, t := range []struct {
		path string
		rows *[]rosRow
	}{
		{"/interface", &s.ifaces},
		{"/interface/ethernet", &s.ethers},
		{"/interface/bridge", &s.bridges},
		{"/interface/bridge/port", &s.bridgePorts},
		{"/interface/bridge/vlan", &s.bridgeVLANs},
		{"/interface/bonding", &s.bonds},
	} {
		if err := r.ros.get(ctx, t.path, t.rows); err != nil {
			return s, err
		}
		for _, row := range *t.rows {
			if t.path == "/interface" {
				names[row["name"]] = true
			}
			if err := checkRow(t.path, row, names); err != nil {
				return s, fmt.Errorf("RouterOS %s: %w", t.path, err)
			}
		}
	}
	return s, nil
}

func checkRow(path string, row rosRow, names map[string]bool) error {
	switch path {
	case "/interface/bridge/port":
		if n, err := strconv.Atoi(row["pvid"]); err != nil || n < 1 || n > 4094 {
			return fmt.Errorf("pvid %q is not 1 to 4094", row["pvid"])
		}
		if !names[row["interface"]] {
			return fmt.Errorf("interface %q is not in /interface", row["interface"])
		}
	case "/interface/bridge/vlan":
		if _, err := vlanIDs(row["vlan-ids"]); err != nil {
			return err
		}
	}
	for key, val := range row {
		switch key {
		case "disabled", "dynamic", "vlan-filtering":
			if val != "true" && val != "false" {
				return fmt.Errorf("%s %q is not true or false", key, val)
			}
		case "mtu", "actual-mtu", "l2mtu":
			if n, err := strconv.Atoi(val); val != "" && val != "auto" && (err != nil || n < 0) {
				return fmt.Errorf("%s %q is not a number", key, val)
			}
		case "tagged", "untagged", "current-tagged", "current-untagged", "slaves":
			if val == "" {
				continue
			}
			for _, n := range strings.Split(val, ",") {
				if !names[n] {
					return fmt.Errorf("%s names %q, which is not in /interface", key, n)
				}
			}
		}
	}
	return nil
}

// vlanIDs reads a VLAN ID list such as "8,100-102". Unlike parseIDs, it
// rejects bad input.
func vlanIDs(s string) ([]int, error) {
	var out []int
	for _, f := range strings.Split(s, ",") {
		lo, hi, isRange := strings.Cut(f, "-")
		if !isRange {
			hi = lo
		}
		a, errA := strconv.Atoi(lo)
		b, errB := strconv.Atoi(hi)
		if errA != nil || errB != nil || a < 1 || b > 4094 || a > b {
			return nil, fmt.Errorf("vlan-ids %q is not a list of IDs from 1 to 4094", s)
		}
		for id := a; id <= b; id++ {
			out = append(out, id)
		}
	}
	return out, nil
}

// checkDeclared rejects a declared state that has no single meaning.
func checkDeclared(c Config) error {
	seen := map[string]bool{}
	unique := func(kind, name string) error {
		if name == "" || strings.Contains(name, ",") {
			return fmt.Errorf("nixfleet.network: %s name %q is empty or has a comma", kind, name)
		}
		if seen[kind+" "+name] {
			return fmt.Errorf("nixfleet.network: %s %q is declared twice", kind, name)
		}
		seen[kind+" "+name] = true
		return nil
	}
	for _, v := range c.VLANs {
		if err := unique("vlan", strconv.Itoa(v.ID)); err != nil {
			return err
		}
	}
	for _, p := range c.Ports {
		if err := unique("port", p.Name); err != nil {
			return err
		}
	}
	members := map[string]bool{}
	for _, b := range c.Bonds {
		if err := unique("bond", b.Name); err != nil {
			return err
		}
		if len(b.Members) == 0 {
			return fmt.Errorf("nixfleet.network: bond %q has no members", b.Name)
		}
		for _, m := range b.Members {
			if err := unique("bond member", m); err != nil && members[m] {
				return fmt.Errorf("nixfleet.network: port %q is a member of two bonds", m)
			} else if err != nil {
				return err
			}
			members[m] = true
		}
	}
	return nil
}

// Plan reads the switch and returns the writes that make it match Nix. It only
// sends GET requests.
func (r *Reconciler) Plan(ctx context.Context) (Plan, error) {
	if r.cfg.ManagementPort == "" {
		return Plan{}, fmt.Errorf("nixfleet.network.managementPort is empty: reconcile cannot protect the management uplink")
	}
	if err := checkDeclared(r.cfg); err != nil {
		return Plan{}, err
	}
	s, err := r.read(ctx)
	if err != nil {
		return Plan{}, err
	}
	return buildPlan(r.cfg, s)
}

// Apply sends the writes of p in order and stops at the first error. Then it
// reads the switch again. done holds the writes that the switch accepted.
func (r *Reconciler) Apply(ctx context.Context, p Plan) (done []string, err error) {
	if len(p.Refused) > 0 {
		return nil, fmt.Errorf("%d refused item(s): nothing changed", len(p.Refused))
	}
	for _, c := range p.Changes {
		if err := r.ros.do(ctx, c.method, c.path, c.body, nil); err != nil {
			return done, fmt.Errorf("%s: %w", c.Desc, err)
		}
		done = append(done, c.Desc)
	}
	if len(done) == 0 {
		return nil, nil
	}
	after, err := r.Plan(ctx)
	if err != nil {
		return done, fmt.Errorf("check after apply: %w", err)
	}
	left := after.Refused
	for _, c := range after.Changes {
		left = append(left, c.Desc)
	}
	if len(left) > 0 {
		return done, fmt.Errorf("the switch did not converge: %s", strings.Join(left, "; "))
	}
	return done, nil
}

// planner holds the indexes of one plan.
type planner struct {
	Plan
	cfg     Config
	s       rosState
	iface   map[string]rosRow
	ether   map[string]rosRow
	bond    map[string]rosRow
	bport   map[string]rosRow   // by interface
	members map[string][]string // bond -> live and declared members
	master  map[string]string   // member -> bond
	carried map[string][]int    // interface -> tagged IDs of enabled entries
	live    map[int]bool        // IDs of enabled entries
	known   map[int]bool        // live or declared IDs
	adds    map[int][]string    // ID -> ports that need the tag
	err     error               // first object without an .id

	// Writes, in the order that Apply sends them.
	bondW, bportW, vlanW, pvidW, mtuW []Change
}

func byKey(rows []rosRow, key string) map[string]rosRow {
	m := map[string]rosRow{}
	for _, row := range rows {
		m[row[key]] = row
	}
	return m
}

func buildPlan(cfg Config, s rosState) (Plan, error) {
	p := &planner{
		cfg: cfg, s: s,
		iface: byKey(s.ifaces, "name"), ether: byKey(s.ethers, "name"), bond: byKey(s.bonds, "name"),
		bport:   byKey(s.bridgePorts, "interface"),
		members: map[string][]string{}, master: map[string]string{}, carried: map[string][]int{},
		live: map[int]bool{}, known: map[int]bool{1: true}, adds: map[int][]string{},
	}
	if !isPort(p.iface[cfg.ManagementPort]) {
		return Plan{}, fmt.Errorf("nixfleet.network.managementPort %q is not a live ether or bond interface", cfg.ManagementPort)
	}
	for _, b := range s.bonds {
		p.addMembers(b["name"], splitList(b["slaves"]))
	}
	for _, b := range cfg.Bonds {
		p.addMembers(b.Name, b.Members)
	}
	for _, v := range s.bridgeVLANs {
		if v["disabled"] == "true" {
			continue
		}
		ids, _ := vlanIDs(v["vlan-ids"]) // checkRow accepted it
		for _, id := range ids {
			p.live[id], p.known[id] = true, true
		}
		for _, port := range splitList(v["tagged"]) {
			p.carried[port] = append(p.carried[port], ids...)
		}
	}
	for _, v := range cfg.VLANs {
		p.known[v.ID] = true
	}
	p.bonds()
	for _, port := range cfg.Ports {
		p.port(port)
	}
	p.vlans()
	p.keptObjects()
	p.bridge()
	p.guard()
	if p.err != nil {
		return Plan{}, p.err
	}
	return p.Plan, nil
}

func isPort(iface rosRow) bool { return iface["type"] == "ether" || iface["type"] == "bond" }

func (p *planner) addMembers(bond string, members []string) {
	for _, m := range members {
		if !slices.Contains(p.members[bond], m) {
			p.members[bond] = append(p.members[bond], m)
			p.master[m] = bond
		}
	}
}

func (p *planner) refuse(format string, a ...any) {
	p.Refused = append(p.Refused, fmt.Sprintf(format, a...))
}

func (p *planner) keep(format string, a ...any) {
	p.Kept = append(p.Kept, fmt.Sprintf(format, a...))
}

func (p *planner) note(format string, a ...any) {
	p.Notes = append(p.Notes, fmt.Sprintf(format, a...))
}

func (p *planner) id(row rosRow, desc string) string {
	if row[".id"] == "" && p.err == nil {
		p.err = fmt.Errorf("%s: the switch object has no .id", desc)
	}
	return row[".id"]
}

func (p *planner) declaredBond(name string) bool {
	return slices.ContainsFunc(p.cfg.Bonds, func(b Bond) bool { return b.Name == name })
}

// memberError tells why a port cannot join a bond without a removal.
func (p *planner) memberError(member, bond string) string {
	for _, b := range p.s.bonds {
		if b["name"] != bond && slices.Contains(splitList(b["slaves"]), member) {
			return fmt.Sprintf("%s is a member of bond %s", member, b["name"])
		}
	}
	switch {
	case p.iface[member]["type"] != "ether":
		return member + " is not a live ether port"
	case p.bport[member] != nil:
		return member + " is a bridge port"
	}
	return ""
}

func (p *planner) bonds() {
	for _, b := range p.cfg.Bonds {
		live := p.bond[b.Name]
		if live == nil && p.iface[b.Name] != nil {
			p.refuse("bond %s: the name is in use", b.Name)
			continue
		}
		have := splitList(live["slaves"])
		var missing []string
		for _, m := range b.Members {
			if slices.Contains(have, m) {
				continue
			}
			if why := p.memberError(m, b.Name); why != "" {
				p.refuse("bond %s: %s", b.Name, why)
			}
			missing = append(missing, m)
		}
		for _, m := range have {
			if !slices.Contains(b.Members, m) {
				p.keep("bond %s: member %s is not declared", b.Name, m)
			}
		}
		i := slices.IndexFunc(p.cfg.Ports, func(s PortSpec) bool { return s.Name == b.Name })
		var want PortSpec
		if i >= 0 {
			want = p.cfg.Ports[i]
		}
		switch {
		case live == nil:
			body := map[string]string{"name": b.Name, "slaves": strings.Join(b.Members, ","), "mode": "802.3ad"}
			if want.MTU != 0 {
				body["mtu"] = strconv.Itoa(want.MTU)
				p.checkL2MTU(want.MTU, b.Members...)
			}
			p.bondW = append(p.bondW, Change{
				Desc:   fmt.Sprintf("bond %s: create with %s", b.Name, strings.Join(b.Members, ", ")),
				method: http.MethodPut, path: "/interface/bonding", body: body,
				refs: append([]string{b.Name}, b.Members...),
			})
		case len(missing) > 0:
			all := append(slices.Clone(have), missing...)
			desc := fmt.Sprintf("bond %s: add member %s", b.Name, strings.Join(missing, ", "))
			p.bondW = append(p.bondW, Change{
				Desc: desc, method: http.MethodPatch, path: "/interface/bonding/" + p.id(live, desc),
				body: map[string]string{"slaves": strings.Join(all, ",")},
				refs: append([]string{b.Name}, all...),
			})
		}
		if p.bport[b.Name] == nil {
			pvid := max(want.PVID, 1)
			var bridge string
			if len(p.s.bridges) > 0 {
				bridge = p.s.bridges[0]["name"]
			}
			p.bportW = append(p.bportW, Change{
				Desc:   fmt.Sprintf("bond %s: add to bridge %s with pvid %d", b.Name, bridge, pvid),
				method: http.MethodPut, path: "/interface/bridge/port",
				body: map[string]string{"bridge": bridge, "interface": b.Name, "pvid": strconv.Itoa(pvid)},
				refs: []string{b.Name},
			})
		}
	}
}

// port plans the pvid, tagged VLANs and MTU of one declared port.
func (p *planner) port(want PortSpec) {
	iface := p.iface[want.Name]
	declared := p.declaredBond(want.Name)
	newBond := declared && p.bond[want.Name] == nil
	if !newBond && !isPort(iface) {
		p.refuse("port %s: not found", want.Name)
		return
	}
	if want.Host != "" && !newBond && iface["running"] != "true" {
		p.note("port %s: link down", want.Name)
	}
	// pvid 1 is the Nix default. A port that is not in a bridge needs no write for it.
	needsBridge := want.PVID > 1 || len(want.Tagged) > 0
	switch bport := p.bport[want.Name]; {
	case p.master[want.Name] != "":
		if needsBridge {
			p.refuse("port %s: declare pvid and tagged on bond %s", want.Name, p.master[want.Name])
		}
	case bport == nil && !declared:
		if needsBridge {
			p.refuse("port %s: not in the bridge", want.Name)
		}
	default:
		p.pvid(want, bport)
		p.tagged(want)
	}
	if !newBond { // bonds() sets the mtu of a new bond
		p.mtu(want)
	}
}

func (p *planner) pvid(want PortSpec, bport rosRow) {
	if want.PVID == 0 || bport["pvid"] == strconv.Itoa(want.PVID) {
		return
	}
	if !p.known[want.PVID] {
		p.refuse("port %s: vlan %d is not declared and not live", want.Name, want.PVID)
		return
	}
	if bport == nil { // bonds() adds the bridge port with this pvid
		return
	}
	desc := fmt.Sprintf("port %s: pvid %s -> %d", want.Name, bport["pvid"], want.PVID)
	p.pvidW = append(p.pvidW, Change{
		Desc: desc, method: http.MethodPatch, path: "/interface/bridge/port/" + p.id(bport, desc),
		body: map[string]string{"pvid": strconv.Itoa(want.PVID)},
		refs: []string{want.Name},
	})
}

func (p *planner) tagged(want PortSpec) {
	for _, id := range want.Tagged {
		switch {
		case !p.known[id]:
			p.refuse("port %s: vlan %d is not declared and not live", want.Name, id)
		case !slices.Contains(p.carried[want.Name], id) && !slices.Contains(p.adds[id], want.Name):
			p.adds[id] = append(p.adds[id], want.Name)
		}
	}
	for _, id := range p.carried[want.Name] {
		if !slices.Contains(want.Tagged, id) {
			p.keep("port %s: tagged vlan %d is not declared", want.Name, id)
		}
	}
}

// checkL2MTU refuses an mtu that needs a larger l2mtu. An l2mtu change can drop
// links on other ports, so reconcile does not make it.
func (p *planner) checkL2MTU(mtu int, names ...string) {
	for _, name := range names {
		for _, row := range []rosRow{p.iface[name], p.ether[name], p.bond[name]} {
			if l2, _ := strconv.Atoi(row["l2mtu"]); l2 > 0 && l2 < mtu+4 {
				p.refuse("port %s: l2mtu %d is too small for mtu %d", name, l2, mtu)
				return
			}
		}
	}
}

func (p *planner) mtu(want PortSpec) {
	if want.MTU == 0 {
		return
	}
	iface := p.iface[want.Name]
	got, _ := strconv.Atoi(iface["actual-mtu"])
	if got == 0 {
		got, _ = strconv.Atoi(iface["mtu"]) // "auto" stays 0
	}
	switch {
	case got == 0:
		p.note("port %s: the API does not report the mtu", want.Name)
		return
	case got > want.MTU:
		p.keep("port %s: mtu %d is higher than %d", want.Name, got, want.MTU)
		return
	case got == want.MTU:
		return
	}
	table, row := "/interface/ethernet/", p.ether[want.Name]
	if iface["type"] == "bond" {
		table, row = "/interface/bonding/", p.bond[want.Name]
	}
	if set, _ := strconv.Atoi(row["mtu"]); set > want.MTU {
		p.note("port %s: the configured mtu is %d but the actual mtu is %d", want.Name, set, got)
		return
	}
	p.checkL2MTU(want.MTU, append([]string{want.Name}, p.members[want.Name]...)...)
	desc := fmt.Sprintf("port %s: mtu %d -> %d", want.Name, got, want.MTU)
	p.mtuW = append(p.mtuW, Change{
		Desc: desc, method: http.MethodPatch, path: table + p.id(row, desc),
		body: map[string]string{"mtu": strconv.Itoa(want.MTU)},
		refs: []string{want.Name},
	})
}

// vlans plans one write for each VLAN entry that must be new or get a tag.
func (p *planner) vlans() {
	names := map[int]string{}
	need := slices.Collect(maps.Keys(p.adds))
	for _, v := range p.cfg.VLANs {
		names[v.ID] = v.Name
		if v.ID != 1 && !p.live[v.ID] && p.adds[v.ID] == nil {
			need = append(need, v.ID)
		}
	}
	slices.Sort(need)
	var bridge string
	if len(p.s.bridges) > 0 {
		bridge = p.s.bridges[0]["name"]
	}
	var entries []int               // indexes of static entries that get tags, in order
	entryAdds := map[int][]string{} // index -> ports
	for _, id := range need {
		entry, static := -1, false
		for i, v := range p.s.bridgeVLANs {
			ids, _ := vlanIDs(v["vlan-ids"])
			if v["dynamic"] == "true" || !slices.Contains(ids, id) {
				continue
			}
			static = true
			if v["disabled"] != "true" {
				entry = i
				break
			}
		}
		switch {
		case entry >= 0:
			if entryAdds[entry] == nil {
				entries = append(entries, entry)
			}
			for _, port := range p.adds[id] {
				if !slices.Contains(entryAdds[entry], port) {
					entryAdds[entry] = append(entryAdds[entry], port)
				}
			}
		case static:
			p.refuse("vlan %d: its static entry is disabled", id)
		default:
			body := map[string]string{"bridge": bridge, "vlan-ids": strconv.Itoa(id)}
			desc := fmt.Sprintf("vlan %d: create", id)
			if ports := p.adds[id]; len(ports) > 0 {
				body["tagged"] = strings.Join(ports, ",")
				desc += " with tagged " + body["tagged"]
			}
			if names[id] != "" {
				body["comment"] = names[id]
			}
			p.vlanW = append(p.vlanW, Change{
				Desc: desc, method: http.MethodPut, path: "/interface/bridge/vlan", body: body,
				refs: p.adds[id], vlans: []int{id},
			})
		}
	}
	for _, i := range entries {
		p.patchEntry(p.s.bridgeVLANs[i], entryAdds[i])
	}
}

// patchEntry adds ports to the tagged list of a static entry. Each port must
// declare all IDs of the entry, because the tag applies to all of them.
func (p *planner) patchEntry(v rosRow, ports []string) {
	ids, _ := vlanIDs(v["vlan-ids"])
	for _, port := range ports {
		for _, id := range ids {
			if !slices.ContainsFunc(p.cfg.Ports, func(s PortSpec) bool { return s.Name == port && slices.Contains(s.Tagged, id) }) {
				p.refuse("vlan %s: port %s must not carry all IDs of this entry", v["vlan-ids"], port)
				return
			}
		}
	}
	all := append(splitList(v["tagged"]), ports...)
	desc := fmt.Sprintf("vlan %s: tagged %q -> %q", v["vlan-ids"], v["tagged"], strings.Join(all, ","))
	p.vlanW = append(p.vlanW, Change{
		Desc: desc, method: http.MethodPatch, path: "/interface/bridge/vlan/" + p.id(v, desc),
		body: map[string]string{"tagged": strings.Join(all, ",")},
		refs: all, vlans: ids,
	})
}

// keptObjects lists the live objects that Nix does not declare.
func (p *planner) keptObjects() {
	declaredVLAN := map[int]bool{}
	for _, v := range p.cfg.VLANs {
		declaredVLAN[v.ID] = true
	}
	for _, id := range slices.Sorted(maps.Keys(p.live)) {
		if !declaredVLAN[id] {
			p.keep("vlan %d: not declared", id)
		}
	}
	declaredPort := map[string]bool{}
	for _, s := range p.cfg.Ports {
		declaredPort[s.Name] = true
	}
	for _, b := range p.cfg.Bonds {
		declaredPort[b.Name] = true
		for _, m := range b.Members {
			declaredPort[m] = true
		}
	}
	for _, i := range p.s.ifaces {
		if isPort(i) && !declaredPort[i["name"]] {
			p.keep("port %s: not declared", i["name"])
		}
	}
	for _, b := range p.s.bonds {
		if !p.declaredBond(b["name"]) {
			p.keep("bond %s: not declared", b["name"])
		}
	}
}

// bridge orders the writes and checks the bridge that they need.
func (p *planner) bridge() {
	if len(p.bportW)+len(p.vlanW)+len(p.pvidW) > 0 && len(p.s.bridges) != 1 {
		p.refuse("bridge and VLAN changes need exactly one bridge; the switch has %d", len(p.s.bridges))
	}
	if len(p.s.bridges) == 1 && p.s.bridges[0]["vlan-filtering"] != "true" {
		p.note("bridge %s: vlan-filtering is off, so the VLAN settings have no effect", p.s.bridges[0]["name"])
	}
	p.Changes = slices.Concat(p.bondW, p.bportW, p.vlanW, p.pvidW, p.mtuW)
}

// guard refuses each write whose target is protected or names a protected
// interface. Protected: the management port, each bond that holds it, its
// members when it is a bond, and each VLAN entry that one of these carries.
func (p *planner) guard() {
	mgmt := p.cfg.ManagementPort
	protected := map[string]bool{mgmt: true}
	for bond, members := range p.members {
		if slices.Contains(members, mgmt) {
			protected[bond] = true
		}
	}
	for _, m := range p.members[mgmt] {
		protected[m] = true
	}
	isProtected := func(name string) bool { return protected[name] }
	ids := map[int]bool{}
	for _, bp := range p.s.bridgePorts {
		if protected[bp["interface"]] {
			id, _ := strconv.Atoi(bp["pvid"])
			ids[id] = true
		}
	}
	for _, v := range p.s.bridgeVLANs { // dynamic and disabled entries too
		for _, key := range []string{"tagged", "untagged", "current-tagged", "current-untagged"} {
			if slices.ContainsFunc(splitList(v[key]), isProtected) {
				entry, _ := vlanIDs(v["vlan-ids"])
				for _, id := range entry {
					ids[id] = true
				}
			}
		}
	}
	p.Changes = slices.DeleteFunc(p.Changes, func(c Change) bool {
		if !slices.ContainsFunc(c.refs, isProtected) && !slices.ContainsFunc(c.vlans, func(id int) bool { return ids[id] }) {
			return false
		}
		p.refuse("management port guard: %s", c.Desc)
		return true
	})
}
