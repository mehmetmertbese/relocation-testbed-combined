package proxy

import (
	"context"
	"io"
	"log"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"
)

var lo = net.ParseIP("127.0.0.1")

// ---------------------------------------------------------------- fake UPF

// fakeUPF behaves like pfcpiface where it matters to the proxy: it checks the
// Node ID against the association, allocates its own UP SEIDs, honours CHOOSE
// for F-TEID and UE IP, and sends reports to the CP F-SEID it was given.
type fakeUPF struct {
	t        *testing.T
	conn     *net.UDPConn
	n3       net.IP
	mu       sync.Mutex
	assocNID string
	peer     *net.UDPAddr
	sessions map[uint64]uint64 // UP SEID -> CP SEID
	lastEst  *message.SessionEstablishmentRequest
	modSEIDs []uint64
	nextSEID uint64
	nextTEID uint32
	reports  chan *message.SessionReportResponse

	// knobs for the migration tests
	estDelay time.Duration                          // delay Establishment Responses
	silent   bool                                   // stop answering (a lost UPF)
	ests     []*message.SessionEstablishmentRequest // every Establishment received
	delUsage uint64                                 // usage (bytes, URR 1) in Deletion Responses
	deleted  []uint64                               // UP SEIDs deleted
}

func startUPF(t *testing.T, ctx context.Context) *fakeUPF {
	c, err := net.ListenUDP("udp", &net.UDPAddr{IP: lo})
	if err != nil {
		t.Fatal(err)
	}
	u := &fakeUPF{t: t, conn: c, n3: net.ParseIP("10.30.17.1"), sessions: map[uint64]uint64{},
		nextSEID: 0x1000, nextTEID: 0x100, ests: nil, reports: make(chan *message.SessionReportResponse, 4)}
	go func() { <-ctx.Done(); c.Close() }()
	go u.loop()
	return u
}

func (u *fakeUPF) addr() *net.UDPAddr { return u.conn.LocalAddr().(*net.UDPAddr) }

func (u *fakeUPF) send(dst *net.UDPAddr, m message.Message) {
	b := make([]byte, m.MarshalLen())
	err := m.MarshalTo(b)
	if err != nil {
		u.t.Errorf("upf marshal: %v", err)
		return
	}
	u.conn.WriteToUDP(b, dst)
}

func (u *fakeUPF) loop() {
	buf := make([]byte, 65535)
	for {
		n, src, err := u.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		m, err := message.Parse(append([]byte(nil), buf[:n]...))
		if err != nil {
			u.t.Errorf("upf parse: %v", err)
			continue
		}
		u.mu.Lock()
		u.handle(src, m)
		u.mu.Unlock()
	}
}

func (u *fakeUPF) handle(src *net.UDPAddr, m message.Message) {
	if u.silent {
		return
	}
	switch r := m.(type) {
	case *message.AssociationSetupRequest:
		u.assocNID, _ = r.NodeID.NodeID()
		u.peer = src
		u.send(src, message.NewAssociationSetupResponse(r.Sequence(),
			ie.NewNodeID("10.0.0.99", "", ""), ie.NewCause(ie.CauseRequestAccepted),
			ie.NewRecoveryTimeStamp(time.Unix(1700000000, 0)),
			ie.NewUPFunctionFeatures(0x01, 0x00))) // FTUP
	case *message.HeartbeatRequest:
		u.send(src, message.NewHeartbeatResponse(r.Sequence(), ie.NewRecoveryTimeStamp(time.Unix(1700000000, 0))))
	case *message.SessionEstablishmentRequest:
		u.lastEst = r
		u.ests = append(u.ests, r)
		nid, _ := r.NodeID.NodeID()
		f, _ := r.CPFSEID.FSEID()
		if nid != u.assocNID {
			u.send(src, message.NewSessionEstablishmentResponse(0, 0, f.SEID, r.Sequence(), 0,
				ie.NewNodeID("10.0.0.99", "", ""), ie.NewCause(ie.CauseNoEstablishedPFCPAssociation)))
			return
		}
		up := u.nextSEID
		u.nextSEID++
		u.sessions[up] = f.SEID
		ies := []*ie.IE{ie.NewNodeID("10.0.0.99", "", ""), ie.NewCause(ie.CauseRequestAccepted),
			ie.NewFSEID(up, net.ParseIP("10.0.0.99"), nil)}
		for _, pdr := range r.CreatePDR {
			kids := children(pdr)
			id, _ := idOf(kids, ie.PDRID)
			pdi := children(findIE(kids, ie.PDI))
			var created []*ie.IE
			if ft := findIE(pdi, ie.FTEID); ft != nil {
				if v, _ := ft.FTEID(); v.HasCh() {
					created = append(created, ie.NewFTEID(0x01, u.nextTEID, u.n3, nil, 0))
					u.nextTEID++
				}
			}
			if ue := findIE(pdi, ie.UEIPAddress); ue != nil && ueipChooses(ue) {
				created = append(created, ie.NewUEIPAddress(ueipV4, "10.100.17.9", "", 0, 0))
			}
			if len(created) > 0 {
				ies = append(ies, ie.NewCreatedPDR(append([]*ie.IE{ie.NewPDRID(uint16(id))}, created...)...))
			}
		}
		resp := message.NewSessionEstablishmentResponse(0, 0, f.SEID, r.Sequence(), 0, ies...)
		if u.estDelay > 0 {
			go func(d time.Duration) { time.Sleep(d); u.send(src, resp) }(u.estDelay)
			return
		}
		u.send(src, resp)
	case *message.SessionModificationRequest:
		u.modSEIDs = append(u.modSEIDs, r.SEID())
		cp, ok := u.sessions[r.SEID()]
		if !ok {
			u.send(src, message.NewSessionModificationResponse(0, 0, 0, r.Sequence(), 0,
				ie.NewCause(ie.CauseSessionContextNotFound)))
			return
		}
		u.send(src, message.NewSessionModificationResponse(0, 0, cp, r.Sequence(), 0,
			ie.NewCause(ie.CauseRequestAccepted)))
	case *message.SessionDeletionRequest:
		cp, ok := u.sessions[r.SEID()]
		if !ok {
			u.send(src, message.NewSessionDeletionResponse(0, 0, 0, r.Sequence(), 0,
				ie.NewCause(ie.CauseSessionContextNotFound)))
			return
		}
		delete(u.sessions, r.SEID())
		u.deleted = append(u.deleted, r.SEID())
		ies := []*ie.IE{ie.NewCause(ie.CauseRequestAccepted)}
		if u.delUsage > 0 {
			ies = append(ies, ie.NewUsageReportWithinSessionDeletionResponse(ie.NewURRID(1), ie.NewURSEQN(1),
				ie.NewUsageReportTrigger(0x00, 0x08), ie.NewVolumeMeasurement(0x07, u.delUsage, u.delUsage/2, u.delUsage/2, 0, 0, 0)))
		}
		u.send(src, message.NewSessionDeletionResponse(0, 0, cp, r.Sequence(), 0, ies...))
	case *message.SessionReportResponse:
		u.reports <- r
	}
}

// report sends a usage report for the session whose UP SEID is up.
func (u *fakeUPF) report(up uint64, seq uint32) {
	u.mu.Lock()
	cp := u.sessions[up]
	peer := u.peer
	u.mu.Unlock()
	u.send(peer, message.NewSessionReportRequest(0, 0, cp, seq, 0,
		ie.NewReportType(0, 0, 1, 0),
		ie.NewUsageReportWithinSessionReportRequest(ie.NewURRID(1), ie.NewURSEQN(0),
			ie.NewUsageReportTrigger(0x01, 0x00), ie.NewVolumeMeasurement(0x07, 1000, 400, 600, 0, 0, 0))))
}

// ---------------------------------------------------------------- fake SMF

type fakeSMF struct {
	t     *testing.T
	conn  *net.UDPConn
	resp  chan message.Message
	reqs  chan message.Message
	proxy *net.UDPAddr
	seq   uint32
}

func startSMF(t *testing.T, ctx context.Context, proxy *net.UDPAddr) *fakeSMF {
	c, err := net.ListenUDP("udp", &net.UDPAddr{IP: lo})
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeSMF{t: t, conn: c, proxy: proxy, resp: make(chan message.Message, 8), reqs: make(chan message.Message, 8)}
	go func() { <-ctx.Done(); c.Close() }()
	go func() {
		buf := make([]byte, 65535)
		for {
			n, _, err := c.ReadFromUDP(buf)
			if err != nil {
				return
			}
			m, err := message.Parse(append([]byte(nil), buf[:n]...))
			if err != nil {
				t.Errorf("smf parse: %v", err)
				continue
			}
			if isResponse(m.MessageType()) {
				s.resp <- m
			} else {
				s.reqs <- m
			}
		}
	}()
	return s
}

func (s *fakeSMF) sendRaw(m message.Message) {
	b := make([]byte, m.MarshalLen())
	err := m.MarshalTo(b)
	if err != nil {
		s.t.Fatal(err)
	}
	s.conn.WriteToUDP(b, s.proxy)
}

func (s *fakeSMF) do(m message.Message) message.Message {
	s.t.Helper()
	s.sendRaw(m)
	select {
	case r := <-s.resp:
		if r.Sequence() != m.Sequence() {
			s.t.Fatalf("response seq %d, want %d", r.Sequence(), m.Sequence())
		}
		return r
	case <-time.After(3 * time.Second):
		s.t.Fatalf("no response to %s", m.MessageTypeName())
	}
	return nil
}

func (s *fakeSMF) next() uint32 { s.seq++; return s.seq }

func cause(t *testing.T, ies ...*ie.IE) uint8 {
	t.Helper()
	c, ok := causeOf(ies)
	if !ok {
		t.Fatal("no Cause IE")
	}
	return c
}

// ---------------------------------------------------------------- test

func TestPassThrough(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	upf := startUPF(t, ctx)
	p, err := New(Config{
		Listen: &net.UDPAddr{IP: lo}, NodeIP: lo,
		UPFs: []UPFConfig{{Name: "edge", Addr: upf.addr()}},
		T1:   300 * time.Millisecond, HeartbeatInterval: time.Second,
		Logger: log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	if testing.Verbose() {
		p.log = log.New(testWriter{t}, "proxy ", log.Lmicroseconds)
	}
	go p.Run(ctx)
	waitFor(t, "UPF association", func() bool { u := p.UPFs(); return len(u) == 1 && u[0].Associated })

	smf := startSMF(t, ctx, p.LocalAddr())

	// 1. Association: answered by the proxy, with the UPF's features passed on.
	ar := smf.do(message.NewAssociationSetupRequest(smf.next(),
		ie.NewNodeID("", "", "smf.test"), ie.NewRecoveryTimeStamp(time.Now()))).(*message.AssociationSetupResponse)
	if c := cause(t, ar.Cause); c != ie.CauseRequestAccepted {
		t.Fatalf("association cause %d", c)
	}
	if nid, _ := ar.NodeID.NodeID(); nid != "127.0.0.1" {
		t.Errorf("SMF sees Node ID %q, want the proxy's", nid)
	}
	if ar.UPFunctionFeatures == nil {
		t.Error("UP Function Features of the UPF not passed to the SMF")
	}

	// 2. Establishment with CHOOSE for the uplink F-TEID; UE IP from the SMF.
	const smfSEID = 0xabc
	ul := ie.NewCreatePDR(ie.NewPDRID(1), ie.NewPrecedence(100),
		ie.NewPDI(ie.NewSourceInterface(0),
			ie.NewFTEID(0x05, 0, nil, nil, 0), // V4 + CH
			ie.NewUEIPAddress(ueipV4, "10.100.17.5", "", 0, 0)),
		ie.NewOuterHeaderRemoval(0, 0), ie.NewFARID(1), ie.NewQERID(1), ie.NewURRID(1))
	dl := ie.NewCreatePDR(ie.NewPDRID(2), ie.NewPrecedence(100),
		ie.NewPDI(ie.NewSourceInterface(1), ie.NewUEIPAddress(ueipV4|ueipSD, "10.100.17.5", "", 0, 0)),
		ie.NewFARID(2), ie.NewQERID(1), ie.NewURRID(1))
	er := smf.do(message.NewSessionEstablishmentRequest(0, 0, 0, smf.next(), 0,
		ie.NewNodeID("", "", "smf.test"), ie.NewFSEID(smfSEID, lo, nil), ul, dl,
		ie.NewCreateFAR(ie.NewFARID(1), ie.NewApplyAction(0x02),
			ie.NewForwardingParameters(ie.NewDestinationInterface(1))),
		ie.NewCreateFAR(ie.NewFARID(2), ie.NewApplyAction(0x04)), // buffer until the gNB answers
		ie.NewCreateQER(ie.NewQERID(1)),
		ie.NewCreateURR(ie.NewURRID(1)),
		ie.NewPDNType(1),
	)).(*message.SessionEstablishmentResponse)

	if c := cause(t, er.Cause); c != ie.CauseRequestAccepted {
		t.Fatalf("establishment cause %d", c)
	}
	if er.SEID() != smfSEID {
		t.Errorf("response header SEID %#x, want SMF's %#x", er.SEID(), smfSEID)
	}
	upF, _ := er.UPFSEID.FSEID()
	proxySEID := upF.SEID
	if upF.SEID == 0x1000 || !upF.IPv4Address.Equal(lo) {
		t.Errorf("SMF sees UP F-SEID %#x@%s; want the proxy's SEID and address", upF.SEID, upF.IPv4Address)
	}
	if len(er.CreatedPDR) != 1 {
		t.Fatalf("Created PDR not passed through")
	}
	created, _ := er.CreatedPDR[0].FTEID()
	if created.TEID != 0x100 || !created.IPv4Address.Equal(upf.n3) {
		t.Errorf("Created PDR F-TEID %#x@%s", created.TEID, created.IPv4Address)
	}

	// What the UPF saw: the proxy's Node ID and CP F-SEID, not the SMF's.
	upf.mu.Lock()
	seen := upf.lastEst
	upf.mu.Unlock()
	if nid, _ := seen.NodeID.NodeID(); nid != "127.0.0.1" {
		t.Errorf("UPF saw Node ID %q", nid)
	}
	if cp, _ := seen.CPFSEID.FSEID(); cp.SEID != proxySEID || !cp.IPv4Address.Equal(lo) {
		t.Errorf("UPF saw CP F-SEID %#x@%s, want %#x@proxy", cp.SEID, cp.IPv4Address, proxySEID)
	}
	if seen.PDNType == nil || len(seen.CreatePDR) != 2 || len(seen.CreateFAR) != 2 {
		t.Error("establishment IEs not passed through intact")
	}

	// 3. Modification: the gNB's F-TEID arrives, FAR 2 starts forwarding.
	modSeq := smf.next()
	mod := message.NewSessionModificationRequest(0, 0, proxySEID, modSeq, 0,
		ie.NewUpdateFAR(ie.NewFARID(2), ie.NewApplyAction(0x02),
			ie.NewUpdateForwardingParameters(ie.NewDestinationInterface(0),
				ie.NewOuterHeaderCreation(0x0100, 0x55, "192.168.1.10", "", 0, 0, 0))))
	mr := smf.do(mod).(*message.SessionModificationResponse)
	if c := cause(t, mr.Cause); c != ie.CauseRequestAccepted {
		t.Fatalf("modification cause %d", c)
	}
	if mr.SEID() != smfSEID {
		t.Errorf("modification response SEID %#x", mr.SEID())
	}
	upf.mu.Lock()
	if len(upf.modSEIDs) != 1 || upf.modSEIDs[0] != 0x1000 {
		t.Errorf("UPF got modifications with SEIDs %#x, want [0x1000]", upf.modSEIDs)
	}
	upf.mu.Unlock()

	// 3b. A retransmitted request gets the cached answer and is not re-sent.
	smf.sendRaw(mod)
	select {
	case r := <-smf.resp:
		if r.Sequence() != modSeq {
			t.Errorf("retransmission answered with seq %d", r.Sequence())
		}
	case <-time.After(2 * time.Second):
		t.Error("retransmitted modification not answered")
	}
	time.Sleep(100 * time.Millisecond)
	upf.mu.Lock()
	if len(upf.modSEIDs) != 1 {
		t.Errorf("retransmission reached the UPF (%d modifications)", len(upf.modSEIDs))
	}
	upf.mu.Unlock()

	// 4. Usage report: UPF -> proxy -> SMF, and the answer back.
	upf.report(0x1000, 77)
	select {
	case m := <-smf.reqs:
		rr, ok := m.(*message.SessionReportRequest)
		if !ok {
			t.Fatalf("SMF got %s", m.MessageTypeName())
		}
		if rr.SEID() != smfSEID || len(rr.UsageReport) != 1 {
			t.Errorf("report at SMF: SEID %#x, %d usage reports", rr.SEID(), len(rr.UsageReport))
		}
		smf.sendRaw(message.NewSessionReportResponse(0, 0, proxySEID, rr.Sequence(), 0,
			ie.NewCause(ie.CauseRequestAccepted)))
	case <-time.After(2 * time.Second):
		t.Fatal("report did not reach the SMF")
	}
	select {
	case rr := <-upf.reports:
		if rr.SEID() != 0x1000 || rr.Sequence() != 77 {
			t.Errorf("report response at UPF: SEID %#x seq %d", rr.SEID(), rr.Sequence())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("report response did not reach the UPF")
	}

	// 5. Journal: rules as now in force, CHOOSE resolved for replay.
	ss := p.Sessions()
	if len(ss) != 1 {
		t.Fatalf("%d sessions in journal", len(ss))
	}
	sum := ss[0].Rules
	if sum.PDRs[0].TEID != 0x100 || !sum.PDRs[0].Choose || sum.PDRs[0].UEIP != "10.100.17.5" {
		t.Errorf("PDR 1 summary %+v", sum.PDRs[0])
	}
	if sum.FARs[1].ApplyAction != "FORW" || sum.FARs[1].OHCTEID != 0x55 || sum.FARs[1].Destination != "access" {
		t.Errorf("FAR 2 after update: %+v", sum.FARs[1])
	}

	p.mu.Lock()
	replay, unresolved := p.sessions[proxySEID].journal.ReplayEstablishment(p.nodeIE, newFSEID(proxySEID, lo))
	p.mu.Unlock()
	if len(unresolved) != 0 {
		t.Errorf("unresolved CHOOSE in PDRs %v", unresolved)
	}
	b, _ := marshalIEs(replay)
	rm, err := message.ParseSessionEstablishmentRequest(append(
		mustHeader(t, message.MsgTypeSessionEstablishmentRequest, b), b...))
	if err != nil {
		t.Fatalf("replay does not parse: %v", err)
	}
	if len(rm.CreatePDR) != 2 || len(rm.CreateFAR) != 2 || rm.PDNType == nil {
		t.Errorf("replay incomplete: %d PDRs, %d FARs", len(rm.CreatePDR), len(rm.CreateFAR))
	}
	for _, pdr := range rm.CreatePDR {
		if f, err := pdr.FTEID(); err == nil {
			if f.HasCh() || f.TEID != 0x100 || !f.IPv4Address.Equal(upf.n3) {
				t.Errorf("replayed F-TEID not explicit: %+v", f)
			}
		}
	}
	for _, far := range rm.CreateFAR {
		if id, _ := far.FARID(); id == 2 {
			fp := children(findIE(children(far), ie.ForwardingParameters))
			ohc := findIE(fp, ie.OuterHeaderCreation)
			if ohc == nil {
				t.Fatal("replayed FAR 2 has no Outer Header Creation")
			}
			if o, err := ohc.OuterHeaderCreation(); err != nil || o.TEID != 0x55 {
				t.Errorf("replayed FAR 2 lost the modification: %v %+v", err, o)
			}
			if d := findIE(fp, ie.DestinationInterface); d == nil || d.Payload[0] != 0 {
				t.Error("replayed FAR 2 has the wrong destination interface")
			}
		}
	}

	// 6. Unknown SEID.
	nf := smf.do(message.NewSessionModificationRequest(0, 0, 0xdead, smf.next(), 0)).(*message.SessionModificationResponse)
	if c := cause(t, nf.Cause); c != ie.CauseSessionContextNotFound {
		t.Errorf("unknown SEID: cause %d", c)
	}

	// 7. Deletion.
	dr := smf.do(message.NewSessionDeletionRequest(0, 0, proxySEID, smf.next(), 0)).(*message.SessionDeletionResponse)
	if c := cause(t, dr.Cause); c != ie.CauseRequestAccepted || dr.SEID() != smfSEID {
		t.Errorf("deletion: cause %d SEID %#x", c, dr.SEID())
	}
	if n := len(p.Sessions()); n != 0 {
		t.Errorf("%d sessions left after deletion", n)
	}

	// 8. The proxy keeps the UPF association alive with its own heartbeats.
	time.Sleep(1500 * time.Millisecond)
	if u := p.UPFs(); !u[0].Associated {
		t.Error("UPF association dropped")
	}
}

// TestJournalUEIPChoose checks that a UE IP the UPF allocated is made explicit
// in the replay, keeping the S/D bit of each PDR.
func TestJournalUEIPChoose(t *testing.T) {
	j := newJournal()
	j.ApplyEstablishment([]*ie.IE{
		ie.NewCreatePDR(ie.NewPDRID(1), ie.NewPDI(ie.NewSourceInterface(0),
			ie.NewUEIPAddress(ueipCHV4, "", "", 0, 0))),
		ie.NewCreatePDR(ie.NewPDRID(2), ie.NewPDI(ie.NewSourceInterface(1),
			ie.NewUEIPAddress(ueipCHV4|ueipSD, "", "", 0, 0))),
	})
	j.Learn([]*ie.IE{
		ie.NewCreatedPDR(ie.NewPDRID(1), ie.NewUEIPAddress(ueipV4, "10.100.17.9", "", 0, 0)),
		ie.NewCreatedPDR(ie.NewPDRID(2), ie.NewUEIPAddress(ueipV4, "10.100.17.9", "", 0, 0)),
	})
	ies, unresolved := j.ReplayEstablishment(newNodeID(lo), newFSEID(1, lo))
	if len(unresolved) != 0 {
		t.Fatalf("unresolved %v", unresolved)
	}
	for _, i := range ies {
		if i.Type != ie.CreatePDR {
			continue
		}
		id, _ := idOf(children(i), ie.PDRID)
		u := findIE(children(findIE(children(i), ie.PDI)), ie.UEIPAddress)
		v, _ := u.UEIPAddress()
		wantSD := id == 2
		if ueipChooses(u) || v.IPv4Address.String() != "10.100.17.9" || u.HasSD() != wantSD {
			t.Errorf("PDR %d UE IP %x", id, u.Payload)
		}
	}

	// Removing a PDR drops what was learned for it.
	j.ApplyModification([]*ie.IE{ie.NewRemovePDR(ie.NewPDRID(2))})
	if _, ok := j.LearnedUEIP[2]; ok || len(j.PDRs) != 1 {
		t.Error("Remove PDR not applied")
	}
}

func mustHeader(t *testing.T, typ uint8, payload []byte) []byte {
	h := message.NewHeader(1, 0, 0, 1, typ, 1, 1, 0, payload)
	b, err := h.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return b[:len(b)-len(payload)]
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(b []byte) (int, error) { w.t.Log(string(b)); return len(b), nil }
