package proxy

// Milestone 2: moving U17's sessions between UPFs without the SMF noticing.
//
//   Migrate(to)  replay every session from the journal onto `to` (explicit
//                F-TEIDs/UE IPs, as in a restoration), then keep both copies
//                in step (dual-write). Phase: replaying -> dual-write.
//   (transport cutover happens outside the proxy: set-role.sh takeover)
//   Commit()     make `to` the active UPF: its reports reach the SMF, new
//                sessions go there; the old copies are drained and deleted.
//                Phase: draining -> done.
//   Abort()      before Commit: delete the copies on `to`.
//
// Usage reports: the old UPF's final usage (from its Deletion Response, and any
// report it sends while draining) is carried over and added to the next report
// the new UPF sends for the same URR, so the SMF sees no gap in charging.
// This assumes each usage report carries the usage since the previous report.

import (
	"errors"
	"fmt"
	"net"
	"sort"
	"time"

	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"
)

const LegDraining LegState = "draining" // old copy after commit: no requests, reports carried over

type MigrationPhase string

const (
	PhaseReplaying MigrationPhase = "replaying"
	PhaseDualWrite MigrationPhase = "dual-write"
	PhaseDraining  MigrationPhase = "draining"
	PhaseDone      MigrationPhase = "done"
	PhaseAborted   MigrationPhase = "aborted"
	PhaseFailed    MigrationPhase = "failed"
)

type migration struct {
	from, to   string
	phase      MigrationPhase
	window     int
	drain      time.Duration
	pending    []uint64 // sessions still to replay
	inflight   int
	total      int
	replayed   int
	failures   map[uint64]string
	started    time.Time
	ready      time.Time
	committed  time.Time
	done       time.Time
	draining   int
	lastChange string
}

// MigrationStatus is what GET /v1/migrate returns.
type MigrationStatus struct {
	From          string            `json:"from"`
	To            string            `json:"to"`
	Phase         MigrationPhase    `json:"phase"`
	Sessions      int               `json:"sessions"`
	Replayed      int               `json:"replayed"`
	Pending       int               `json:"pending"`
	Failures      map[string]string `json:"failures,omitempty"`
	ReplaySeconds float64           `json:"replay_seconds,omitempty"`
	DrainSeconds  float64           `json:"drain_seconds,omitempty"`
	Started       time.Time         `json:"started"`
	Ready         *time.Time        `json:"ready,omitempty"`
	Committed     *time.Time        `json:"committed,omitempty"`
	Done          *time.Time        `json:"done,omitempty"`
	Note          string            `json:"note,omitempty"`
}

type queuedReq struct {
	src     *net.UDPAddr
	key     inKey
	r       *raw
	respTyp uint8
}

func (m *migration) active() bool {
	return m != nil && (m.phase == PhaseReplaying || m.phase == PhaseDualWrite || m.phase == PhaseDraining)
}

// ---------------------------------------------------------------- API

// Migrate starts replaying all sessions onto UPF `to`.
func (p *Proxy) Migrate(to string, window int, drain time.Duration) (MigrationStatus, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.mig.active() {
		return p.migStatus(), errors.New("a migration is already in progress")
	}
	t := p.upfs[to]
	if t == nil {
		return MigrationStatus{}, fmt.Errorf("unknown UPF %q", to)
	}
	if to == p.active {
		return MigrationStatus{}, fmt.Errorf("%s is already the active UPF", to)
	}
	if !t.associated {
		return MigrationStatus{}, fmt.Errorf("UPF %s is not associated", to)
	}
	if window <= 0 {
		window = 16
	}
	if drain <= 0 {
		drain = 500 * time.Millisecond
	}
	m := &migration{from: p.active, to: to, phase: PhaseReplaying, window: window, drain: drain,
		failures: map[uint64]string{}, started: time.Now()}
	for id, s := range p.sessions {
		if len(s.legs) > 0 {
			m.pending = append(m.pending, id)
		}
	}
	sort.Slice(m.pending, func(a, b int) bool { return m.pending[a] < m.pending[b] })
	m.total = len(m.pending)
	p.mig = m
	p.log.Printf("migration %s -> %s: replaying %d sessions (window %d)", m.from, m.to, m.total, window)
	p.migPump()
	return p.migStatus(), nil
}

// Commit makes the migration target the active UPF and drains the source.
// Call it after the transport has moved (set-role.sh takeover).
func (p *Proxy) Commit(force bool) (MigrationStatus, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.mig
	if m == nil || m.phase != PhaseDualWrite {
		return p.migStatus(), errors.New("no migration in dual-write phase")
	}
	if len(m.failures) > 0 && !force {
		return p.migStatus(), fmt.Errorf("%d sessions failed to replay; abort, or commit with force (they stay on %s)",
			len(m.failures), m.from)
	}
	m.phase, m.committed = PhaseDraining, time.Now()
	p.active = m.to
	for _, s := range p.sessions {
		dst, src := s.legs[m.to], s.legs[m.from]
		if dst == nil || dst.state != LegDualWrite {
			continue // failed replay (force): stays on the source
		}
		dst.state = LegActive
		if src != nil {
			src.state = LegDraining
		}
	}
	p.log.Printf("migration committed: %s is active; draining %s in %s", m.to, m.from, m.drain)
	time.AfterFunc(m.drain, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.migDrain(m)
	})
	return p.migStatus(), nil
}

// Abort removes the copies on the target. Only before Commit.
func (p *Proxy) Abort() (MigrationStatus, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.mig
	if m == nil || (m.phase != PhaseReplaying && m.phase != PhaseDualWrite) {
		return p.migStatus(), errors.New("nothing to abort (no migration before commit)")
	}
	m.phase, m.pending = PhaseAborted, nil
	m.done = time.Now()
	n := 0
	for _, s := range p.sessions {
		if l := s.legs[m.to]; l != nil {
			delete(s.legs, m.to)
			p.deleteLeg(s, l, nil)
			n++
		}
	}
	p.log.Printf("migration aborted: removed %d copies from %s", n, m.to)
	return p.migStatus(), nil
}

func (p *Proxy) MigrationStatus() MigrationStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.migStatus()
}

func (p *Proxy) migStatus() MigrationStatus {
	m := p.mig
	if m == nil {
		return MigrationStatus{Phase: "", Note: "no migration has run"}
	}
	st := MigrationStatus{From: m.from, To: m.to, Phase: m.phase, Sessions: m.total,
		Replayed: m.replayed, Pending: len(m.pending) + m.inflight, Started: m.started, Note: m.lastChange}
	if len(m.failures) > 0 {
		st.Failures = map[string]string{}
		for id, why := range m.failures {
			st.Failures[hex(id)] = why
		}
	}
	if !m.ready.IsZero() {
		t := m.ready
		st.Ready = &t
		st.ReplaySeconds = m.ready.Sub(m.started).Seconds()
	}
	if !m.committed.IsZero() {
		t := m.committed
		st.Committed = &t
	}
	if !m.done.IsZero() {
		t := m.done
		st.Done = &t
		if !m.committed.IsZero() {
			st.DrainSeconds = m.done.Sub(m.committed).Seconds()
		}
	}
	return st
}

// ---------------------------------------------------------------- replay

// migEnqueue adds a session created during the migration to the replay list.
func (p *Proxy) migEnqueue(id uint64) {
	m := p.mig
	if m == nil || (m.phase != PhaseReplaying && m.phase != PhaseDualWrite) {
		return
	}
	if m.phase == PhaseDualWrite {
		m.phase = PhaseReplaying // not ready again until this one is copied
	}
	m.pending = append(m.pending, id)
	m.total++
	p.migPump()
}

func (p *Proxy) migPump() {
	m := p.mig
	for m.phase == PhaseReplaying && m.inflight < m.window && len(m.pending) > 0 {
		id := m.pending[0]
		m.pending = m.pending[1:]
		s := p.sessions[id]
		if s == nil || len(s.legs) == 0 {
			m.total-- // deleted before its turn
			continue
		}
		m.inflight++
		p.replayOne(m, s)
	}
	if m.phase == PhaseReplaying && m.inflight == 0 && len(m.pending) == 0 {
		m.phase, m.ready = PhaseDualWrite, time.Now()
		p.log.Printf("migration %s -> %s: %d/%d sessions replayed in %.3fs, dual-write; failures: %d",
			m.from, m.to, m.replayed, m.total, m.ready.Sub(m.started).Seconds(), len(m.failures))
	}
}

func (p *Proxy) replayOne(m *migration, s *session) {
	t := p.upfs[m.to]
	s.replaying = true
	ies, unresolved := s.journal.ReplayEstablishment(p.nodeIE, newFSEID(s.proxySEID, p.cfg.NodeIP))
	finish := func(why string) {
		s.replaying = false
		m.inflight--
		if why == "" {
			m.replayed++
		} else {
			m.failures[s.proxySEID] = why
			p.log.Printf("migration: session %#x not replayed: %s", s.proxySEID, why)
		}
		p.releaseQueue(s)
		if p.mig == m {
			p.migPump()
		}
	}
	if len(unresolved) > 0 {
		finish(fmt.Sprintf("CHOOSE not resolved for PDRs %v", unresolved))
		return
	}
	req := &raw{Type: message.MsgTypeSessionEstablishmentRequest, HasSEID: true, IEs: ies}
	p.request(t.addr, req, func(ur *raw) {
		cause, _ := causeOf(ur.IEs)
		upfSEID, _, ok := fseidOf(ur.IEs)
		switch {
		case m.phase == PhaseAborted:
			if cause == ie.CauseRequestAccepted && ok {
				p.deleteLeg(s, &leg{upf: t, upfSEID: upfSEID}, nil) // arrived after abort
			}
			finish("aborted")
		case cause != ie.CauseRequestAccepted || !ok:
			finish(fmt.Sprintf("%s answered cause %d", t.name, cause))
		default:
			s.legs[t.name] = &leg{upf: t, upfSEID: upfSEID, state: LegDualWrite}
			finish("")
		}
	}, func() { finish(t.name + " did not answer") })
}

// releaseQueue processes SMF requests that waited for this session's replay.
func (p *Proxy) releaseQueue(s *session) {
	q := s.queue
	s.queue = nil
	for _, r := range q {
		p.fanOut(r.src, r.key, r.r, r.respTyp)
	}
}

// ---------------------------------------------------------------- drain

func (p *Proxy) migDrain(m *migration) {
	if p.mig != m || m.phase != PhaseDraining {
		return
	}
	for _, s := range p.sessions {
		l := s.legs[m.from]
		if l == nil || l.state != LegDraining {
			continue
		}
		delete(s.legs, m.from)
		m.draining++
		s := s
		p.deleteLeg(s, l, func(resp *raw) {
			if resp != nil {
				s.carryFrom(resp.IEs, ie.UsageReportWithinSessionDeletionResponse)
			}
			m.draining--
			if m.draining == 0 {
				p.migFinish(m)
			}
		})
	}
	if m.draining == 0 {
		p.migFinish(m)
	}
}

func (p *Proxy) migFinish(m *migration) {
	m.phase, m.done = PhaseDone, time.Now()
	p.log.Printf("migration %s -> %s done: drained in %.3fs", m.from, m.to, m.done.Sub(m.committed).Seconds())
}

// deleteLeg sends a Session Deletion to one leg; done (may be nil) gets the
// response, or nil on timeout.
func (p *Proxy) deleteLeg(s *session, l *leg, done func(*raw)) {
	if !l.upf.associated {
		if done != nil {
			done(nil)
		}
		return
	}
	req := &raw{Type: message.MsgTypeSessionDeletionRequest, HasSEID: true, SEID: l.upfSEID}
	p.request(l.upf.addr, req, func(r *raw) {
		if done != nil {
			done(r)
		}
	}, func() {
		p.log.Printf("session %#x: deletion on %s timed out", s.proxySEID, l.upf.name)
		if done != nil {
			done(nil)
		}
	})
}

// ---------------------------------------------------------------- usage carry-over

type usage struct {
	flags            uint8
	tvol, uvol, dvol uint64
	tpkt, upkt, dpkt uint64
	duration         time.Duration
	haveVol, haveDur bool
}

func (u *usage) add(vm *ie.VolumeMeasurementFields, d *time.Duration) {
	if vm != nil {
		u.haveVol = true
		u.flags |= vm.Flags
		u.tvol += vm.TotalVolume
		u.uvol += vm.UplinkVolume
		u.dvol += vm.DownlinkVolume
		u.tpkt += vm.TotalNumberOfPackets
		u.upkt += vm.UplinkNumberOfPackets
		u.dpkt += vm.DownlinkNumberOfPackets
	}
	if d != nil {
		u.haveDur = true
		u.duration += *d
	}
}

func measurements(kids []*ie.IE) (*ie.VolumeMeasurementFields, *time.Duration) {
	var vm *ie.VolumeMeasurementFields
	var dur *time.Duration
	if v := findIE(kids, ie.VolumeMeasurement); v != nil {
		if f, err := v.VolumeMeasurement(); err == nil {
			vm = f
		}
	}
	if d := findIE(kids, ie.DurationMeasurement); d != nil {
		if x, err := d.DurationMeasurement(); err == nil {
			dur = &x
		}
	}
	return vm, dur
}

// carryFrom stores the usage in reports of type t from an old copy.
func (s *session) carryFrom(ies []*ie.IE, t uint16) {
	for _, ur := range findAll(ies, t) {
		kids := children(ur)
		id, ok := idOf(kids, ie.URRID)
		if !ok {
			continue
		}
		if s.carry == nil {
			s.carry = map[uint32]*usage{}
		}
		c := s.carry[id]
		if c == nil {
			c = &usage{}
			s.carry[id] = c
		}
		c.add(measurements(kids))
	}
}

// applyCarry adds carried-over usage to the reports of type t in ies (from the
// active copy) and, when final is set, appends reports for URRs that still have
// carried usage. It returns the new IE list.
func (s *session) applyCarry(ies []*ie.IE, t uint16, final bool) []*ie.IE {
	if len(s.carry) == 0 {
		return ies
	}
	out := make([]*ie.IE, 0, len(ies))
	for _, i := range ies {
		if i.Type != t {
			out = append(out, i)
			continue
		}
		kids := children(i)
		id, ok := idOf(kids, ie.URRID)
		c := s.carry[id]
		if !ok || c == nil {
			out = append(out, i)
			continue
		}
		total := *c
		total.add(measurements(kids))
		kids = withMeasurements(kids, &total)
		out = append(out, grouped(t, kids))
		delete(s.carry, id)
	}
	if final {
		for _, id := range sortedKeys(s.carry) {
			c := s.carry[id]
			kids := []*ie.IE{ie.NewURRID(id), ie.NewURSEQN(0), ie.NewUsageReportTrigger(0x00, 0x08)} // TERMR
			out = append(out, grouped(t, withMeasurements(kids, c)))
		}
		s.carry = nil
	}
	return out
}

func withMeasurements(kids []*ie.IE, u *usage) []*ie.IE {
	if u.haveVol {
		kids = replaceIE(kids, ie.VolumeMeasurement,
			ie.NewVolumeMeasurement(u.flags, u.tvol, u.uvol, u.dvol, u.tpkt, u.upkt, u.dpkt))
	}
	if u.haveDur {
		kids = replaceIE(kids, ie.DurationMeasurement, ie.NewDurationMeasurement(u.duration))
	}
	return kids
}

// ---------------------------------------------------------------- UPF loss

// failover handles the loss of UPF u. A session whose active copy was on u
// moves to its dual-write copy if it has one. If any session has no copy
// elsewhere, the SMF must learn that state was lost: the proxy restarts its
// own Recovery Time Stamp (the SMF sees a UPF restart on its next heartbeat,
// TS 23.527 4.3) and drops every session.
func (p *Proxy) failover(u *upfPeer) {
	var lost, moved int
	newActive := ""
	for _, s := range p.sessions {
		l := s.legs[u.name]
		if l == nil {
			continue
		}
		delete(s.legs, u.name)
		if l.state != LegActive {
			continue
		}
		var spare *leg
		for _, o := range s.legs {
			if o.state == LegDualWrite && o.upf.associated {
				spare = o
			}
		}
		if spare == nil {
			lost++
			continue
		}
		spare.state = LegActive
		newActive = spare.upf.name
		moved++
	}
	if m := p.mig; m.active() && (u.name == m.to || u.name == m.from) {
		m.phase, m.done = PhaseFailed, time.Now()
		m.lastChange = "UPF " + u.name + " lost during migration"
	}
	if lost > 0 {
		p.rts = time.Now()
		for id, s := range p.sessions {
			for _, l := range s.legs {
				p.deleteLeg(s, l, nil)
			}
			delete(p.sessions, id)
		}
		p.log.Printf("UPF %s lost with %d sessions and no copies: new Recovery Time Stamp, all sessions dropped", u.name, lost)
		return
	}
	if moved > 0 {
		p.active = newActive
		p.log.Printf("UPF %s lost: %d sessions failed over to %s", u.name, moved, newActive)
	}
}

// ---------------------------------------------------------------- features

// commonFeatures returns the UP Function Features every associated UPF
// supports (bitwise AND), or nil if none reported any.
func (p *Proxy) commonFeatures() *ie.IE {
	var acc []byte
	for _, u := range p.upfs {
		if !u.associated {
			continue
		}
		f := findIE(u.assocIEs, ie.UPFunctionFeatures)
		if f == nil {
			return ie.NewUPFunctionFeatures(0x00, 0x00) // a UPF that announces nothing supports nothing optional
		}
		if acc == nil {
			acc = append([]byte(nil), f.Payload...)
			continue
		}
		if len(f.Payload) < len(acc) {
			acc = acc[:len(f.Payload)]
		}
		for i := range acc {
			acc[i] &= f.Payload[i]
		}
	}
	if acc == nil {
		return nil
	}
	return ie.New(ie.UPFunctionFeatures, acc)
}
