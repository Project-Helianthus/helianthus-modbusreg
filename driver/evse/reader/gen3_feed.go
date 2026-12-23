package reader

import (
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// Role names the subject an element is published on.
type Role string

// The subjects of the readback facts.
const (
	RoleEVSE      Role = "evse"
	RoleConnector Role = "connector"
)

// The elements fed from the readback.
const (
	ElementConfiguredCurrent = "evse.limit.configured_current"
	ElementAllocatedCurrent  = "evse.limit.allocated_current"
	ElementAllocatedExpiry   = "evse.limit.allocated_current_expiry"
	ElementSupply            = "evse.status.supply"
)

// The supply symbols a readback publishes: disabled where the charger inhibits
// charging, charging_enabled where the readback of a set reports no pause.
const (
	SymbolSupplyDisabled        = "evse.status.supply.disabled"
	SymbolSupplyChargingEnabled = "evse.status.supply.charging_enabled"
)

// The dispositions a withheld or unresolved element carries.
const (
	ReasonProvisionalExpired = "withheld_provisional_expired"
	ReasonProvisionalMissing = "withheld_provisional_missing"
	ReasonZeroCurrent        = "unresolved_zero_current"
	ReasonZeroTimeout        = "unresolved_zero_timeout"
)

// Receipt holds the native receipt axes of one acknowledged record. Wall and
// Mono are the record's own receipt; they are never re-read from a clock.
type Receipt struct {
	ClockEpoch string
	Wall       time.Time
	Mono       time.Duration
	Lifecycle  uint64
	Instance   uint64
	Generation uint64
	RequestID  uint64
}

// After reports whether r is strictly later than other. Receipts of a newer
// lifecycle or generation are later; inside one, the monotonic receipt orders
// them when both use one clock epoch and the wall receipt otherwise.
func (r Receipt) After(other Receipt) bool {
	if r.Lifecycle != other.Lifecycle {
		return r.Lifecycle > other.Lifecycle
	}
	if r.Instance != other.Instance {
		return r.Instance > other.Instance
	}
	if r.Generation != other.Generation {
		return r.Generation > other.Generation
	}
	if r.ClockEpoch == other.ClockEpoch && r.ClockEpoch != "" {
		return r.Mono > other.Mono
	}
	return r.Wall.After(other.Wall)
}

func (r Receipt) obsolete(newest Receipt) bool {
	if r.Lifecycle != newest.Lifecycle {
		return r.Lifecycle < newest.Lifecycle
	}
	if r.Instance != newest.Instance {
		return r.Instance < newest.Instance
	}
	return r.Generation < newest.Generation
}

// At is the evaluation instant of a view.
type At struct {
	ClockEpoch string
	Wall       time.Time
	Mono       time.Duration
}

func (at At) elapsedSince(anchor Receipt) time.Duration {
	if at.ClockEpoch == anchor.ClockEpoch && at.ClockEpoch != "" {
		return at.Mono - anchor.Mono
	}
	return at.Wall.Sub(anchor.Wall)
}

// ProvisionalObservation is one acknowledged t28 with the receipt that anchors
// its timeout. A polled or prerequisite t28 anchors on its own read receipt; a
// mutation's t28 anchors on the correlated set acknowledgement.
type ProvisionalObservation struct {
	Readback tesla.ProvisionalCurrentLimitReadback
	Receipt  Receipt
	Anchor   Receipt
	// Set marks the t28 read back after an acknowledged set.
	Set bool
}

// PersistentObservation is one acknowledged t8 returned current.
type PersistentObservation struct {
	MaxOutputCurrentAmps uint32
	Receipt              Receipt
}

// Fact is one published value of the view.
type Fact struct {
	Element string
	Role    Role
	Amps    uint32
	Time    time.Time
	Symbol  string
	Receipt Receipt
	joules  semreg.Decimal
	watts   semreg.Decimal
}

// Disposition names why an element has no value in the view.
type Disposition struct {
	Element string
	Reason  string
	Role    Role
	Receipt Receipt
}

// View is the publishable state at one instant; an element missing from Facts
// is unknown, with its Disposition where one applies.
type View struct {
	Facts        []Fact
	Dispositions []Disposition
}

// Fact returns the published fact of an element.
func (v View) Fact(element string) (Fact, bool) {
	for _, f := range v.Facts {
		if f.Element == element {
			return f, true
		}
	}
	return Fact{}, false
}

// Reason returns the disposition reason of an element, empty when none.
func (v View) Reason(element string) string {
	for _, d := range v.Dispositions {
		if d.Element == element {
			return d.Reason
		}
	}
	return ""
}

type amps struct {
	value   uint32
	receipt Receipt
}

// allocation is the current of one readback. receipt is the anchor the
// published fact carries; source is the receipt of the readback itself.
type allocation struct {
	value    uint32
	known    bool
	receipt  Receipt
	source   Receipt
	inhibit  bool
	observed bool
	// life is the lifetime the readback that carried the allocation itself
	// reported. It is kept with the allocation, so a later readback that
	// replaces the held expiry cannot lift it.
	life expiry
}

// expiry is the lifetime one readback carried. source is the receipt of that
// readback: the expiry gates only the allocation the same readback carried.
type expiry struct {
	anchor  Receipt
	source  Receipt
	timeout uint32
	set     bool
}

type obsKey struct {
	persistent bool
	receipt    [4]uint64
}

// Feed turns acknowledged readback records into the elements of the table in
// the package documentation. It is safe for concurrent use.
type Feed struct {
	mu                 sync.Mutex
	documented         bool
	lastSet            *Receipt
	pauseFor           time.Duration
	seen               map[obsKey]struct{}
	newest             Receipt
	haveNew            bool
	persistent         *amps
	readbackConfigured *amps
	alloc              allocation
	exp                expiry
	zeroTO             bool
	zeroTORec          Receipt
	supply             bool
	enabled            bool
	supplyRec          Receipt
	inhibitSource      *Receipt
	timeoutSource      *Receipt
	published          bool
	withdrawn          bool
	withdrawnBy        Receipt
	lastProv           *ProvisionalObservation
}

// NewFeed returns an empty feed.
func NewFeed() *Feed { return &Feed{seen: map[obsKey]struct{}{}} }

// accept reports whether an observation with this receipt is taken: a replay
// of a receipt already taken, or one of an older lifecycle or generation than
// the newest taken, has no effect.
func (f *Feed) accept(persistent bool, r Receipt) bool {
	key := obsKey{persistent, [4]uint64{r.Lifecycle, r.Instance, r.Generation, r.RequestID}}
	if _, dup := f.seen[key]; dup {
		return false
	}
	if f.haveNew && r.obsolete(f.newest) {
		return false
	}
	f.seen[key] = struct{}{}
	f.newest, f.haveNew = r, true
	return true
}

// later reports whether a readback with receipt r takes a scalar last set by
// the readback with receipt held; a scalar nothing has set yet is taken.
func later(r Receipt, held *Receipt) bool { return held == nil || r.After(*held) }

// Persistent feeds a t8 returned current. A duplicate, an obsolete generation
// and a readback whose receipt is not later than the one held change nothing
// and report false, whatever the order they arrive in.
func (f *Feed) Persistent(o PersistentObservation) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.persistent != nil && !o.Receipt.After(f.persistent.receipt) {
		return false
	}
	if !f.accept(true, o.Receipt) {
		return false
	}
	f.persistent = &amps{o.MaxOutputCurrentAmps, o.Receipt}
	if f.published {
		f.withdrawn, f.withdrawnBy = true, o.Receipt
	}
	return true
}

// acknowledgedSet tracks the lifetime of a pause sent by this instance from
// its correlated acknowledgement. A later acknowledged limit ends the pause.
func (f *Feed) acknowledgedSet(receipt Receipt, sent tesla.ProvisionalCurrentLimitRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.documented || !later(receipt, f.lastSet) {
		return
	}
	f.lastSet, f.pauseFor = &receipt, 0
	if sent.InhibitCharging {
		f.pauseFor = time.Duration(sent.LimitTimeoutSeconds) * time.Second
	}
}

func (f *Feed) pauseActive(receipt Receipt) bool {
	if f.pauseFor == 0 {
		return false
	}
	at := At{ClockEpoch: receipt.ClockEpoch, Wall: receipt.Wall, Mono: receipt.Mono}
	age := at.elapsedSince(*f.lastSet)
	return age >= 0 && age < f.pauseFor
}

// Provisional feeds one t28 using the firmware's field rules.
// Inside one generation a scalar is taken only from a readback whose receipt
// is later than the readback that set it, so an older readback arriving late
// does not overwrite a newer one.
func (f *Feed) Provisional(o ProvisionalObservation) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.accept(false, o.Receipt) {
		return false
	}
	if f.lastProv == nil || o.Receipt.After(f.lastProv.Receipt) {
		retained := o
		f.lastProv = &retained
	}
	rb := o.Readback
	pause := f.pauseActive(o.Receipt)
	if pause && !rb.HasInhibit {
		return false
	}
	if f.withdrawn && o.Receipt.After(f.withdrawnBy) {
		f.withdrawn = false
	}
	if !f.documented && rb.HasConfiguredCurrent && (f.readbackConfigured == nil || o.Receipt.After(f.readbackConfigured.receipt)) {
		f.readbackConfigured = &amps{rb.ConfiguredCurrentAmps, o.Receipt}
	}
	inhibit, hasInhibit := rb.EffectiveInhibit(f.documented, pause)
	defaultLimit := f.documented && hasInhibit && !inhibit && rb.HasLimitCurrent && !rb.HasLimitTimeout
	if hasInhibit && later(o.Receipt, f.inhibitSource) {
		var life expiry
		if rb.HasLimitTimeout && rb.LimitTimeoutSeconds != 0 {
			life = expiry{anchor: o.Anchor, source: o.Receipt, timeout: rb.LimitTimeoutSeconds, set: true}
		}
		source := o.Receipt
		f.inhibitSource = &source
		// Without a pause, only the readback of a set establishes that charging
		// is enabled; a later readback without a pause keeps what a set
		// established.
		f.supply, f.enabled, f.supplyRec = inhibit, !inhibit && (o.Set || f.enabled), o.Anchor
		switch {
		case inhibit:
			f.alloc = allocation{value: 0, known: true, receipt: o.Anchor, source: o.Receipt, inhibit: true, observed: true, life: life}
		case defaultLimit:
			f.alloc = allocation{}
		case rb.HasLimitCurrent:
			f.alloc = allocation{value: rb.LimitCurrentMaxAmps, known: rb.LimitCurrentMaxAmps != 0, receipt: o.Anchor, source: o.Receipt, observed: true, life: life}
		}
	}
	if (rb.HasLimitTimeout || defaultLimit) && later(o.Receipt, f.timeoutSource) {
		source := o.Receipt
		f.timeoutSource = &source
		f.zeroTO, f.zeroTORec = rb.HasLimitTimeout && rb.LimitTimeoutSeconds == 0, o.Receipt
		if defaultLimit || f.zeroTO {
			f.exp = expiry{}
		} else {
			f.exp = expiry{anchor: o.Anchor, source: o.Receipt, timeout: rb.LimitTimeoutSeconds, set: true}
		}
	}
	return true
}

// LastProvisional returns the t28 observation last taken, with its receipts
// exactly as they arrived; a persistent-only publication does not change it.
func (f *Feed) LastProvisional() (ProvisionalObservation, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lastProv == nil {
		return ProvisionalObservation{}, false
	}
	return *f.lastProv, true
}

// Published marks that a view was published, so a later persistent-only
// publication withdraws the provisional allocation.
func (f *Feed) Published() {
	f.mu.Lock()
	f.published = true
	f.mu.Unlock()
}

// View evaluates the state at one instant.
func (f *Feed) View(at At) View {
	f.mu.Lock()
	defer f.mu.Unlock()
	var v View
	cfg, zero := f.configured()
	switch {
	case zero:
		v.Dispositions = append(v.Dispositions, Disposition{ElementConfiguredCurrent, ReasonZeroCurrent, RoleEVSE, f.readbackConfigured.receipt})
	case cfg != nil:
		v.Facts = append(v.Facts, Fact{Element: ElementConfiguredCurrent, Role: RoleEVSE, Amps: cfg.value, Receipt: cfg.receipt})
	}
	if f.withdrawn {
		receipt := f.alloc.receipt
		if !f.alloc.observed && f.persistent != nil {
			receipt = f.persistent.receipt
		}
		v.Dispositions = append(v.Dispositions, Disposition{ElementAllocatedCurrent, ReasonProvisionalMissing, RoleConnector, receipt})
	} else if f.alloc.observed {
		switch {
		case !f.alloc.known:
			v.Dispositions = append(v.Dispositions, Disposition{ElementAllocatedCurrent, ReasonZeroCurrent, RoleConnector, f.alloc.receipt})
		case f.allocationExpired(at):
			v.Dispositions = append(v.Dispositions, Disposition{ElementAllocatedCurrent, ReasonProvisionalExpired, RoleConnector, f.alloc.receipt})
		default:
			v.Facts = append(v.Facts, Fact{Element: ElementAllocatedCurrent, Role: RoleConnector, Amps: f.alloc.value, Receipt: f.alloc.receipt})
		}
	}
	if f.exp.set {
		v.Facts = append(v.Facts, Fact{Element: ElementAllocatedExpiry, Role: RoleConnector,
			Time: f.exp.anchor.Wall.Add(time.Duration(f.exp.timeout) * time.Second).UTC(), Receipt: f.exp.anchor})
	} else if f.zeroTO {
		v.Dispositions = append(v.Dispositions, Disposition{ElementAllocatedExpiry, ReasonZeroTimeout, RoleConnector, f.zeroTORec})
	}
	if symbol := f.supplySymbol(); symbol != "" {
		v.Facts = append(v.Facts, Fact{Element: ElementSupply, Role: RoleEVSE, Symbol: symbol, Receipt: f.supplyRec})
	}
	return v
}

// supplySymbol is the supply state the latest readback establishes, empty when
// it establishes none.
func (f *Feed) supplySymbol() string {
	switch {
	case f.supply:
		return SymbolSupplyDisabled
	case f.enabled:
		return SymbolSupplyChargingEnabled
	}
	return ""
}

// allocationExpired reports whether the lifetime bounding the held allocation
// has ended at the instant. The allocation is bounded by the lifetime its own
// readback carried and by the lifetime of a later readback, which bounds the
// allocation in force; the lifetime of an earlier readback bounds nothing, so
// the expiry fact published beside an available allocation is never past.
func (f *Feed) allocationExpired(at At) bool {
	ended := func(e expiry) bool {
		return e.set && at.elapsedSince(e.anchor) >= time.Duration(e.timeout)*time.Second
	}
	if ended(f.alloc.life) {
		return true
	}
	return f.exp.set && f.exp.source.After(f.alloc.source) && ended(f.exp)
}

// configured picks the later receipt between t8 and a t28 that carries the
// configured current; an explicit zero is unresolved, never a number.
func (f *Feed) configured() (candidate *amps, zero bool) {
	switch {
	case f.persistent == nil && f.readbackConfigured == nil:
		return nil, false
	case f.readbackConfigured == nil:
		return f.persistent, false
	case f.persistent == nil || f.readbackConfigured.receipt.After(f.persistent.receipt):
		return f.readbackConfigured, f.readbackConfigured.value == 0
	}
	return f.persistent, false
}
