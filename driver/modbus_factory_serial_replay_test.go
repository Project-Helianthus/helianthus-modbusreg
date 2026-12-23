package driver

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	replayException = "exception"
	replayFault     = "transport_fault"
)

// serialReplay is a serial port whose device answers from recorded replies.
// Like the production endpoint, a line with a transport fault refuses every
// read until it recovers.
type serialReplay struct {
	instance string
	first    uint16
	table    modbus.LogicalTable
	// With a gate, the read that starts a cycle waits for a permit. arrived
	// receives one value for each such read.
	gate    chan struct{}
	arrived chan struct{}

	mu           sync.Mutex
	replies      func(offset, quantity uint16) []uint16
	next         string
	recoverFails bool
	openFails    int
	starts       []time.Time
	reads        int
	opens        int
	recovers     int
	closes       int
}

func newSerialReplay(family serialCycleFamily, gated bool) *serialReplay {
	port := &serialReplay{instance: family.config().Instance, first: family.first, table: family.table,
		arrived: make(chan struct{}, 1024)}
	if gated {
		port.gate = make(chan struct{}, 1)
		port.gate <- struct{}{} // the start of the instance
	}
	return port
}

func (p *serialReplay) set(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

type replayCounts struct{ reads, opens, recovers, closes int }

func (p *serialReplay) counts() replayCounts {
	p.mu.Lock()
	defer p.mu.Unlock()
	return replayCounts{p.reads, p.opens, p.recovers, p.closes}
}

func (p *serialReplay) cycleStarts() []time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.starts)
}

func (p *serialReplay) await(t *testing.T) {
	t.Helper()
	select {
	case <-p.arrived:
	case <-managedStepContext(t).Done():
		t.Fatalf("no read cycle started: %+v", p.counts())
	}
}

// drain forgets the cycles that have started.
func (p *serialReplay) drain() {
	for {
		select {
		case <-p.arrived:
		default:
			return
		}
	}
}

// step lets the waiting cycle run with the outcome of its first read and
// returns when the following cycle waits, so that the released one has ended.
func (p *serialReplay) step(t *testing.T, outcome string) {
	t.Helper()
	p.set(func() { p.next = outcome })
	p.gate <- struct{}{}
	p.await(t)
}

func (p *serialReplay) open(config modbus.RTUProductionConfig) (growattEndpoint, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opens++
	if p.openFails > 0 {
		p.openFails--
		return nil, absentSerialPort()
	}
	return &replayLine{port: p, admission: config.Admission, opened: time.Now(), generation: 1}, nil
}

type replayLine struct {
	port       *serialReplay
	admission  modbus.RTUReadAdmission
	opened     time.Time
	generation uint64
	requests   uint64
	faulted    bool
	closed     bool
}

func (l *replayLine) Read(ctx context.Context, unit byte, request modbus.ReadRegistersRequest) (modbus.ReadRegistersResponse, modbus.RTUReadEvidence, error) {
	p := l.port
	offset, quantity := request.Offset(), request.Quantity()
	evidence := modbus.RTUReadEvidence{Endpoint: p.instance, UnitID: unit, Function: request.Function(), Offset: offset, Quantity: quantity}
	if offset == p.first {
		select {
		case p.arrived <- struct{}{}:
		default:
		}
		if p.gate != nil {
			select {
			case <-p.gate:
			case <-ctx.Done():
				p.set(func() { l.faulted = true })
				evidence.TerminalOutcome = replayFault
				return modbus.ReadRegistersResponse{}, evidence, ctx.Err()
			}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if l.closed || l.faulted {
		return modbus.ReadRegistersResponse{}, modbus.RTUReadEvidence{}, errors.New("the fixture line accepts no read")
	}
	evidence.Generation = l.generation
	if !l.admission.AdmitRTURead(modbus.RTUReadAdmissionRequest{Endpoint: p.instance, UnitID: unit, Generation: l.generation,
		Function: request.Function(), Offset: offset, Quantity: quantity}) {
		return modbus.ReadRegistersResponse{}, modbus.RTUReadEvidence{}, errors.New("the fixture line rejected the read")
	}
	p.reads++
	l.requests++
	evidence.RequestID, evidence.RequestADU = l.requests, sunSpecRTURequest(offset, quantity)
	if offset == p.first {
		p.starts = append(p.starts, time.Now())
		outcome := p.next
		p.next = ""
		switch outcome {
		case replayException:
			evidence.TerminalOutcome = outcome
			return modbus.ReadRegistersResponse{}, evidence, errors.New("synthetic device exception")
		case replayFault:
			l.faulted = true
			evidence.TerminalOutcome = outcome
			return modbus.ReadRegistersResponse{}, evidence, context.DeadlineExceeded
		}
	}
	words := p.replies(offset, quantity)
	if len(words) != int(quantity) {
		return modbus.ReadRegistersResponse{}, evidence, errors.New("the fixture has no such window")
	}
	evidence.Words, evidence.ResponseADU = words, sunSpecRTUResponse(unit, words)
	evidence.ReceivedAt, evidence.ReceiptWall = time.Since(l.opened), time.Now()
	evidence.SentAt, evidence.ClockEpoch = evidence.ReceivedAt, "system-monotonic-v1"
	evidence.IntegrityValid, evidence.Current, evidence.TerminalOutcome = true, true, "success"
	return modbus.ReadRegistersResponse{Words: words, Provenance: modbus.ReadProvenance{
		Function: request.Function(), Table: p.table, Offset: offset, Quantity: quantity,
	}}, evidence, nil
}

func (l *replayLine) Recover(context.Context) error {
	l.port.mu.Lock()
	defer l.port.mu.Unlock()
	l.port.recovers++
	if l.port.recoverFails {
		return errors.New("synthetic recovery failure")
	}
	l.faulted = false
	l.generation++
	return nil
}

func (l *replayLine) Close() error {
	l.port.mu.Lock()
	defer l.port.mu.Unlock()
	l.port.closes++
	l.closed = true
	return nil
}

// serialCycleNative keeps the native members and methods the instance registers
// on the host.
type serialCycleNative struct {
	semdriver.NativeRegistry
	mu            sync.Mutex
	readers       map[semdriver.MemberID]semdriver.NativeReader
	methods       map[semdriver.MemberID]semdriver.NativeMethod
	registrations int
}

func (n *serialCycleNative) ReadMember(node semdriver.NodeRef, spec semdriver.MemberSpec, read semdriver.NativeReader) error {
	n.mu.Lock()
	n.readers[spec.Local] = read
	n.registrations++
	n.mu.Unlock()
	return n.NativeRegistry.ReadMember(node, spec, read)
}

func (n *serialCycleNative) Method(node semdriver.NodeRef, spec semdriver.MethodSpec, call semdriver.NativeMethod) error {
	n.mu.Lock()
	n.methods[spec.Local] = call
	n.mu.Unlock()
	return n.NativeRegistry.Method(node, spec, call)
}

type serialCycleSession struct {
	semdriver.ResourceIdentitySession
	native *serialCycleNative
}

func (s serialCycleSession) Native() semdriver.NativeRegistry { return s.native }

type serialCycleHostFactory struct {
	*Factory
	port    *serialReplay
	native  *serialCycleNative
	started chan startObservation
}

func (f serialCycleHostFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	switch built := instance.(type) {
	case *growattInstance:
		built.open = f.port.open
	case *protocolIIInstance:
		built.open = f.port.open
	case *sunSpecRTUInstance:
		built.open = func(config modbus.RTUProductionConfig) (sunSpecRTUEndpoint, error) { return f.port.open(config) }
	default:
		return nil, errors.New("not a serial instance")
	}
	return serialCycleHostInstance{Instance: instance, factory: f}, nil
}

type serialCycleHostInstance struct {
	semdriver.Instance
	factory serialCycleHostFactory
}

func (i serialCycleHostInstance) Start(ctx context.Context, session semdriver.Session) error {
	i.factory.native.NativeRegistry = session.Native()
	wrapped := serialCycleSession{ResourceIdentitySession: session.(semdriver.ResourceIdentitySession), native: i.factory.native}
	err := i.Instance.Start(ctx, wrapped)
	i.factory.started <- startObservation{session: session, instance: i.Instance, err: err}
	return err
}
