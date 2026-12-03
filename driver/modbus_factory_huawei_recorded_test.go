package driver

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"

	"io"
	"net"
	"os"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type huaweiReplayWire struct {
	Input struct {
		Label        string
		AllowedUnits []uint8 `json:"allowed_units"`
	}
	Acquisitions []struct {
		Answered bool
		PDU      string `json:"response_pdu_hex"`
	}
	Sends []struct {
		Unit byte
		Step string
		PDU  string `json:"pdu_hex"`
	}
	PublicChildQuality     map[uint8]map[string]semreg.Quality `json:"public_child_quality"`
	IdentificationMapping  []huaweiReplayMapping               `json:"identification_mapping"`
	TimeoutOutcome         huaweiReplayCycleOutcome            `json:"timeout_outcome"`
	TimeoutChildDifference *huaweiReplayChildDifference        `json:"timeout_child_difference"`
}

type huaweiReplayPeer struct {
	mu         sync.Mutex
	baseline   huaweiReplayWire
	consumed   int
	difference error
	extra      map[string]bool
	companion  map[string][]byte
}

func TestHuaweiRecordedTimeoutSessions(t *testing.T) {
	for _, family := range []string{"dongle-tcp", "logger-tcp"} {
		t.Run(family, func(t *testing.T) {
			peer := loadHuaweiReplayPeer(t, family)
			ctx, cancel := context.WithTimeout(context.Background(), 110*time.Second)
			defer cancel()
			listener := mixedReplayListener(t)
			go func() {
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					peer.serve(conn)
					_ = conn.Close()
				}
			}()
			cfg := dongleReplayConfig(mixedReplayTransport(t, listener))
			var options tcpOptions
			if err := json.Unmarshal(cfg.Options, &options); err != nil {
				t.Fatal(err)
			}
			options.Label = peer.baseline.Input.Label
			options.Pacing = &tcpPacing{Cycle: time.Second, BackoffFloor: time.Second, BackoffCeiling: 30 * time.Second}
			options.HuaweiStorage = nil
			options.Units = peer.baseline.Input.AllowedUnits
			if family == "logger-tcp" {
				options.Family = "huawei.smartlogger"
			}
			encodedOptions, err := json.Marshal(options)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Options = encodedOptions

			clock := &huaweiReplayClock{origin: time.Now()}
			trigger := make(chan struct{})
			injected := make(chan huawei.ProviderCycle, 1)
			waiting := make(chan struct{}, 1)
			ended := make(chan huawei.ProviderCycle, 4)
			var instance *huaweiInstance
			factory := huaweiReplayHostFactory{Factory: new(Factory), ready: make(chan semdriver.Session, 1)}
			ref := life.Ref{Driver: modbusKind, Instance: semdriver.InstanceKey(cfg.Instance)}
			providerConfig := huawei.ProviderConfig{Source: options.Label, AllowedUnits: options.Units, Clock: clock.Now, Wait: func(ctx context.Context, gap time.Duration) error { clock.advance(gap); return ctx.Err() }}
			factory.setup = func(h *huaweiInstance) error {
				instance = h
				var native huaweiReplayTimedProvider
				var err error
				if family == "logger-tcp" {
					native, err = huawei.NewSmartLoggerReadOnlyProvider(providerConfig)
				} else {
					native, err = huawei.NewSDongleReadOnlyProvider(providerConfig)
				}
				if err != nil {
					return err
				}
				h.provider = &huaweiReplayGatedProvider{huaweiReplayTimedProvider: native, trigger: trigger, ended: ended, injected: injected, waiting: waiting}
				return nil
			}
			host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(), Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: ref.Instance, Enabled: true, Config: cfg}}}, runtime.HostOptions{}, factory)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := host.Close(context.Background()); err != nil {
					t.Error(err)
				}
			}()
			if err := host.Start(ctx); err != nil {
				t.Fatal(err)
			}
			if err := host.WaitInitial(ctx); err != nil {
				t.Fatal(err)
			}
			status, _ := host.Snapshot(ref)
			t.Logf("init: %+v", status)
			var session semdriver.Session
			select {
			case session = <-factory.ready:
			case <-ctx.Done():
				status, _ := host.Snapshot(ref)
				peer.mu.Lock()
				defer peer.mu.Unlock()
				t.Fatalf("managed endpoints unavailable: %+v (%d/%d, %v)", status, peer.consumed, len(peer.baseline.Sends), peer.difference)
			}
			initialCycle := <-ended
			initial, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
			if err != nil {
				t.Fatal(err)
			}
			prior := make(map[semreg.CandidateID]semreg.FactCandidate)
			for _, snap := range initial.Snapshots {
				for _, fact := range snap.Facts {
					for _, c := range fact.Candidates {
						prior[c.CandidateID] = c
					}
				}
			}
			refreshes := 1
			if family == "dongle-tcp" {
				refreshes = 2
			}
			var cut semdriver.SemanticCut
			var timeoutCycle huawei.ProviderCycle
			for n := 0; n < refreshes; n++ {
				awaitHuaweiReplayPoll(t, ctx, waiting)
				ready := instance.provider.(*huaweiReplayGatedProvider).huaweiReplayTimedProvider.NextRefreshAt()
				if gap := ready.Sub(clock.Now()); gap > 0 {
					clock.advance(gap)
				}
				select {
				case trigger <- struct{}{}:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				select {
				case c := <-ended:
					t.Logf("%s refresh %d: outcome=%s reason=%s children=%v", family, n+1, c.Outcome, c.Reason, huaweiReplayChildEvidence(c))
					if n+1 == refreshes {
						timeoutCycle = c
						assertHuaweiReplayCycleOutcome(t, peer.baseline.TimeoutOutcome, peer.baseline.TimeoutChildDifference, c)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				for {
					cut, err = session.SemanticInput().Capture(ctx, semdriver.Filter{})
					if err != nil {
						t.Fatal(err)
					}
					next := make(map[semreg.CandidateID]semreg.FactCandidate)
					advanced := false
					for _, snap := range cut.Snapshots {
						for _, fact := range snap.Facts {
							for _, c := range fact.Candidates {
								next[c.CandidateID] = c
								if old, ok := prior[c.CandidateID]; ok && c.Revision != old.Revision {
									advanced = true
								}
							}
						}
					}
					if advanced {
						if n+1 < refreshes {
							prior = next
						}
						break
					}
					peer.mu.Lock()
					difference := peer.difference
					peer.mu.Unlock()
					if difference != nil {
						t.Fatalf("first timeout-path wire difference: %v", difference)
					}
					select {
					case <-ctx.Done():
						t.Fatal("no publication after refresh")
					case <-time.After(10 * time.Millisecond):
					}
				}
			}
			for _, mapping := range peer.baseline.IdentificationMapping {
				quality := peer.baseline.PublicChildQuality[mapping.Unit]
				assertHuaweiReplayMapping(t, "identification", initial, mapping, quality["identification"])
				assertHuaweiReplayMapping(t, "child-timeout", cut, mapping, quality["child-timeout"])
			}
			assertHuaweiReplayReceipts(t, family, cut, prior)
			assertHuaweiReplayWire(t, peer)
			if family == "logger-tcp" {
				assertHuaweiReplayIdentityTransitions(t, ctx, session, initial, initialCycle, timeoutCycle, trigger, injected, waiting, ended)
			}
		})
	}
}

func assertHuaweiReplayWire(t *testing.T, peer *huaweiReplayPeer) {
	t.Helper()
	peer.mu.Lock()
	defer peer.mu.Unlock()
	for request, observed := range peer.extra {
		if !observed {
			t.Errorf("expected companion refusal was not exercised: %s", request)
		}
	}
	if peer.difference != nil || peer.consumed != len(peer.baseline.Sends) {
		t.Fatalf("actual startup matched %d/%d exchanges, wire=%v", peer.consumed, len(peer.baseline.Sends), peer.difference)
	}
	t.Logf("%d exact donor request/response PDUs", peer.consumed)
}

func loadHuaweiReplayPeer(t *testing.T, family string) *huaweiReplayPeer {
	t.Helper()
	raw, err := os.ReadFile("replay/testdata/" + family + ".json")
	if err != nil {
		t.Fatal(err)
	}
	peer := &huaweiReplayPeer{companion: map[string][]byte{
		"1/039cbe0002": {3, 4, 0, 0, 0x13, 0x88}, "2/039cbe0002": {3, 4, 0, 0, 0x13, 0x88},
		"1/03b9380002": {3, 4, 0, 0, 0x13, 0x88}, "2/03b9380002": {3, 4, 0, 0, 0x13, 0x88},
	}, extra: map[string]bool{}}
	if err := json.Unmarshal(raw, &peer.baseline); err != nil {
		t.Fatal(err)
	}
	if family == "logger-tcp" {
		peer.extra["0/039e490006"] = false
		peer.extra["0/039e700004"] = false
		// These two companion replies come from the registry's loggerMeterReplies fixture.
		peer.companion["11/037e040021"] = huaweiReplayWords(33, 0x8000, 101, 0, 23001, 0, 23002,
			11, 12, 13, 14, 15, 16, 0xffff, 0xff85, 0, 124, 0, 125, 0xffff, 0xfb2e, 17, 18, 19, 20, 0xff06)
		peer.companion["11/037e4f001e"] = huaweiReplayWords(30, 0, 1011, 0xffff, 0xf80a, 0, 3033, 1, 2, 3, 4,
			21, 22, 23, 24, 0xfffe, 0x1234, 0x5678, 0x9abc, 25, 26, 27, 28, 0, 0, 9, 29)
	}
	if family == "dongle-tcp" {
		peer.extra["100/03927a0008"] = false
		peer.extra["100/03928c0002"] = false
		for _, group := range [][2]uint16{{37100, 1}, {37101, 24}, {37125, 1}, {37126, 13}} {
			key := fmt.Sprintf("1/03%04x%04x", group[0], group[1])
			wordBytes := group[1] * 2
			peer.companion[key] = append([]byte{3, byte(wordBytes)}, make([]byte, wordBytes)...)
		}

		peer.extra["1/0390880005"] = false
		peer.extra["1/03908e0005"] = false
		peer.extra["1/0390960005"] = false
		peer.extra["1/03909d0002"] = false
		peer.extra["1/0390a10001"] = false
		peer.extra["1/0390b60004"] = false
		peer.extra["1/0390ca0004"] = false
		peer.extra["1/03936d0001"] = false
		peer.extra["1/03936f0002"] = false
		peer.extra["1/039372000b"] = false
		peer.extra["1/03937e0003"] = false
		peer.extra["1/0393820005"] = false
		peer.extra["1/0393940008"] = false
		peer.extra["1/0394200006"] = false
		peer.extra["1/0395540002"] = false
		peer.extra["1/0395590004"] = false
		peer.extra["1/03955e0004"] = false
		peer.extra["1/03957e0002"] = false
		peer.extra["1/0395830004"] = false
		peer.extra["1/0395880004"] = false
		peer.extra["1/0395a80002"] = false
		peer.extra["1/0395ad0004"] = false
		peer.extra["1/0395b20004"] = false
		peer.extra["1/0395d20002"] = false
		peer.extra["1/0395d70004"] = false
		peer.extra["1/0395dc0004"] = false
		peer.extra["1/0395fc0002"] = false
		peer.extra["1/0396010004"] = false
		peer.extra["1/0396060004"] = false
		peer.extra["1/0396260002"] = false
		peer.extra["1/03962b0004"] = false
		peer.extra["1/0396300004"] = false
		peer.extra["1/0396340002"] = false
		peer.extra["1/0396360002"] = false
		peer.extra["1/0396380002"] = false
		peer.extra["1/03963a0002"] = false
		peer.extra["1/03963c0002"] = false
		peer.extra["1/03963e0002"] = false
	}
	return peer
}

func assertHuaweiReplayReceipts(t *testing.T, family string, cut semdriver.SemanticCut, prior map[semreg.CandidateID]semreg.FactCandidate) {
	t.Helper()
	retained := 0
	fresh := 0
	for _, snapshot := range cut.Snapshots {
		for _, f := range snapshot.Facts {
			for _, c := range f.Candidates {
				old, ok := prior[c.CandidateID]
				if !ok {
					continue
				}
				if huaweiPVRetained(c) {
					if c.Times.ReceivedAt != old.Times.ReceivedAt || c.Times.ReceiptMonotonic != old.Times.ReceiptMonotonic {
						t.Fatalf("retained %s receipt advanced: before %v after %v", f.Key.FactID, old.Times, c.Times)
					}
					if !reflect.DeepEqual(c.Value, old.Value) || !reflect.DeepEqual(c.Evidence, old.Evidence) || !reflect.DeepEqual(c.Origin.Evidence, old.Origin.Evidence) {
						t.Fatalf("retained %s value or evidence changed", f.Key.FactID)
					}
					retained++
				} else if c.Times.ReceivedAt != old.Times.ReceivedAt {
					fresh++
				}
			}
		}
	}
	t.Logf("%d retained candidates keep original receipts, %d healthy sibling candidates received new observations", retained, fresh)
	wantRetained, wantFresh := 20, 20
	if family == "dongle-tcp" {
		wantRetained, wantFresh = 11, 0
	}
	if retained != wantRetained || fresh != wantFresh {
		t.Fatalf("unexpected retained=%d healthy=%d", retained, fresh)
	}
}

func (p *huaweiReplayPeer) serve(peer net.Conn) {
	for {
		var header [7]byte
		if _, err := io.ReadFull(peer, header[:]); err != nil {
			return
		}
		length := int(binary.BigEndian.Uint16(header[4:6])) - 1
		if length <= 0 || length > 253 {
			return
		}
		bytes := make([]byte, length)
		if _, err := io.ReadFull(peer, bytes); err != nil {
			return
		}
		cmp := hex.EncodeToString(bytes)
		p.mu.Lock()
		key := fmt.Sprintf("%d/%s", header[6], cmp)
		{
			if _, ok := p.extra[key]; ok {
				p.extra[key] = true
				p.mu.Unlock()
				binary.BigEndian.PutUint16(header[4:6], 3)
				if _, err := peer.Write(append(header[:], 0x83, 0x02)); err != nil {
					return
				}
				continue
			}
		}
		if response, ok := p.companion[fmt.Sprintf("%d/%s", header[6], cmp)]; ok {
			p.mu.Unlock()
			binary.BigEndian.PutUint16(header[4:6], uint16(len(response)+1))
			if _, err := peer.Write(append(header[:], response...)); err != nil {
				return
			}
			continue
		}
		index := p.consumed
		if index >= len(p.baseline.Sends) {
			p.difference = fmt.Errorf("additional destination request unit %d PDU %s", header[6], cmp)
			_, _ = fmt.Fprintln(os.Stderr, p.difference)
			p.mu.Unlock()
			return
		}
		expected := p.baseline.Sends[index]
		if header[6] != expected.Unit || cmp != expected.PDU {
			p.difference = fmt.Errorf("unit/PDU frozen %d/%s destination %d/%s", expected.Unit, expected.PDU, header[6], cmp)
			_, _ = fmt.Fprintln(os.Stderr, p.difference)
			p.mu.Unlock()
			return
		}
		acquisition := p.baseline.Acquisitions[index]
		p.consumed++
		p.mu.Unlock()
		if !acquisition.Answered {
			continue
		}
		response, err := hex.DecodeString(acquisition.PDU)
		if err != nil {
			return
		}
		binary.BigEndian.PutUint16(header[4:6], uint16(len(response)+1))
		if _, err := peer.Write(append(header[:], response...)); err != nil {
			return
		}
	}
}

type huaweiReplayHostFactory struct {
	*Factory
	setup func(*huaweiInstance) error
	ready chan semdriver.Session
}

func (f huaweiReplayHostFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	h := instance.(*huaweiInstance)
	if err := f.setup(h); err != nil {
		return nil, err
	}
	return huaweiReplayHostInstance{huaweiInstance: h, ready: f.ready}, nil
}

type huaweiReplayHostInstance struct {
	*huaweiInstance
	ready chan semdriver.Session
}

func (i huaweiReplayHostInstance) Start(ctx context.Context, session semdriver.Session) error {
	if err := i.huaweiInstance.Start(ctx, session); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		return err
	}
	i.ready <- session
	return nil
}

type huaweiReplayTimedProvider interface {
	huaweiReadProvider
	Reconnect(huawei.ProviderSession) error
	NextRefreshAt() time.Time
}
type huaweiReplayGatedProvider struct {
	huaweiReplayTimedProvider
	trigger  <-chan struct{}
	ended    chan<- huawei.ProviderCycle
	injected <-chan huawei.ProviderCycle
	waiting  chan<- struct{}
	calls    int
}

// The host paces this test in wall time; the test releases each native
// refresh only after advancing the provider's own clock to its readiness.
func (*huaweiReplayGatedProvider) NextRefreshAt() time.Time { return time.Time{} }
func (p *huaweiReplayGatedProvider) Refresh(ctx context.Context) (huawei.ProviderCycle, error) {
	if p.calls > 0 {
		select {
		case p.waiting <- struct{}{}:
		case <-ctx.Done():
			return huawei.ProviderCycle{}, ctx.Err()
		}
		select {
		case <-p.trigger:
		case <-ctx.Done():
			return huawei.ProviderCycle{}, ctx.Err()
		}
	}
	p.calls++
	var c huawei.ProviderCycle
	var err error
	select {
	case c = <-p.injected:
	default:
		c, err = p.huaweiReplayTimedProvider.Refresh(ctx)
	}
	// Preserve the provider's relative cadence, but carry a real replay
	// receipt across the managed publication boundary.
	if !c.CompletedAt.IsZero() {
		wall := time.Now()
		c.StartedAt = c.StartedAt.Add(wall.Sub(c.CompletedAt))
		c.CompletedAt = wall
	}
	p.ended <- c
	return c, err
}

type huaweiReplayClock struct {
	origin time.Time
	offset atomic.Int64
}

func (c *huaweiReplayClock) Now() time.Time          { return time.Now().Add(time.Duration(c.offset.Load())) }
func (c *huaweiReplayClock) advance(d time.Duration) { c.offset.Add(int64(d)) }
func huaweiReplayChildEvidence(c huawei.ProviderCycle) map[byte]string {
	s := make(map[byte]string)
	for _, child := range c.Children {
		s[child.UnitID] = string(child.Evidence)
	}
	return s
}

type huaweiReplayCycleOutcome struct {
	Outcome  huawei.ProviderCycleOutcome
	Reason   huawei.ProviderReason
	Children []huaweiReplayChildOutcome
}

type huaweiReplayChildOutcome struct {
	UnitID   byte
	Evidence huawei.ProviderEvidenceState
	Reason   huawei.ProviderReason
}

type huaweiReplayChildDifference struct {
	Before, After huaweiReplayChildOutcome
}

func assertHuaweiReplayCycleOutcome(t *testing.T, want huaweiReplayCycleOutcome, change *huaweiReplayChildDifference, cycle huawei.ProviderCycle) {
	t.Helper()
	expectedChildren := want.Children
	if change != nil {
		index := slices.Index(want.Children, change.Before)
		if index < 0 || change.Before.UnitID != change.After.UnitID {
			t.Fatalf("invalid timeout exception: %+v", *change)
		}
		expectedChildren = slices.Clone(want.Children)
		expectedChildren[index] = change.After
	}
	got := make([]huaweiReplayChildOutcome, 0, len(cycle.Children))
	for _, child := range cycle.Children {
		got = append(got, huaweiReplayChildOutcome{child.UnitID, child.Evidence, child.Reason})
	}
	if cycle.Outcome != want.Outcome || cycle.Reason != want.Reason || !slices.Equal(got, expectedChildren) {
		t.Errorf("timeout outcome: got %s/%s %v, want %s/%s %v", cycle.Outcome, cycle.Reason, got, want.Outcome, want.Reason, expectedChildren)
	}
}

func huaweiReplayWords(quantity int, words ...uint16) []byte {
	data := make([]byte, quantity*2+2)
	data[0] = 3
	data[1] = byte(quantity * 2)
	for index, word := range words {
		binary.BigEndian.PutUint16(data[2+2*index:], word)
	}
	return data
}
