package proxy

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"
)

type lab struct {
	p             *Proxy
	edge, central *fakeUPF
	smf           *fakeSMF
}

func newLab(t *testing.T, ctx context.Context) *lab {
	t.Helper()
	edge, central := startUPF(t, ctx), startUPF(t, ctx)
	central.mu.Lock()
	central.nextSEID, central.nextTEID = 0x2000, 0x900
	central.mu.Unlock()
	p, err := New(Config{
		Listen: &net.UDPAddr{IP: lo}, NodeIP: lo,
		UPFs: []UPFConfig{{Name: "edge", Addr: edge.addr()}, {Name: "central", Addr: central.addr()}},
		T1:   300 * time.Millisecond, HeartbeatInterval: 500 * time.Millisecond,
		Logger: log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	if testing.Verbose() {
		p.log = log.New(testWriter{t}, "proxy ", log.Lmicroseconds)
	}
	go p.Run(ctx)
	waitFor(t, "both UPFs associated", func() bool {
		u := p.UPFs()
		return len(u) == 2 && u[0].Associated && u[1].Associated
	})
	smf := startSMF(t, ctx, p.LocalAddr())
	ar := smf.do(message.NewAssociationSetupRequest(smf.next(),
		ie.NewNodeID("", "", "smf.test"), ie.NewRecoveryTimeStamp(time.Now()))).(*message.AssociationSetupResponse)
	if c := cause(t, ar.Cause); c != ie.CauseRequestAccepted {
		t.Fatalf("association cause %d", c)
	}
	return &lab{p: p, edge: edge, central: central, smf: smf}
}

// establish creates a session like an SMF does: Establishment with CHOOSE for
// the uplink F-TEID, then the Modification that adds the gNB tunnel.
func (l *lab) establish(t *testing.T, smfSEID uint64, ue string) uint64 {
	t.Helper()
	er := l.smf.do(message.NewSessionEstablishmentRequest(0, 0, 0, l.smf.next(), 0,
		ie.NewNodeID("", "", "smf.test"), ie.NewFSEID(smfSEID, lo, nil),
		ie.NewCreatePDR(ie.NewPDRID(1), ie.NewPrecedence(100),
			ie.NewPDI(ie.NewSourceInterface(0), ie.NewFTEID(0x05, 0, nil, nil, 0)),
			ie.NewFARID(1), ie.NewURRID(1)),
		ie.NewCreatePDR(ie.NewPDRID(2), ie.NewPrecedence(100),
			ie.NewPDI(ie.NewSourceInterface(1), ie.NewUEIPAddress(ueipV4|ueipSD, ue, "", 0, 0)),
			ie.NewFARID(2), ie.NewURRID(1)),
		ie.NewCreateFAR(ie.NewFARID(1), ie.NewApplyAction(0x02), ie.NewForwardingParameters(ie.NewDestinationInterface(1))),
		ie.NewCreateFAR(ie.NewFARID(2), ie.NewApplyAction(0x01)),
		ie.NewCreateURR(ie.NewURRID(1)),
	)).(*message.SessionEstablishmentResponse)
	if c := cause(t, er.Cause); c != ie.CauseRequestAccepted {
		t.Fatalf("establishment cause %d", c)
	}
	f, _ := er.UPFSEID.FSEID()
	l.modifyDL(t, f.SEID, 0x55)
	return f.SEID
}

func (l *lab) modifyDL(t *testing.T, proxySEID uint64, gnbTEID uint32) {
	t.Helper()
	mr := l.smf.do(message.NewSessionModificationRequest(0, 0, proxySEID, l.smf.next(), 0,
		ie.NewUpdateFAR(ie.NewFARID(2), ie.NewApplyAction(0x02),
			ie.NewUpdateForwardingParameters(ie.NewDestinationInterface(0),
				ie.NewOuterHeaderCreation(0x0100, gnbTEID, "192.168.1.10", "", 0, 0, 0))))).(*message.SessionModificationResponse)
	if c := cause(t, mr.Cause); c != ie.CauseRequestAccepted {
		t.Fatalf("modification cause %d", c)
	}
}

func (l *lab) phase() MigrationPhase { return l.p.MigrationStatus().Phase }

func (u *fakeUPF) count() (ests, mods, dels int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.ests), len(u.modSEIDs), len(u.deleted)
}

func TestMigrateCommit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := newLab(t, ctx)

	var ids []uint64
	for i, ue := range []string{"10.100.17.1", "10.100.17.2", "10.100.17.3"} {
		ids = append(ids, l.establish(t, uint64(0xa1+i), ue))
	}

	// Replay with a slow target, so an SMF request arrives mid-replay.
	l.central.mu.Lock()
	l.central.estDelay = 300 * time.Millisecond
	l.central.mu.Unlock()
	if _, err := l.p.Migrate("central", 2, 200*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	// Session 1 is being copied: its Modification must wait and then reach both.
	l.modifyDL(t, ids[0], 0x77)
	waitFor(t, "dual-write", func() bool { return l.phase() == PhaseDualWrite })
	st := l.p.MigrationStatus()
	if st.Replayed != 3 || len(st.Failures) != 0 {
		t.Fatalf("migration status %+v", st)
	}

	// The copies: explicit F-TEIDs equal to what edge allocated, same UE IPs,
	// the proxy's Node ID and CP F-SEID, and the gNB tunnel from the journal.
	l.central.mu.Lock()
	ests := append([]*message.SessionEstablishmentRequest(nil), l.central.ests...)
	centralMods := len(l.central.modSEIDs)
	l.central.mu.Unlock()
	if len(ests) != 3 {
		t.Fatalf("central got %d establishments", len(ests))
	}
	for k, e := range ests {
		if nid, _ := e.NodeID.NodeID(); nid != "127.0.0.1" {
			t.Errorf("copy %d: Node ID %q", k, nid)
		}
		cp, _ := e.CPFSEID.FSEID()
		if cp.SEID != ids[k] {
			t.Errorf("copy %d: CP SEID %#x, want proxy SEID %#x", k, cp.SEID, ids[k])
		}
		for _, pdr := range e.CreatePDR {
			if f, err := pdr.FTEID(); err == nil {
				if f.HasCh() || f.TEID != uint32(0x100+k) || !f.IPv4Address.Equal(l.edge.n3) {
					t.Errorf("copy %d: F-TEID %+v, want explicit %#x@%s", k, f, 0x100+k, l.edge.n3)
				}
			}
		}
		for _, far := range e.CreateFAR {
			if id, _ := far.FARID(); id == 2 {
				fp := children(findIE(children(far), ie.ForwardingParameters))
				o, err := findIE(fp, ie.OuterHeaderCreation).OuterHeaderCreation()
				if err != nil || o.TEID != 0x55 {
					t.Errorf("copy %d: gNB tunnel %v %+v", k, err, o)
				}
			}
		}
	}
	// The queued Modification reached central after the copy.
	if centralMods != 1 {
		t.Errorf("central got %d modifications during replay, want 1 (the queued one)", centralMods)
	}
	if ss := l.p.Sessions(); ss[0].Rules.FARs[1].OHCTEID != 0x77 {
		t.Errorf("journal after queued modification: %+v", ss[0].Rules.FARs[1])
	}

	// Dual-write: a report from the copy is absorbed, the SMF sees nothing.
	l.central.report(0x2000, 5)
	select {
	case rr := <-l.central.reports:
		if c, _ := causeOf([]*ie.IE{rr.Cause}); c != ie.CauseRequestAccepted {
			t.Errorf("absorbed report answered with cause %d", c)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("report from the copy not answered")
	}
	select {
	case m := <-l.smf.reqs:
		t.Fatalf("SMF got %s from the non-active copy", m.MessageTypeName())
	case <-time.After(200 * time.Millisecond):
	}

	// Commit: central active, edge drained with usage carried over.
	l.edge.mu.Lock()
	l.edge.delUsage = 5000
	l.edge.mu.Unlock()
	if _, err := l.p.Commit(false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "drain done", func() bool { return l.phase() == PhaseDone })
	if _, _, dels := l.edge.count(); dels != 3 {
		t.Errorf("edge deleted %d sessions, want 3", dels)
	}
	if u := l.p.UPFs(); !u[0].Active || u[0].Name != "central" {
		t.Errorf("active UPF after commit: %+v", u)
	}
	for _, s := range l.p.Sessions() {
		if len(s.Legs) != 1 || s.Legs[0].UPF != "central" || s.Legs[0].State != LegActive {
			t.Errorf("session %s legs after commit: %+v", s.ProxySEID, s.Legs)
		}
	}

	// The first report from central carries edge's final usage: 1000 + 5000.
	l.central.report(0x2000, 6)
	select {
	case m := <-l.smf.reqs:
		rr := m.(*message.SessionReportRequest)
		vm, _ := measurements(children(rr.UsageReport[0]))
		if rr.SEID() != 0xa1 || vm == nil || vm.TotalVolume != 6000 {
			t.Errorf("report at SMF: SEID %#x volume %+v, want 0xa1 and 6000", rr.SEID(), vm)
		}
		l.smf.sendRaw(message.NewSessionReportResponse(0, 0, ids[0], rr.Sequence(), 0, ie.NewCause(ie.CauseRequestAccepted)))
	case <-time.After(2 * time.Second):
		t.Fatal("report from the new active UPF did not reach the SMF")
	}
	<-l.central.reports
	// ...and only once.
	l.central.report(0x2000, 7)
	m := <-l.smf.reqs
	if vm, _ := measurements(children(m.(*message.SessionReportRequest).UsageReport[0])); vm.TotalVolume != 1000 {
		t.Errorf("second report volume %d, want 1000 (carry applied once)", vm.TotalVolume)
	}

	// New sessions now go to central.
	before, _, _ := l.central.count()
	l.establish(t, 0xa9, "10.100.17.9")
	if after, _, _ := l.central.count(); after != before+1 {
		t.Errorf("new session not established on central")
	}
}

func TestMigrateAbort(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := newLab(t, ctx)
	l.establish(t, 0xb1, "10.100.17.1")
	l.establish(t, 0xb2, "10.100.17.2")
	if _, err := l.p.Migrate("central", 0, 0); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "dual-write", func() bool { return l.phase() == PhaseDualWrite })
	if _, err := l.p.Commit(false); err != nil {
		t.Fatal(err) // commit then abort must fail; check abort path on a fresh migration below
	}
	if _, err := l.p.Abort(); err == nil {
		t.Error("abort after commit was accepted")
	}
	waitFor(t, "done", func() bool { return l.phase() == PhaseDone })

	// Migrate back and abort before commit: the copies on edge are removed.
	_, _, delsBefore := l.edge.count()
	if _, err := l.p.Migrate("edge", 0, 0); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "dual-write", func() bool { return l.phase() == PhaseDualWrite })
	if _, err := l.p.Abort(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "copies removed", func() bool { _, _, d := l.edge.count(); return d == delsBefore+2 })
	for _, s := range l.p.Sessions() {
		if len(s.Legs) != 1 || s.Legs[0].UPF != "central" {
			t.Errorf("legs after abort: %+v", s.Legs)
		}
	}
}

func TestFailoverToCopy(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := newLab(t, ctx)
	id := l.establish(t, 0xc1, "10.100.17.1")
	if _, err := l.p.Migrate("central", 0, 0); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "dual-write", func() bool { return l.phase() == PhaseDualWrite })

	l.edge.mu.Lock()
	l.edge.silent = true // edge dies before the commit
	l.edge.mu.Unlock()
	waitFor(t, "failover to central", func() bool {
		u := l.p.UPFs()
		return u[0].Name == "central" && u[0].Active
	})
	if st := l.p.MigrationStatus(); st.Phase != PhaseFailed {
		t.Errorf("migration phase %s, want failed", st.Phase)
	}
	ss := l.p.Sessions()
	if len(ss) != 1 || len(ss[0].Legs) != 1 || ss[0].Legs[0].UPF != "central" || ss[0].Legs[0].State != LegActive {
		t.Fatalf("after failover: %+v", ss)
	}
	// The SMF keeps its session and now hears from central.
	l.central.report(0x2000, 9)
	select {
	case m := <-l.smf.reqs:
		if m.SEID() != 0xc1 {
			t.Errorf("report SEID %#x", m.SEID())
		}
		l.smf.sendRaw(message.NewSessionReportResponse(0, 0, id, m.Sequence(), 0, ie.NewCause(ie.CauseRequestAccepted)))
	case <-time.After(2 * time.Second):
		t.Fatal("no report from central after failover")
	}
}

func TestLossWithoutCopy(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := newLab(t, ctx)
	l.establish(t, 0xd1, "10.100.17.1")
	hb := func() []byte {
		r := l.smf.do(message.NewHeartbeatRequest(l.smf.next(), ie.NewRecoveryTimeStamp(time.Now()), nil)).(*message.HeartbeatResponse)
		return r.RecoveryTimeStamp.Payload
	}
	before := hb()

	l.edge.mu.Lock()
	l.edge.silent = true
	l.edge.mu.Unlock()
	waitFor(t, "sessions dropped", func() bool { return len(l.p.Sessions()) == 0 })
	if after := hb(); string(after) == string(before) {
		t.Error("Recovery Time Stamp unchanged: the SMF would not learn that its sessions are gone")
	}
}

func TestCommonFeatures(t *testing.T) {
	p := &Proxy{upfs: map[string]*upfPeer{
		"a": {associated: true, assocIEs: []*ie.IE{ie.NewUPFunctionFeatures(0x05, 0x03)}},
		"b": {associated: true, assocIEs: []*ie.IE{ie.NewUPFunctionFeatures(0x01, 0x02)}},
		"c": {associated: false, assocIEs: nil},
	}}
	f := p.commonFeatures()
	if f == nil || f.Payload[0] != 0x01 || f.Payload[1] != 0x02 {
		t.Errorf("common features %x", f.Payload)
	}
}

func TestMigrateHTTP(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := newLab(t, ctx)
	l.establish(t, 0xe1, "10.100.17.1")
	srv := httptest.NewServer(l.p.Handler())
	defer srv.Close()
	post := func(path, body string) (int, map[string]any) {
		r, err := http.Post(srv.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var v map[string]any
		_ = json.NewDecoder(r.Body).Decode(&v)
		return r.StatusCode, v
	}
	if code, _ := post("/v1/migrate", `{}`); code != http.StatusBadRequest {
		t.Errorf("missing target: HTTP %d", code)
	}
	if code, v := post("/v1/migrate", `{"to": "nowhere"}`); code != http.StatusConflict || v["error"] == nil {
		t.Errorf("unknown target: HTTP %d %v", code, v)
	}
	if code, _ := post("/v1/migrate", `{"to": "central", "window": 4, "drain_ms": 100}`); code != http.StatusOK {
		t.Fatalf("migrate: HTTP %d", code)
	}
	waitFor(t, "dual-write", func() bool { return l.phase() == PhaseDualWrite })
	if code, v := post("/v1/migrate/commit", ``); code != http.StatusOK || v["phase"] != "draining" {
		t.Errorf("commit: HTTP %d %v", code, v)
	}
	waitFor(t, "done", func() bool { return l.phase() == PhaseDone })
	r, _ := http.Get(srv.URL + "/v1/migrate")
	var st MigrationStatus
	_ = json.NewDecoder(r.Body).Decode(&st)
	r.Body.Close()
	if st.Phase != PhaseDone || st.Replayed != 1 || st.ReplaySeconds <= 0 || st.DrainSeconds <= 0 {
		t.Errorf("status %+v", st)
	}
}
