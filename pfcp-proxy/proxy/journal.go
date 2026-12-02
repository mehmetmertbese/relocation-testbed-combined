package proxy

import (
	"net"

	"github.com/wmnsk/go-pfcp/ie"
)

// Journal holds the rule set currently in force for one PFCP session, as the
// SMF has built it up through Establishment and Modification requests.
// Values the UPF chose (F-TEIDs and UE IPs requested with CHOOSE) are learned
// from Created PDR IEs in the responses, so the journal can be replayed onto
// another UPF with those values made explicit.
type Journal struct {
	PDRs map[uint32]*ie.IE // Create PDR, as currently in effect
	FARs map[uint32]*ie.IE // Create FAR
	URRs map[uint32]*ie.IE // Create URR
	QERs map[uint32]*ie.IE // Create QER
	BAR  *ie.IE            // Create BAR

	// Session-level IEs from the Establishment Request other than Node ID,
	// CP F-SEID and the Create* rules (PDN Type, APN/DNN, S-NSSAI, ...).
	Other []*ie.IE

	// Values the UPF allocated, keyed by PDR ID.
	LearnedFTEID map[uint32]*ie.IE
	LearnedUEIP  map[uint32]*ie.IE

	// Rule types seen that the journal does not track (logged once each).
	Unsupported map[uint16]bool
}

func newJournal() *Journal {
	return &Journal{
		PDRs:         map[uint32]*ie.IE{},
		FARs:         map[uint32]*ie.IE{},
		URRs:         map[uint32]*ie.IE{},
		QERs:         map[uint32]*ie.IE{},
		LearnedFTEID: map[uint32]*ie.IE{},
		LearnedUEIP:  map[uint32]*ie.IE{},
		Unsupported:  map[uint16]bool{},
	}
}

func (j *Journal) put(m map[uint32]*ie.IE, rule *ie.IE, idType uint16) {
	if id, ok := idOf(children(rule), idType); ok {
		m[id] = deepCopy(rule)
	}
}

// ApplyEstablishment records the rules of an accepted Establishment Request.
func (j *Journal) ApplyEstablishment(ies []*ie.IE) {
	for _, i := range ies {
		switch i.Type {
		case ie.NodeID, ie.FSEID:
		case ie.CreatePDR:
			j.put(j.PDRs, i, ie.PDRID)
		case ie.CreateFAR:
			j.put(j.FARs, i, ie.FARID)
		case ie.CreateURR:
			j.put(j.URRs, i, ie.URRID)
		case ie.CreateQER:
			j.put(j.QERs, i, ie.QERID)
		case ie.CreateBAR:
			j.BAR = deepCopy(i)
		case ie.CreateTrafficEndpoint, ie.CreateMAR, ie.CreateSRR, ie.CreateBridgeInfoForTSC:
			j.Unsupported[i.Type] = true
		default:
			j.Other = append(j.Other, deepCopy(i))
		}
	}
}

// ApplyModification records the changes of an accepted Modification Request.
func (j *Journal) ApplyModification(ies []*ie.IE) {
	for _, i := range ies {
		kids := children(i)
		switch i.Type {
		case ie.CreatePDR:
			j.put(j.PDRs, i, ie.PDRID)
		case ie.CreateFAR:
			j.put(j.FARs, i, ie.FARID)
		case ie.CreateURR:
			j.put(j.URRs, i, ie.URRID)
		case ie.CreateQER:
			j.put(j.QERs, i, ie.QERID)
		case ie.CreateBAR:
			j.BAR = deepCopy(i)

		case ie.UpdatePDR:
			j.update(j.PDRs, ie.CreatePDR, ie.PDRID, kids, mergePDR)
		case ie.UpdateFAR:
			j.update(j.FARs, ie.CreateFAR, ie.FARID, kids, mergeFAR)
		case ie.UpdateURR:
			j.update(j.URRs, ie.CreateURR, ie.URRID, kids, mergeFlat)
		case ie.UpdateQER:
			j.update(j.QERs, ie.CreateQER, ie.QERID, kids, mergeFlat)

		case ie.RemovePDR:
			if id, ok := idOf(kids, ie.PDRID); ok {
				delete(j.PDRs, id)
				delete(j.LearnedFTEID, id)
				delete(j.LearnedUEIP, id)
			}
		case ie.RemoveFAR:
			if id, ok := idOf(kids, ie.FARID); ok {
				delete(j.FARs, id)
			}
		case ie.RemoveURR:
			if id, ok := idOf(kids, ie.URRID); ok {
				delete(j.URRs, id)
			}
		case ie.RemoveQER:
			if id, ok := idOf(kids, ie.QERID); ok {
				delete(j.QERs, id)
			}
		case ie.RemoveBAR:
			j.BAR = nil

		case ie.FSEID, ie.NodeID, ie.QueryURR, ie.PFCPSMReqFlags, ie.QueryURRReference:
			// Not rule state.
		default:
			if i.IsGrouped() {
				j.Unsupported[i.Type] = true
			}
		}
	}
}

func (j *Journal) update(m map[uint32]*ie.IE, createType, idType uint16, upd []*ie.IE,
	merge func(old, upd []*ie.IE) []*ie.IE) {
	id, ok := idOf(upd, idType)
	if !ok {
		return
	}
	old, ok := m[id]
	if !ok {
		return // update of an unknown rule; the UPF will have rejected it
	}
	m[id] = grouped(createType, merge(children(old), upd))
}

// mergeFlat replaces each child of the stored rule by the updated child of the
// same type. Types that may repeat (URR ID, QER ID, ...) are replaced as a set.
func mergeFlat(old, upd []*ie.IE) []*ie.IE {
	out := old
	seen := map[uint16]bool{}
	for _, u := range upd {
		if seen[u.Type] {
			continue
		}
		seen[u.Type] = true
		all := findAll(upd, u.Type)
		out = withoutTypes(out, u.Type)
		for _, a := range all {
			out = append(out, deepCopy(a))
		}
	}
	return out
}

func mergePDR(old, upd []*ie.IE) []*ie.IE {
	return mergeFlat(old, upd)
}

// mergeFAR maps the Update* children of an Update FAR onto the Create FAR
// children they modify.
func mergeFAR(old, upd []*ie.IE) []*ie.IE {
	var flat []*ie.IE
	out := old
	for _, u := range upd {
		switch u.Type {
		case ie.UpdateForwardingParameters:
			out = mergeNested(out, ie.ForwardingParameters, withoutTypes(children(u), ie.PFCPSMReqFlags))
		case ie.UpdateDuplicatingParameters:
			out = mergeNested(out, ie.DuplicatingParameters, children(u))
		case ie.UpdateBARWithinSessionReportResponse:
			// not FAR state
		default:
			flat = append(flat, u)
		}
	}
	return mergeFlat(out, flat)
}

func mergeNested(rule []*ie.IE, t uint16, upd []*ie.IE) []*ie.IE {
	cur := findIE(rule, t)
	merged := mergeFlat(children(cur), upd)
	return replaceIE(rule, t, grouped(t, merged))
}

// Learn records values the UPF allocated, from the Created PDR IEs of an
// Establishment or Modification Response.
func (j *Journal) Learn(resp []*ie.IE) {
	for _, c := range findAll(resp, ie.CreatedPDR) {
		kids := children(c)
		id, ok := idOf(kids, ie.PDRID)
		if !ok {
			continue
		}
		if f := findIE(kids, ie.FTEID); f != nil {
			j.LearnedFTEID[id] = deepCopy(f)
		}
		if u := findIE(kids, ie.UEIPAddress); u != nil {
			j.LearnedUEIP[id] = deepCopy(u)
		}
	}
}

// ReplayEstablishment builds the IEs of an Establishment Request that
// recreates this session on another UPF: CHOOSE requests are replaced by the
// values the original UPF allocated, so TEIDs and UE IPs stay the same.
func (j *Journal) ReplayEstablishment(nodeID, cpFSEID *ie.IE) ([]*ie.IE, []uint32) {
	ies := []*ie.IE{nodeID, cpFSEID}
	var unresolved []uint32
	for _, id := range sortedKeys(j.PDRs) {
		pdr, ok := j.explicitPDR(id)
		if !ok {
			unresolved = append(unresolved, id)
		}
		ies = append(ies, pdr)
	}
	for _, m := range []map[uint32]*ie.IE{j.FARs, j.URRs, j.QERs} {
		for _, id := range sortedKeys(m) {
			ies = append(ies, deepCopy(m[id]))
		}
	}
	if j.BAR != nil {
		ies = append(ies, deepCopy(j.BAR))
	}
	for _, o := range j.Other {
		ies = append(ies, deepCopy(o))
	}
	return ies, unresolved
}

// explicitPDR returns PDR id with CH (F-TEID) and CHV4/CHV6 (UE IP) replaced by
// the learned values. ok is false when a CHOOSE could not be resolved.
func (j *Journal) explicitPDR(id uint32) (*ie.IE, bool) {
	kids := children(j.PDRs[id])
	pdi := findIE(kids, ie.PDI)
	if pdi == nil {
		return deepCopy(j.PDRs[id]), true
	}
	ok := true
	pkids := children(pdi)
	if f := findIE(pkids, ie.FTEID); f != nil {
		if v, err := f.FTEID(); err == nil && v.HasCh() {
			if l, have := j.LearnedFTEID[id]; have {
				pkids = replaceIE(pkids, ie.FTEID, explicitFTEID(l))
			} else {
				ok = false
			}
		}
	}
	if u := findIE(pkids, ie.UEIPAddress); u != nil && ueipChooses(u) {
		if l, have := j.LearnedUEIP[id]; have {
			pkids = replaceIE(pkids, ie.UEIPAddress, explicitUEIP(u, l))
		} else {
			ok = false
		}
	}
	kids = replaceIE(kids, ie.PDI, grouped(ie.PDI, pkids))
	return grouped(ie.CreatePDR, kids), ok
}

// explicitFTEID strips CH/CHID from a learned F-TEID.
func explicitFTEID(learned *ie.IE) *ie.IE {
	v, err := learned.FTEID()
	if err != nil {
		return deepCopy(learned)
	}
	flags := v.Flags &^ (0x04 | 0x08)
	return ie.NewFTEID(flags, v.TEID, v.IPv4Address, v.IPv6Address, 0)
}

// UE IP Address flags (TS 29.244 8.2.62): bit 1 V6, bit 2 V4, bit 3 S/D,
// bit 5 CHV4, bit 6 CHV6.
const (
	ueipV6   = 0x01
	ueipV4   = 0x02
	ueipSD   = 0x04
	ueipCHV4 = 0x10
	ueipCHV6 = 0x20
)

func ueipChooses(u *ie.IE) bool {
	return len(u.Payload) > 0 && u.Payload[0]&(ueipCHV4|ueipCHV6) != 0
}

// explicitUEIP keeps the S/D bit of the original request and takes the
// address the UPF returned.
func explicitUEIP(orig, learned *ie.IE) *ie.IE {
	l, err := learned.UEIPAddress()
	if err != nil {
		return deepCopy(learned)
	}
	var flags uint8
	if len(orig.Payload) > 0 {
		flags = orig.Payload[0] & ueipSD
	}
	v4, v6 := "", ""
	if l.IPv4Address != nil {
		flags |= ueipV4
		v4 = l.IPv4Address.String()
	}
	if l.IPv6Address != nil {
		flags |= ueipV6
		v6 = l.IPv6Address.String()
	}
	return ie.NewUEIPAddress(flags, v4, v6, 0, 0)
}

// ---- summary for /v1/sessions and comparisons ----

type PDRSummary struct {
	ID         uint32   `json:"id"`
	Precedence uint32   `json:"precedence,omitempty"`
	Source     string   `json:"source,omitempty"`
	TEID       uint32   `json:"teid,omitempty"`
	TEIDAddr   string   `json:"teid_addr,omitempty"`
	Choose     bool     `json:"choose,omitempty"`
	UEIP       string   `json:"ue_ip,omitempty"`
	FARID      uint32   `json:"far_id,omitempty"`
	QERIDs     []uint32 `json:"qer_ids,omitempty"`
	URRIDs     []uint32 `json:"urr_ids,omitempty"`
}

type FARSummary struct {
	ID          uint32 `json:"id"`
	ApplyAction string `json:"apply_action"`
	Destination string `json:"destination,omitempty"`
	OHCTEID     uint32 `json:"ohc_teid,omitempty"`
	OHCAddr     string `json:"ohc_addr,omitempty"`
}

type JournalSummary struct {
	PDRs        []PDRSummary `json:"pdrs"`
	FARs        []FARSummary `json:"fars"`
	QERIDs      []uint32     `json:"qers"`
	URRIDs      []uint32     `json:"urrs"`
	Unsupported []uint16     `json:"unsupported_ie_types,omitempty"`
}

func (j *Journal) Summary() JournalSummary {
	s := JournalSummary{QERIDs: sortedKeys(j.QERs), URRIDs: sortedKeys(j.URRs)}
	for _, id := range sortedKeys(j.PDRs) {
		p := PDRSummary{ID: id}
		kids := children(j.PDRs[id])
		if v, ok := idOf(kids, ie.Precedence); ok {
			p.Precedence = v
		}
		if v, ok := idOf(kids, ie.FARID); ok {
			p.FARID = v
		}
		for _, q := range findAll(kids, ie.QERID) {
			if v, ok := idOf([]*ie.IE{q}, ie.QERID); ok {
				p.QERIDs = append(p.QERIDs, v)
			}
		}
		for _, u := range findAll(kids, ie.URRID) {
			if v, ok := idOf([]*ie.IE{u}, ie.URRID); ok {
				p.URRIDs = append(p.URRIDs, v)
			}
		}
		pkids := children(findIE(kids, ie.PDI))
		if si := findIE(pkids, ie.SourceInterface); si != nil && len(si.Payload) > 0 {
			p.Source = ifaceName(si.Payload[0] & 0x0f)
		}
		fteid := findIE(pkids, ie.FTEID)
		if fteid != nil {
			if v, err := fteid.FTEID(); err == nil && v.HasCh() {
				p.Choose = true
				fteid = j.LearnedFTEID[id]
			}
		}
		if fteid != nil {
			if v, err := fteid.FTEID(); err == nil {
				p.TEID = v.TEID
				p.TEIDAddr = ipString(v.IPv4Address, v.IPv6Address)
			}
		}
		ueip := findIE(pkids, ie.UEIPAddress)
		if ueip != nil && ueipChooses(ueip) {
			ueip = j.LearnedUEIP[id]
		}
		if ueip != nil {
			if v, err := ueip.UEIPAddress(); err == nil {
				p.UEIP = ipString(v.IPv4Address, v.IPv6Address)
			}
		}
		s.PDRs = append(s.PDRs, p)
	}
	for _, id := range sortedKeys(j.FARs) {
		f := FARSummary{ID: id}
		kids := children(j.FARs[id])
		if a := findIE(kids, ie.ApplyAction); a != nil && len(a.Payload) > 0 {
			f.ApplyAction = applyActionName(a.Payload[0])
		}
		fp := children(findIE(kids, ie.ForwardingParameters))
		if d := findIE(fp, ie.DestinationInterface); d != nil && len(d.Payload) > 0 {
			f.Destination = ifaceName(d.Payload[0] & 0x0f)
		}
		if o := findIE(fp, ie.OuterHeaderCreation); o != nil {
			if v, err := o.OuterHeaderCreation(); err == nil {
				f.OHCTEID = v.TEID
				f.OHCAddr = ipString(v.IPv4Address, v.IPv6Address)
			}
		}
		s.FARs = append(s.FARs, f)
	}
	for t := range j.Unsupported {
		s.Unsupported = append(s.Unsupported, t)
	}
	return s
}

func ipString(v4, v6 net.IP) string {
	if v4 != nil {
		return v4.String()
	}
	if v6 != nil {
		return v6.String()
	}
	return ""
}

func ifaceName(v uint8) string {
	switch v {
	case 0:
		return "access"
	case 1:
		return "core"
	case 2:
		return "sgi-lan/n6-lan"
	case 3:
		return "cp-function"
	case 4:
		return "5g-vn-internal"
	}
	return "unknown"
}

func applyActionName(b uint8) string {
	s := ""
	for _, f := range []struct {
		bit  uint8
		name string
	}{{0x01, "DROP"}, {0x02, "FORW"}, {0x04, "BUFF"}, {0x08, "NOCP"}, {0x10, "DUPL"}} {
		if b&f.bit != 0 {
			if s != "" {
				s += "|"
			}
			s += f.name
		}
	}
	return s
}
