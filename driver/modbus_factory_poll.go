package driver

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// retainedNative keeps a generation's diagnostic registrations stable as the
// owner produces newer observations. Registration is serialized by the
// acquisition worker. Readers only access the latest detached callback.
type retainedNative struct {
	semdriver.NativeRegistry
	nodes   map[nativeNodeKey]nativeNode
	readers map[nativeReaderKey]*retainedReader
}

type nativeNodeKey struct {
	parent semdriver.NodeRef
	local  semdriver.NodeID
}

type nativeNode struct {
	ref  semdriver.NodeRef
	spec semdriver.NodeSpec
}

type nativeReaderKey struct {
	node  semdriver.NodeRef
	local semdriver.MemberID
}

type retainedReader struct {
	spec semdriver.MemberSpec
	read atomic.Pointer[semdriver.NativeReader]
}

func (r *retainedNative) Node(spec semdriver.NodeSpec) (semdriver.NodeRef, error) {
	parent := r.Root()
	if spec.Parent != nil {
		parent = *spec.Parent
	}
	key := nativeNodeKey{parent: parent, local: spec.Local}
	if prior, exists := r.nodes[key]; exists {
		if !reflect.DeepEqual(prior.spec, spec) {
			return semdriver.NodeRef{}, errors.New("native observation changed its registered node")
		}
		return prior.ref, nil
	}
	ref, err := r.NativeRegistry.Node(spec)
	if err != nil {
		return semdriver.NodeRef{}, err
	}
	r.nodes[key] = nativeNode{ref: ref, spec: spec}
	return ref, nil
}

func (r *retainedNative) ReadMember(node semdriver.NodeRef, spec semdriver.MemberSpec, read semdriver.NativeReader) error {
	key := nativeReaderKey{node: node, local: spec.Local}
	if prior, exists := r.readers[key]; exists {
		if !reflect.DeepEqual(prior.spec, spec) {
			return errors.New("native observation changed its registered member")
		}
		prior.read.Store(&read)
		return nil
	}
	entry := &retainedReader{spec: spec}
	entry.read.Store(&read)
	if err := r.NativeRegistry.ReadMember(node, spec, func(ctx context.Context) ([]byte, error) {
		return (*entry.read.Load())(ctx)
	}); err != nil {
		return err
	}
	r.readers[key] = entry
	return nil
}

type retainedNativeSession struct {
	semdriver.Session
	native retainedNative
}

func newRetainedNativeSession(session semdriver.Session) *retainedNativeSession {
	return &retainedNativeSession{Session: session, native: retainedNative{
		NativeRegistry: session.Native(), nodes: make(map[nativeNodeKey]nativeNode),
		readers: make(map[nativeReaderKey]*retainedReader),
	}}
}

func (s *retainedNativeSession) Native() semdriver.NativeRegistry { return &s.native }

type tcpPoll struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func startTCPPoll(period time.Duration, first time.Time, fenced *atomic.Bool, providerReady func() time.Time, refresh func(context.Context)) *tcpPoll {
	if period <= 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	poll := &tcpPoll{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(poll.done)
		for started := first; !fenced.Load(); {
			next := started.Add(period)
			if providerReady != nil {
				if ready := providerReady(); ready.After(next) {
					next = ready
				}
				if next.Before(time.Now()) {
					next = time.Now().Add(period)
				}
			}
			if waitProviderCadence(ctx, time.Until(next)) != nil || fenced.Load() {
				return
			}
			started = time.Now()
			refresh(ctx)
		}
	}()
	return poll
}

func (p *tcpPoll) stop(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.cancel()
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// serialDefaultCycle is the read cycle of a serial family whose options name
// none.
const serialDefaultCycle = 30 * time.Second

// serialPacing is the pacing operand of a serial family.
type serialPacing struct {
	Cycle time.Duration `json:"cycle"`
}

// period is the time between the starts of two read cycles. An absent cycle and
// a cycle of zero both take the default.
func (p serialPacing) period() time.Duration {
	if p.Cycle == 0 {
		return serialDefaultCycle
	}
	return p.Cycle
}

// serialLine is the RTU line of one serial instance. Its owner serializes its
// use.
type serialLine struct {
	name     string
	dial     func() (growattEndpoint, error)
	endpoint growattEndpoint
	faulted  bool
	opens    uint64
	closeErr error
}

// openPort opens the port. A failed open can return a nil endpoint inside a
// non-nil interface, so only the endpoint of a successful one is kept.
func (l *serialLine) openPort() error {
	endpoint, err := l.dial()
	if err != nil {
		return portError(l.name, err)
	}
	l.endpoint, l.faulted = endpoint, false
	l.opens++
	return nil
}

func (l *serialLine) closePort() error {
	if l.endpoint != nil {
		l.closeErr = portError(l.name, l.endpoint.Close())
		l.endpoint = nil
	}
	return l.closeErr
}

// ready makes the line usable for a read cycle. After a transport fault the
// endpoint recovers. One that cannot recover accepts no further attempt, so it
// is closed and the port is opened anew.
func (l *serialLine) ready(ctx context.Context) error {
	if l.faulted && l.endpoint != nil {
		if l.endpoint.Recover(ctx) == nil {
			l.faulted = false
			return nil
		}
		if err := l.closePort(); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if l.endpoint == nil {
		return l.openPort()
	}
	return nil
}

// read performs one exchange and notes a transport fault, which retires the
// endpoint's generation.
func (l *serialLine) read(ctx context.Context, unit byte, request modbus.ReadRegistersRequest) (modbus.ReadRegistersResponse, modbus.RTUReadEvidence, error) {
	response, evidence, err := l.endpoint.Read(ctx, unit, request)
	if err != nil && (evidence.TerminalOutcome == "transport_fault" || evidence.TerminalOutcome == "write_fault") {
		l.faulted = true
	}
	// The receipt clock starts when the port opens. A port opened anew has its
	// own clock.
	if l.opens > 1 && evidence.ClockEpoch != "" {
		evidence.ClockEpoch = fmt.Sprintf("%s.open-%d", evidence.ClockEpoch, l.opens)
	}
	return response, evidence, err
}

// portError names the endpoint of a path error in place of its device path.
func portError(name string, err error) error {
	var pathError *fs.PathError
	if errors.As(err, &pathError) {
		return fmt.Errorf("%s %s endpoint: %w", pathError.Op, name, pathError.Err)
	}
	return err
}

// serialInstance is what the serial families share: the line, the read cycle
// and their end. mu serializes every use of the line.
type serialInstance struct {
	fenced  atomic.Bool
	running atomic.Pointer[context.CancelFunc]
	poll    atomic.Pointer[tcpPoll]
	mu      sync.Mutex
	serialLine
}

// run performs one read of the device, on a line that it opens again after a
// transport fault. The caller holds mu. FenceWithdrawal cancels the read.
func (s *serialInstance) run(ctx context.Context, read func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.running.Store(&cancel)
	defer s.running.Store(nil)
	if s.fenced.Load() {
		return context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.ready(ctx); err != nil {
		return err
	}
	return read(ctx)
}

// every starts the read cycle. A failed cycle publishes nothing, so the values
// of the former one age under their freshness policy until a cycle succeeds.
func (s *serialInstance) every(period time.Duration, first time.Time, read func(context.Context) error) {
	s.poll.Store(startTCPPoll(period, first, &s.fenced, nil, func(ctx context.Context) {
		s.mu.Lock()
		defer s.mu.Unlock()
		_ = s.run(ctx, read)
	}))
}

// FenceWithdrawal refuses every further read and cancels the one that runs.
func (s *serialInstance) FenceWithdrawal() {
	s.fenced.Store(true)
	if cancel := s.running.Load(); cancel != nil {
		(*cancel)()
	}
}

// Stop ends the read cycle and closes the port.
func (s *serialInstance) Stop(ctx context.Context) semdriver.CloseReport {
	s.FenceWithdrawal()
	// A cycle takes mu, so it ends before Stop takes it.
	if err := s.poll.Load().stop(ctx); err != nil {
		return semdriver.CloseReport{Err: err}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.closePort()
	return semdriver.CloseReport{Confirmed: err == nil, Err: err}
}
