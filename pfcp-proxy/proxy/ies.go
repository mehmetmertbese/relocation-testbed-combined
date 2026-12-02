package proxy

import (
	"encoding/binary"
	"fmt"
	"net"

	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"
)

// raw is a PFCP message kept as header fields plus its top-level IEs.
// The proxy rewrites only the few IEs it must (Node ID, F-SEID) and passes
// everything else through byte for byte, so IEs this code does not know
// about survive unchanged.
type raw struct {
	Type     uint8
	HasSEID  bool
	SEID     uint64
	Seq      uint32
	MP       bool
	Priority uint8
	IEs      []*ie.IE
}

func parseRaw(b []byte) (*raw, error) {
	buf := make([]byte, len(b))
	copy(buf, b)
	h, err := message.ParseHeader(buf)
	if err != nil {
		return nil, err
	}
	if h.Version() != 1 {
		return nil, fmt.Errorf("unsupported PFCP version %d", h.Version())
	}
	ies, err := ie.ParseMultiIEs(h.Payload)
	if err != nil {
		return nil, fmt.Errorf("parse IEs of message type %d: %w", h.Type, err)
	}
	return &raw{
		Type:     h.Type,
		HasSEID:  h.HasSEID(),
		SEID:     h.SEID,
		Seq:      h.SequenceNumber,
		MP:       h.HasMP(),
		Priority: h.MessagePriority,
		IEs:      ies,
	}, nil
}

func (r *raw) marshal() ([]byte, error) {
	payload, err := marshalIEs(r.IEs)
	if err != nil {
		return nil, err
	}
	var s, mp uint8
	if r.HasSEID {
		s = 1
	}
	if r.MP {
		mp = 1
	}
	h := message.NewHeader(1, 0, mp, s, r.Type, r.SEID, r.Seq, r.Priority, payload)
	return h.Marshal()
}

// clone returns a copy whose IE slice can be edited without touching r.
func (r *raw) clone() *raw {
	c := *r
	c.IEs = append([]*ie.IE(nil), r.IEs...)
	return &c
}

func marshalIEs(ies []*ie.IE) ([]byte, error) {
	var out []byte
	for _, i := range ies {
		b, err := i.Marshal()
		if err != nil {
			return nil, fmt.Errorf("marshal IE type %d: %w", i.Type, err)
		}
		out = append(out, b...)
	}
	return out, nil
}

func isResponse(t uint8) bool {
	switch t {
	case message.MsgTypeHeartbeatResponse, message.MsgTypePFDManagementResponse,
		message.MsgTypeAssociationSetupResponse, message.MsgTypeAssociationUpdateResponse,
		message.MsgTypeAssociationReleaseResponse, message.MsgTypeVersionNotSupportedResponse,
		message.MsgTypeNodeReportResponse, message.MsgTypeSessionSetDeletionResponse,
		message.MsgTypeSessionEstablishmentResponse, message.MsgTypeSessionModificationResponse,
		message.MsgTypeSessionDeletionResponse, message.MsgTypeSessionReportResponse:
		return true
	}
	return false
}

func isSessionMsg(t uint8) bool { return t >= 50 }

func findIE(ies []*ie.IE, t uint16) *ie.IE {
	for _, i := range ies {
		if i.Type == t {
			return i
		}
	}
	return nil
}

func findAll(ies []*ie.IE, t uint16) []*ie.IE {
	var out []*ie.IE
	for _, i := range ies {
		if i.Type == t {
			out = append(out, i)
		}
	}
	return out
}

// replaceIE replaces the first IE of type t, or appends n if there is none.
func replaceIE(ies []*ie.IE, t uint16, n *ie.IE) []*ie.IE {
	out := append([]*ie.IE(nil), ies...)
	for k, i := range out {
		if i.Type == t {
			out[k] = n
			return out
		}
	}
	return append(out, n)
}

func withoutTypes(ies []*ie.IE, types ...uint16) []*ie.IE {
	var out []*ie.IE
next:
	for _, i := range ies {
		for _, t := range types {
			if i.Type == t {
				continue next
			}
		}
		out = append(out, i)
	}
	return out
}

func children(i *ie.IE) []*ie.IE {
	if i == nil {
		return nil
	}
	c, err := i.ValueAsGrouped()
	if err != nil {
		return nil
	}
	return c
}

// grouped rebuilds a grouped IE from its children, with a correct Length.
func grouped(t uint16, kids []*ie.IE) *ie.IE {
	return ie.NewGroupedIE(t, kids...)
}

// deepCopy copies an IE so the journal never aliases a receive buffer.
func deepCopy(i *ie.IE) *ie.IE {
	b, err := i.Marshal()
	if err != nil {
		return i
	}
	c, err := ie.Parse(b)
	if err != nil {
		return i
	}
	return c
}

func causeOf(ies []*ie.IE) (uint8, bool) {
	c := findIE(ies, ie.Cause)
	if c == nil {
		return 0, false
	}
	v, err := c.Cause()
	if err != nil {
		return 0, false
	}
	return v, true
}

func fseidOf(ies []*ie.IE) (seid uint64, ip net.IP, ok bool) {
	f := findIE(ies, ie.FSEID)
	if f == nil {
		return 0, nil, false
	}
	v, err := f.FSEID()
	if err != nil {
		return 0, nil, false
	}
	if v.IPv4Address != nil {
		return v.SEID, v.IPv4Address, true
	}
	return v.SEID, v.IPv6Address, true
}

func newFSEID(seid uint64, ip net.IP) *ie.IE {
	if ip4 := ip.To4(); ip4 != nil {
		return ie.NewFSEID(seid, ip4, nil)
	}
	return ie.NewFSEID(seid, nil, ip)
}

func newNodeID(ip net.IP) *ie.IE {
	if ip4 := ip.To4(); ip4 != nil {
		return ie.NewNodeID(ip4.String(), "", "")
	}
	return ie.NewNodeID("", ip.String(), "")
}

// idOf returns the rule ID carried by a Create/Update/Remove rule IE.
func idOf(kids []*ie.IE, idType uint16) (uint32, bool) {
	i := findIE(kids, idType)
	if i == nil {
		return 0, false
	}
	switch len(i.Payload) {
	case 1:
		return uint32(i.Payload[0]), true
	case 2:
		return uint32(binary.BigEndian.Uint16(i.Payload)), true
	case 4:
		return binary.BigEndian.Uint32(i.Payload), true
	}
	return 0, false
}
