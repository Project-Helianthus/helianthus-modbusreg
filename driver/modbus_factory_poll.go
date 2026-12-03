package driver

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"time"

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
