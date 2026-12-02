// Package proxy implements a PFCP (N4) proxy that presents one logical UPF to
// the SMF and forwards sessions to one or more real UPFs behind it.
//
// Milestone 1 (this file set): pass-through with SEID translation, Node ID and
// F-SEID rewriting, per-session journaling of the rule set, locally answered
// associations and heartbeats, and fan-out of session requests to every leg
// of a session (used later for dual-write during migration).
package proxy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"sort"
	"sync"
	"time"

	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"
)

type UPFConfig struct {
	Name string
	Addr *net.UDPAddr
}

type Config struct {
	Listen            *net.UDPAddr  // N4 socket for both sides, normally :8805
	NodeIP            net.IP        // proxy Node ID and F-SEID address
	UPFs              []UPFConfig   // real UPFs behind the proxy
	Active            string        // UPF that holds new sessions
	HeartbeatInterval time.Duration // toward UPFs; below pfcpiface read_timeout (15 s)
	T1                time.Duration // retransmission timer
	N1                int           // retransmissions before giving up
	Logger            *log.Logger
}

func (c *Config) defaults() {
	if c.HeartbeatInterval == 0 {
		c.HeartbeatInterval = 5 * time.Second
	}
	if c.T1 == 0 {
		c.T1 = 3 * time.Second
	}
	if c.N1 == 0 {
		c.N1 = 3
	}
	if c.Logger == nil {
		c.Logger = log.Default()
	}
	if c.Active == "" && len(c.UPFs) > 0 {
		c.Active = c.UPFs[0].Name
	}
}

type upfPeer struct {
	name       string
	addr       *net.UDPAddr
	associated bool
	assocBusy  bool
	hbBusy     bool
	missedHB   int
	remoteRTS  []byte    // last Recovery Time Stamp seen, to detect restarts
	assocIEs   []*ie.IE  // extra IEs of its Association Setup (UP Function Features, ...)
	since      time.Time // association time
}

type LegState string

const (
	LegActive    LegState = "active"     // receives requests; its reports go to the SMF
	LegDualWrite LegState = "dual-write" // receives requests; its reports are absorbed
	LegFailed    LegState = "failed"     // diverged from the journal; excluded
)

type leg struct {
	upf     *upfPeer
	upfSEID uint64
	state   LegState
}

type session struct {
	proxySEID uint64 // UP SEID the SMF knows; also the proxy's CP SEID toward UPFs
	smfSEID   uint64
	smfAddr   *net.UDPAddr
	legs      map[string]*leg
	journal   *Journal
	created   time.Time
	replaying bool              // being copied to a migration target
	queue     []queuedReq       // SMF requests waiting for that copy
	carry     map[uint32]*usage // usage from an old copy, per URR ID
}

type outTx struct {
	dst       *net.UDPAddr
	b         []byte
	tries     int
	next      time.Time
	onResp    func(*raw)
	onTimeout func()
}

type inKey struct {
	addr string
	seq  uint32
}

type inState struct {
	done bool
	resp []byte
	at   time.Time
}

type Proxy struct {
	cfg  Config
	log  *log.Logger
	conn *net.UDPConn

	mu        sync.Mutex
	seq       uint32
	nextSEID  uint64
	rts       time.Time
	nodeIE    *ie.IE
	smfAddr   *net.UDPAddr
	smfAssoc  bool
	upfs      map[string]*upfPeer
	upfByAddr map[string]*upfPeer
	active    string
	sessions  map[uint64]*session
	out       map[uint32]*outTx
	in        map[inKey]*inState
	pfdIEs    []*ie.IE
	mig       *migration
}

func New(cfg Config) (*Proxy, error) {
	cfg.defaults()
	if cfg.NodeIP == nil {
		return nil, errors.New("NodeIP is required")
	}
	if len(cfg.UPFs) == 0 {
		return nil, errors.New("at least one UPF is required")
	}
	now := time.Now()
	p := &Proxy{
		cfg:       cfg,
		log:       cfg.Logger,
		rts:       now,
		nodeIE:    newNodeID(cfg.NodeIP),
		nextSEID:  uint64(now.Unix()&0xffffffff) << 24,
		upfs:      map[string]*upfPeer{},
		upfByAddr: map[string]*upfPeer{},
		active:    cfg.Active,
		sessions:  map[uint64]*session{},
		out:       map[uint32]*outTx{},
		in:        map[inKey]*inState{},
	}
	for _, u := range cfg.UPFs {
		peer := &upfPeer{name: u.Name, addr: u.Addr}
		p.upfs[u.Name] = peer
		p.upfByAddr[u.Addr.String()] = peer
	}
	if _, ok := p.upfs[p.active]; !ok {
		return nil, fmt.Errorf("active UPF %q is not configured", p.active)
	}
	return p, nil
}

// Run serves N4 until ctx is cancelled.
func (p *Proxy) Run(ctx context.Context) error {
	conn, err := net.ListenUDP("udp", p.cfg.Listen)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.conn = conn
	p.mu.Unlock()
	p.log.Printf("N4 on %s, node %s, UPFs %v, active %s", conn.LocalAddr(), p.cfg.NodeIP, p.upfNames(), p.active)

	go func() {
		<-ctx.Done()
		conn.Close()
	}()
	go p.timers(ctx)

	buf := make([]byte, 65535)
	for {
		n, src, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		p.handlePacket(src, buf[:n])
	}
}

// LocalAddr returns the bound N4 address (useful when Listen used port 0).
func (p *Proxy) LocalAddr() *net.UDPAddr {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn == nil {
		return nil
	}
	return p.conn.LocalAddr().(*net.UDPAddr)
}

func (p *Proxy) upfNames() []string {
	var n []string
	for k := range p.upfs {
		n = append(n, k)
	}
	sort.Strings(n)
	return n
}

// ---------------------------------------------------------------- transport

func (p *Proxy) nextSeq() uint32 {
	p.seq = (p.seq + 1) & 0xffffff
	if p.seq == 0 {
		p.seq = 1
	}
	return p.seq
}

func (p *Proxy) send(dst *net.UDPAddr, b []byte) {
	if _, err := p.conn.WriteToUDP(b, dst); err != nil {
		p.log.Printf("send to %s: %v", dst, err)
	}
}

// request sends r (with a fresh sequence number) and calls onResp with the
// matching response, or onTimeout after N1 retransmissions.
func (p *Proxy) request(dst *net.UDPAddr, r *raw, onResp func(*raw), onTimeout func()) {
	r.Seq = p.nextSeq()
	b, err := r.marshal()
	if err != nil {
		p.log.Printf("marshal request type %d: %v", r.Type, err)
		if onTimeout != nil {
			onTimeout()
		}
		return
	}
	p.out[r.Seq] = &outTx{dst: dst, b: b, next: time.Now().Add(p.cfg.T1), onResp: onResp, onTimeout: onTimeout}
	p.send(dst, b)
}

// reply answers the request identified by key and caches the answer, so a
// retransmitted request gets the same response without being processed twice.
func (p *Proxy) reply(dst *net.UDPAddr, key inKey, r *raw) {
	b, err := r.marshal()
	if err != nil {
		p.log.Printf("marshal response type %d: %v", r.Type, err)
		return
	}
	st := p.in[key]
	if st == nil {
		st = &inState{}
		p.in[key] = st
	}
	st.done, st.resp, st.at = true, b, time.Now()
	p.send(dst, b)
}

func (p *Proxy) handlePacket(src *net.UDPAddr, b []byte) {
	r, err := parseRaw(b)
	if err != nil {
		p.log.Printf("drop packet from %s: %v", src, err)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	if isResponse(r.Type) {
		tx := p.out[r.Seq]
		if tx == nil || tx.dst.String() != src.String() {
			return // late or duplicate response
		}
		delete(p.out, r.Seq)
		if tx.onResp != nil {
			tx.onResp(r)
		}
		return
	}

	key := inKey{src.String(), r.Seq}
	if st, ok := p.in[key]; ok {
		if st.done {
			p.send(src, st.resp) // retransmitted request: repeat our answer
		}
		return // still in progress
	}
	p.in[key] = &inState{at: time.Now()}

	if peer := p.upfByAddr[src.String()]; peer != nil {
		p.fromUPF(peer, src, key, r)
	} else {
		p.fromSMF(src, key, r)
	}
}

func (p *Proxy) timers(ctx context.Context) {
	retx := time.NewTicker(200 * time.Millisecond)
	hb := time.NewTicker(p.cfg.HeartbeatInterval)
	defer retx.Stop()
	defer hb.Stop()
	p.mu.Lock()
	p.associateUPFs()
	p.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-retx.C:
			p.mu.Lock()
			p.retransmit(now)
			p.mu.Unlock()
		case <-hb.C:
			p.mu.Lock()
			p.associateUPFs()
			p.heartbeatUPFs()
			p.expireIn()
			p.mu.Unlock()
		}
	}
}

func (p *Proxy) retransmit(now time.Time) {
	for seq, tx := range p.out {
		if now.Before(tx.next) {
			continue
		}
		if tx.tries >= p.cfg.N1 {
			delete(p.out, seq)
			if tx.onTimeout != nil {
				tx.onTimeout()
			}
			continue
		}
		tx.tries++
		tx.next = now.Add(p.cfg.T1)
		p.send(tx.dst, tx.b)
	}
}

func (p *Proxy) expireIn() {
	cut := time.Now().Add(-time.Duration(p.cfg.N1+2) * p.cfg.T1 * 2)
	for k, st := range p.in {
		if st.done && st.at.Before(cut) {
			delete(p.in, k)
		}
	}
}

// ---------------------------------------------------------------- UPF side

func (p *Proxy) associateUPFs() {
	for _, u := range p.upfs {
		if u.associated || u.assocBusy {
			continue
		}
		u := u
		u.assocBusy = true
		req := &raw{Type: message.MsgTypeAssociationSetupRequest,
			IEs: []*ie.IE{p.nodeIE, ie.NewRecoveryTimeStamp(p.rts)}}
		p.request(u.addr, req, func(resp *raw) {
			u.assocBusy = false
			if c, _ := causeOf(resp.IEs); c != ie.CauseRequestAccepted {
				p.log.Printf("UPF %s rejected association (cause %d)", u.name, c)
				return
			}
			p.upfAssociated(u, resp.IEs)
		}, func() { u.assocBusy = false })
	}
}

func (p *Proxy) upfAssociated(u *upfPeer, ies []*ie.IE) {
	u.associated, u.missedHB, u.since = true, 0, time.Now()
	u.assocIEs = nil
	for _, i := range withoutTypes(ies, ie.NodeID, ie.Cause, ie.RecoveryTimeStamp) {
		u.assocIEs = append(u.assocIEs, deepCopy(i))
	}
	if ts := findIE(ies, ie.RecoveryTimeStamp); ts != nil {
		u.remoteRTS = append([]byte(nil), ts.Payload...)
	}
	p.log.Printf("UPF %s associated (%s)", u.name, u.addr)
}

func (p *Proxy) upfLost(u *upfPeer, why string) {
	if !u.associated {
		return
	}
	u.associated = false
	p.log.Printf("UPF %s lost: %s", u.name, why)
	p.failover(u)
}

func (p *Proxy) heartbeatUPFs() {
	for _, u := range p.upfs {
		if !u.associated || u.hbBusy {
			continue
		}
		u := u
		u.hbBusy = true
		req := &raw{Type: message.MsgTypeHeartbeatRequest, IEs: []*ie.IE{ie.NewRecoveryTimeStamp(p.rts)}}
		p.request(u.addr, req, func(resp *raw) {
			u.hbBusy, u.missedHB = false, 0
			if ts := findIE(resp.IEs, ie.RecoveryTimeStamp); ts != nil && u.remoteRTS != nil &&
				string(ts.Payload) != string(u.remoteRTS) {
				p.upfLost(u, "restarted (Recovery Time Stamp changed)")
			}
		}, func() {
			u.hbBusy = false
			u.missedHB++
			p.upfLost(u, "heartbeat timeout")
		})
	}
}

func (p *Proxy) fromUPF(u *upfPeer, src *net.UDPAddr, key inKey, r *raw) {
	switch r.Type {
	case message.MsgTypeHeartbeatRequest:
		if ts := findIE(r.IEs, ie.RecoveryTimeStamp); ts != nil && u.remoteRTS != nil &&
			string(ts.Payload) != string(u.remoteRTS) && u.associated {
			p.upfLost(u, "restarted (Recovery Time Stamp changed)")
		}
		p.reply(src, key, &raw{Type: message.MsgTypeHeartbeatResponse, Seq: r.Seq,
			IEs: []*ie.IE{ie.NewRecoveryTimeStamp(p.rts)}})

	case message.MsgTypeAssociationSetupRequest:
		p.upfAssociated(u, r.IEs)
		p.reply(src, key, &raw{Type: message.MsgTypeAssociationSetupResponse, Seq: r.Seq,
			IEs: []*ie.IE{p.nodeIE, ie.NewCause(ie.CauseRequestAccepted), ie.NewRecoveryTimeStamp(p.rts)}})

	case message.MsgTypeAssociationReleaseRequest:
		p.reply(src, key, &raw{Type: message.MsgTypeAssociationReleaseResponse, Seq: r.Seq,
			IEs: []*ie.IE{p.nodeIE, ie.NewCause(ie.CauseRequestAccepted)}})
		p.upfLost(u, "released the association")

	case message.MsgTypeNodeReportRequest:
		p.log.Printf("node report from UPF %s (absorbed)", u.name)
		p.reply(src, key, &raw{Type: message.MsgTypeNodeReportResponse, Seq: r.Seq,
			IEs: []*ie.IE{p.nodeIE, ie.NewCause(ie.CauseRequestAccepted)}})

	case message.MsgTypeSessionReportRequest:
		p.sessionReport(u, src, key, r)

	default:
		p.log.Printf("unsupported message type %d from UPF %s", r.Type, u.name)
		delete(p.in, key)
	}
}

func (p *Proxy) sessionReport(u *upfPeer, src *net.UDPAddr, key inKey, r *raw) {
	s := p.sessions[r.SEID]
	var l *leg
	if s != nil {
		l = s.legs[u.name]
	}
	if l == nil {
		p.reply(src, key, &raw{Type: message.MsgTypeSessionReportResponse, HasSEID: true, Seq: r.Seq,
			IEs: []*ie.IE{ie.NewCause(ie.CauseSessionContextNotFound)}})
		return
	}
	if l.state != LegActive {
		// Reports from a non-active leg are absorbed: the SMF must only see the
		// UPF that is actually carrying the traffic. Usage measured by an old
		// copy after the cutover is carried over to the new one.
		if l.state == LegDraining {
			s.carryFrom(r.IEs, ie.UsageReportWithinSessionReportRequest)
		}
		p.reply(src, key, &raw{Type: message.MsgTypeSessionReportResponse, HasSEID: true,
			SEID: l.upfSEID, Seq: r.Seq, IEs: []*ie.IE{ie.NewCause(ie.CauseRequestAccepted)}})
		return
	}
	fwd := r.clone()
	fwd.SEID = s.smfSEID
	fwd.IEs = s.applyCarry(fwd.IEs, ie.UsageReportWithinSessionReportRequest, false)
	p.request(s.smfAddr, fwd, func(resp *raw) {
		out := resp.clone()
		out.SEID, out.Seq = l.upfSEID, r.Seq
		if seid, ip, ok := fseidOf(resp.IEs); ok { // SMF changed its F-SEID
			s.smfSEID = seid
			s.smfAddr = &net.UDPAddr{IP: ip, Port: s.smfAddr.Port}
			out.IEs = replaceIE(out.IEs, ie.FSEID, newFSEID(s.proxySEID, p.cfg.NodeIP))
		}
		p.reply(src, key, out)
	}, func() {
		p.log.Printf("session %#x: report to SMF timed out", s.proxySEID)
		delete(p.in, key)
	})
}

// ---------------------------------------------------------------- SMF side

func (p *Proxy) fromSMF(src *net.UDPAddr, key inKey, r *raw) {
	switch r.Type {
	case message.MsgTypeHeartbeatRequest:
		p.reply(src, key, &raw{Type: message.MsgTypeHeartbeatResponse, Seq: r.Seq,
			IEs: []*ie.IE{ie.NewRecoveryTimeStamp(p.rts)}})

	case message.MsgTypeAssociationSetupRequest:
		act := p.upfs[p.active]
		cause := uint8(ie.CauseRequestAccepted)
		if !act.associated {
			cause = ie.CauseRequestRejected // like pfcpiface without its datapath
		}
		ies := []*ie.IE{p.nodeIE, ie.NewCause(cause), ie.NewRecoveryTimeStamp(p.rts)}
		if cause == ie.CauseRequestAccepted {
			p.smfAddr, p.smfAssoc = src, true
			// Pass the active UPF's other capabilities.
			for _, i := range withoutTypes(act.assocIEs, ie.UPFunctionFeatures) {
				ies = append(ies, deepCopy(i))
			}
			// Only what every UPF behind the proxy supports.
			if f := p.commonFeatures(); f != nil {
				ies = append(ies, f)
			}
			p.log.Printf("SMF %s associated", src)
		}
		p.reply(src, key, &raw{Type: message.MsgTypeAssociationSetupResponse, Seq: r.Seq, IEs: ies})

	case message.MsgTypeAssociationUpdateRequest:
		p.reply(src, key, &raw{Type: message.MsgTypeAssociationUpdateResponse, Seq: r.Seq,
			IEs: []*ie.IE{p.nodeIE, ie.NewCause(ie.CauseRequestAccepted)}})

	case message.MsgTypeAssociationReleaseRequest:
		p.reply(src, key, &raw{Type: message.MsgTypeAssociationReleaseResponse, Seq: r.Seq,
			IEs: []*ie.IE{p.nodeIE, ie.NewCause(ie.CauseRequestAccepted)}})
		p.smfAssoc = false
		p.releaseAll("SMF released the association")

	case message.MsgTypePFDManagementRequest:
		p.pfdIEs = nil
		for _, i := range r.IEs {
			p.pfdIEs = append(p.pfdIEs, deepCopy(i))
		}
		for _, u := range p.upfs {
			if u.associated {
				p.request(u.addr, &raw{Type: r.Type, IEs: r.IEs}, nil, nil)
			}
		}
		p.reply(src, key, &raw{Type: message.MsgTypePFDManagementResponse, Seq: r.Seq,
			IEs: []*ie.IE{ie.NewCause(ie.CauseRequestAccepted)}})

	case message.MsgTypeSessionEstablishmentRequest:
		p.establish(src, key, r)
	case message.MsgTypeSessionModificationRequest:
		p.sessionRequest(src, key, r, message.MsgTypeSessionModificationResponse)
	case message.MsgTypeSessionDeletionRequest:
		p.sessionRequest(src, key, r, message.MsgTypeSessionDeletionResponse)

	default:
		p.log.Printf("unsupported message type %d from %s", r.Type, src)
		delete(p.in, key)
	}
}

// sessionRequest holds a Modification or Deletion while its session is being
// copied to a migration target, so both copies see it in the same order.
func (p *Proxy) sessionRequest(src *net.UDPAddr, key inKey, r *raw, respType uint8) {
	if s := p.sessions[r.SEID]; s != nil && s.replaying {
		s.queue = append(s.queue, queuedReq{src: src, key: key, r: r, respTyp: respType})
		return
	}
	p.fanOut(src, key, r, respType)
}

func (p *Proxy) sessionReject(src *net.UDPAddr, key inKey, r *raw, t uint8, seid uint64, cause uint8, extra ...*ie.IE) {
	ies := []*ie.IE{ie.NewCause(cause)}
	if t == message.MsgTypeSessionEstablishmentResponse {
		ies = append([]*ie.IE{p.nodeIE}, ies...)
	}
	ies = append(ies, extra...)
	p.reply(src, key, &raw{Type: t, HasSEID: true, SEID: seid, Seq: r.Seq, IEs: ies})
}

func (p *Proxy) allocSEID() uint64 {
	for {
		p.nextSEID++
		if _, used := p.sessions[p.nextSEID]; !used && p.nextSEID != 0 {
			return p.nextSEID
		}
	}
}

func (p *Proxy) establish(src *net.UDPAddr, key inKey, r *raw) {
	const resp = message.MsgTypeSessionEstablishmentResponse
	if !p.smfAssoc {
		p.sessionReject(src, key, r, resp, 0, ie.CauseNoEstablishedPFCPAssociation)
		return
	}
	smfSEID, _, ok := fseidOf(r.IEs)
	if !ok {
		p.sessionReject(src, key, r, resp, 0, ie.CauseMandatoryIEMissing, ie.NewOffendingIE(ie.FSEID))
		return
	}
	act := p.upfs[p.active]
	if !act.associated {
		p.sessionReject(src, key, r, resp, smfSEID, ie.CauseNoResourcesAvailable)
		return
	}

	s := &session{
		proxySEID: p.allocSEID(),
		smfSEID:   smfSEID,
		smfAddr:   src,
		legs:      map[string]*leg{},
		journal:   newJournal(),
		created:   time.Now(),
	}
	p.sessions[s.proxySEID] = s // reserve the SEID while the request is in flight

	fwd := r.clone()
	fwd.HasSEID, fwd.SEID = true, 0
	fwd.IEs = replaceIE(fwd.IEs, ie.NodeID, p.nodeIE)
	fwd.IEs = replaceIE(fwd.IEs, ie.FSEID, newFSEID(s.proxySEID, p.cfg.NodeIP))

	p.request(act.addr, fwd, func(ur *raw) {
		out := ur.clone()
		out.HasSEID, out.SEID, out.Seq = true, smfSEID, r.Seq
		out.IEs = replaceIE(out.IEs, ie.NodeID, p.nodeIE)
		cause, _ := causeOf(ur.IEs)
		upfSEID, _, haveF := fseidOf(ur.IEs)
		if cause == ie.CauseRequestAccepted && haveF {
			s.legs[act.name] = &leg{upf: act, upfSEID: upfSEID, state: LegActive}
			s.journal.ApplyEstablishment(r.IEs)
			s.journal.Learn(ur.IEs)
			out.IEs = replaceIE(out.IEs, ie.FSEID, newFSEID(s.proxySEID, p.cfg.NodeIP))
			if p.mig != nil {
				p.migEnqueue(s.proxySEID) // created during a migration: copy it too
			}
		} else {
			delete(p.sessions, s.proxySEID)
			if cause == ie.CauseRequestAccepted {
				p.log.Printf("UPF %s accepted a session without UP F-SEID; rejecting", act.name)
				out.IEs = replaceIE(out.IEs, ie.Cause, ie.NewCause(ie.CauseSystemFailure))
			}
		}
		p.reply(src, key, out)
	}, func() {
		delete(p.sessions, s.proxySEID)
		p.log.Printf("establishment toward %s timed out", act.name)
		p.sessionReject(src, key, r, resp, smfSEID, ie.CauseSystemFailure)
	})
}

// fanOut forwards a Modification or Deletion to every leg of the session and
// answers the SMF with the active leg's response once all legs have answered.
func (p *Proxy) fanOut(src *net.UDPAddr, key inKey, r *raw, respType uint8) {
	s := p.sessions[r.SEID]
	if s == nil {
		p.sessionReject(src, key, r, respType, 0, ie.CauseSessionContextNotFound)
		return
	}
	newSMFSEID, newSMFIP, smfChange := fseidOf(r.IEs)

	var targets []*leg
	for _, l := range s.legs {
		if (l.state == LegActive || l.state == LegDualWrite) && l.upf.associated {
			targets = append(targets, l)
		}
	}
	var activeLeg *leg
	for _, l := range targets {
		if l.state == LegActive {
			activeLeg = l
		}
	}
	if activeLeg == nil {
		p.sessionReject(src, key, r, respType, s.smfSEID, ie.CauseNoResourcesAvailable)
		return
	}

	results := map[*leg]*raw{}
	pending := len(targets)
	finish := func() {
		ar := results[activeLeg]
		if ar == nil {
			p.sessionReject(src, key, r, respType, s.smfSEID, ie.CauseSystemFailure)
			return
		}
		cause, _ := causeOf(ar.IEs)
		accepted := cause == ie.CauseRequestAccepted
		for l, lr := range results {
			if l == activeLeg {
				continue
			}
			if c, _ := causeOf(lr.IEs); c != cause {
				l.state = LegFailed
				p.log.Printf("session %#x: leg %s diverged (cause %d vs %d); excluded", s.proxySEID, l.upf.name, c, cause)
			}
		}
		out := ar.clone()
		out.HasSEID, out.SEID, out.Seq = true, s.smfSEID, r.Seq
		if accepted {
			switch respType {
			case message.MsgTypeSessionModificationResponse:
				s.journal.ApplyModification(r.IEs)
				s.journal.Learn(ar.IEs)
				out.IEs = s.applyCarry(out.IEs, ie.UsageReportWithinSessionModificationResponse, false)
				if smfChange {
					s.smfSEID = newSMFSEID
					s.smfAddr = &net.UDPAddr{IP: newSMFIP, Port: s.smfAddr.Port}
				}
			case message.MsgTypeSessionDeletionResponse:
				for name, l := range s.legs {
					if l.state == LegDraining { // old copy still waiting for the drain
						delete(s.legs, name)
						p.deleteLeg(s, l, func(resp *raw) {
							if resp != nil {
								s.carryFrom(resp.IEs, ie.UsageReportWithinSessionDeletionResponse)
							}
						})
					}
				}
				out.IEs = s.applyCarry(out.IEs, ie.UsageReportWithinSessionDeletionResponse, true)
				delete(p.sessions, s.proxySEID)
			}
		}
		if findIE(out.IEs, ie.FSEID) != nil {
			out.IEs = replaceIE(out.IEs, ie.FSEID, newFSEID(s.proxySEID, p.cfg.NodeIP))
		}
		p.reply(src, key, out)
	}

	for _, l := range targets {
		l := l
		fwd := r.clone()
		fwd.SEID = l.upfSEID
		if smfChange {
			fwd.IEs = replaceIE(fwd.IEs, ie.FSEID, newFSEID(s.proxySEID, p.cfg.NodeIP))
		}
		p.request(l.upf.addr, fwd, func(ur *raw) {
			results[l] = ur
			pending--
			if pending == 0 {
				finish()
			}
		}, func() {
			pending--
			if l != activeLeg {
				l.state = LegFailed
			}
			p.log.Printf("session %#x: request type %d to %s timed out", s.proxySEID, r.Type, l.upf.name)
			if pending == 0 {
				finish()
			}
		})
	}
}

func (p *Proxy) releaseAll(why string) {
	for id, s := range p.sessions {
		for _, l := range s.legs {
			if l.upf.associated {
				p.request(l.upf.addr, &raw{Type: message.MsgTypeSessionDeletionRequest,
					HasSEID: true, SEID: l.upfSEID}, nil, nil)
			}
		}
		delete(p.sessions, id)
	}
	p.log.Printf("released all sessions: %s", why)
}
