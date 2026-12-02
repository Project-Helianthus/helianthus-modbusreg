package limits

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"sync"
	"sync/atomic"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	handSchema driver.SchemaRef = "modbus.sunspec.byhand/v1"
	handScope  driver.ScopeID   = "control"
)

// SunSpecByHand registers native methods for encodable write points in SunSpec
// models 123, 124 and 802–804. A call writes the admitted span once and reads it
// back after acknowledgement. Discovery and registration issue no writes.
type SunSpecByHand struct {
	cfg     Config
	mu      sync.Mutex
	fenced  atomic.Bool
	running bool
	session driver.Session
	reg     map[sunspec.SchemaRevision]sunspec.DecoderRegistry
}

// NewSunSpecByHand configures the native writer for the supplied chains.
func NewSunSpecByHand(cfg Config) *SunSpecByHand {
	cfg.Inverters = append([]Inverter(nil), cfg.Inverters...)
	return &SunSpecByHand{cfg: cfg}
}

type handID struct {
	inv     Inverter
	model   uint16
	ordinal uint32
	name    string
	key     handPointKey
}

type handPointKey struct {
	field  string
	group  string
	repeat uint16
}

type handPoint struct {
	id    handID
	write sunspec.PointWrite
}

type handBody struct {
	Word        *uint16 `json:"word"`
	Coefficient *int64  `json:"coefficient"`
	Exponent    *int16  `json:"exponent"`
}

type handResult struct {
	Readback      string   `json:"readback"`
	Unit          uint8    `json:"unit"`
	Address       uint16   `json:"address"`
	Quantity      uint16   `json:"quantity"`
	Written       []uint16 `json:"written"`
	Reread        []uint16 `json:"reread,omitempty"`
	WriteStatus   string   `json:"write_status,omitempty"`
	ExceptionCode *byte    `json:"exception_code,omitempty"`
}

// FenceWithdrawal ends later sends without blocking.
func (h *SunSpecByHand) FenceWithdrawal() { h.fenced.Store(true) }

// Stop marks the writer stopped. A later call sends nothing.
func (h *SunSpecByHand) Stop(context.Context) driver.CloseReport {
	h.FenceWithdrawal()
	h.mu.Lock()
	h.running = false
	h.mu.Unlock()
	return driver.CloseReport{Confirmed: true}
}

// Start registers one method per read-write point on the instance node. It sends nothing.
func (h *SunSpecByHand) Start(ctx context.Context, session driver.Session) error {
	return h.start(ctx, session, nil)
}

func (h *SunSpecByHand) start(ctx context.Context, session driver.Session, snapshot *sunspec.ChainSnapshot) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ctx == nil || session == nil || h.cfg.Access == nil {
		return errors.New("sunspec hand write requires a context, a session and register access")
	}
	if h.running {
		return errors.New("sunspec hand write is already running")
	}
	h.fenced.Store(false)
	points, err := h.collect(ctx, snapshot)
	if err != nil {
		return err
	}
	if err = h.register(session, points); err != nil {
		return err
	}
	h.session, h.running = session, true
	return nil
}

func (h *SunSpecByHand) collect(ctx context.Context, snapshot *sunspec.ChainSnapshot) ([]handPoint, error) {
	var out []handPoint
	for _, inv := range h.cfg.Inverters {
		snap, err := startSunSpecChain(snapshot, inv.Unit, inv.Base, func() (sunspec.ChainSnapshot, error) {
			return h.readChain(ctx, inv)
		})
		if err != nil {
			return nil, err
		}
		if snapshot != nil && needsHandBESSChain(snap) {
			// The observation registry may retain these models as raw views.
			// Keep the command owner's original V2 qualification in that case.
			snap, err = h.readChain(ctx, inv)
			if err != nil {
				return nil, err
			}
		}
		for _, occ := range snap.Occurrences() {
			if occ.ModelID() != 123 && occ.ModelID() != 124 && !handBESSModel(occ.ModelID()) {
				continue
			}
			found, err := h.handPoints(snap, inv, occ)
			if err != nil {
				return nil, err
			}
			out = append(out, found...)
		}
	}
	return out, nil
}

func needsHandBESSChain(snapshot sunspec.ChainSnapshot) bool {
	for _, occurrence := range snapshot.Occurrences() {
		if handBESSModel(occurrence.ModelID()) && occurrence.SchemaRevision != sunspec.ModelsRevisionV2 {
			return true
		}
	}
	return false
}

func (h *SunSpecByHand) handPoints(snap sunspec.ChainSnapshot, inv Inverter, occ sunspec.Occurrence) ([]handPoint, error) {
	if _, ok := occ.DecoderKey(); !ok && handBESSModel(occ.ModelID()) {
		return nil, nil
	}
	reg, err := h.registry(occ.SchemaRevision)
	if err != nil {
		return nil, err
	}
	decoded, err := reg.DecodeOccurrence(occ)
	if err != nil {
		return nil, err
	}
	if !decoded.GeometryValid() && handBESSModel(occ.ModelID()) {
		return nil, nil
	}
	writes, err := sunspec.PointWrites(reg, snap, occ.Ordinal)
	if err != nil {
		return nil, err
	}
	return nameHandPoints(inv, occ, decoded, writes)
}

func nameHandPoints(inv Inverter, occ sunspec.Occurrence, decoded sunspec.DecodedModel, writes []sunspec.PointWrite) ([]handPoint, error) {
	names := make(map[handPointKey]string)
	for _, fact := range decoded.Facts() {
		names[handPointKey{fact.FieldID, fact.GroupID, fact.RepeatIndex}] = fact.PointName
	}
	out := make([]handPoint, 0, len(writes))
	for _, write := range writes {
		field, group, repeat := write.Point()
		key := handPointKey{field, group, repeat}
		name := names[key]
		if name == "" {
			return nil, errors.New("sunspec hand write point has no name")
		}
		id := handID{inv: inv, model: occ.ModelID(), ordinal: occ.Ordinal, name: name, key: key}
		out = append(out, handPoint{id: id, write: write})
	}
	return out, nil
}

func (id handID) local() driver.MemberID {
	prefix := id.inv.Label + ".m" + strconv.Itoa(int(id.model)) + ".o" + strconv.FormatUint(uint64(id.ordinal), 10) + "."
	if id.key.repeat != 0 {
		prefix += id.key.group + strconv.Itoa(int(id.key.repeat)) + "."
	}
	return driver.MemberID(prefix + id.name)
}

func (h *SunSpecByHand) register(session driver.Session, points []handPoint) error {
	root := session.Native().Root()
	for _, point := range points {
		captured := point
		spec := driver.MethodSpec{Local: point.id.local(), Schema: handSchema, Scope: handScope}
		if err := session.Native().Method(root, spec, func(ctx context.Context, arg []byte) ([]byte, error) {
			return h.invoke(ctx, captured, arg)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (h *SunSpecByHand) invoke(ctx context.Context, registered handPoint, argument []byte) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.fenced.Load() || !h.running || h.cfg.Access == nil {
		return nil, errors.New("sunspec hand write is not running")
	}
	if handClosed(ctx) {
		return nil, errors.New("sunspec hand write was withdrawn")
	}
	native, err := handNative(registered.write, argument)
	if err != nil {
		return nil, err
	}
	// A word's encoding is independent of the current chain scale.
	if _, isWord := native.(uint16); isWord {
		if _, err := registered.write.Encode(native); err != nil {
			return nil, err
		}
	}
	id := registered.id
	if decimal, ok := native.(sunspec.Decimal); ok && handBESSModel(id.model) && decimal.Coefficient < 0 {
		return nil, errors.New("sunspec BESS reserve value is unsigned")
	}
	snap, err := h.readChain(ctx, id.inv)
	if err != nil {
		return nil, err
	}
	point, err := h.matchHand(snap, id)
	if err != nil {
		return nil, err
	}
	request, err := point.Encode(native)
	if err != nil {
		return nil, err
	}
	if h.fenced.Load() || handClosed(ctx) {
		return nil, errors.New("sunspec hand write was withdrawn")
	}
	return h.finish(ctx, id, point, request)
}

func (h *SunSpecByHand) matchHand(snap sunspec.ChainSnapshot, id handID) (sunspec.PointWrite, error) {
	for _, occ := range snap.Occurrences() {
		if occ.Ordinal != id.ordinal {
			continue
		}
		if occ.ModelID() != id.model {
			return sunspec.PointWrite{}, errors.New("sunspec hand write occurrence changed")
		}
		points, err := h.handPoints(snap, id.inv, occ)
		if err != nil {
			return sunspec.PointWrite{}, err
		}
		for _, point := range points {
			if point.id.key == id.key && point.id.name == id.name {
				return point.write, nil
			}
		}
		return sunspec.PointWrite{}, errors.New("sunspec hand write point is not writable")
	}
	return sunspec.PointWrite{}, errors.New("sunspec hand write occurrence is absent")
}

func handNative(point sunspec.PointWrite, argument []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(argument))
	dec.DisallowUnknownFields()
	var body handBody
	if err := dec.Decode(&body); err != nil {
		return nil, errors.New("sunspec hand write argument is not a point value")
	}
	var trailing json.RawMessage
	if dec.Decode(&trailing) != io.EOF {
		return nil, errors.New("sunspec hand write argument is not a point value")
	}
	if handTakesDecimal(point) {
		if body.Word != nil || body.Coefficient == nil || body.Exponent == nil {
			return nil, errors.New("sunspec hand write wants a coefficient and an exponent")
		}
		return sunspec.Decimal{Coefficient: *body.Coefficient, Exponent: *body.Exponent}, nil
	}
	if body.Coefficient != nil || body.Exponent != nil || body.Word == nil {
		return nil, errors.New("sunspec hand write wants one word")
	}
	return *body.Word, nil
}

func handClosed(ctx context.Context) bool {
	return ctx == nil || ctx.Err() != nil
}

func handTakesDecimal(point sunspec.PointWrite) bool {
	_, err := point.Encode(sunspec.Decimal{})
	return err == nil
}

func (h *SunSpecByHand) finish(ctx context.Context, id handID, point sunspec.PointWrite, request sunspec.PointWriteRequest) ([]byte, error) {
	ack, err := h.cfg.Access.WriteMultiple(ctx, id.inv.Unit, request.Address, request.Words, request.Admission())
	if modbus.IsRegisterWriteUnsent(err) {
		return nil, err
	}
	result := handResult{
		Readback: string(sunspec.ReadbackUnknown), Unit: id.inv.Unit,
		Address: request.Address, Quantity: request.WordCount, Written: append([]uint16(nil), request.Words...),
	}
	acknowledged := err == nil && ack.Address == request.Address && ack.Quantity == request.WordCount
	if handBESSModel(id.model) {
		result.recordBESSWriteStatus(acknowledged, err)
	}
	if !acknowledged {
		return json.Marshal(result)
	}
	got, err := h.cfg.Access.ReadHolding(ctx, id.inv.Unit, request.Address, request.WordCount)
	if err != nil {
		return json.Marshal(result)
	}
	result.Reread = append([]uint16(nil), got...)
	if !handBESSCompletionWord(id, got) {
		result.Readback = string(handReadback(point.PointType(), request.Words, got))
	}
	return json.Marshal(result)
}

func handBESSModel(model uint16) bool {
	return model >= 802 && model <= 804
}

func (r *handResult) recordBESSWriteStatus(acknowledged bool, err error) {
	var protocolErr *modbus.ProtocolError
	switch {
	case acknowledged:
		r.WriteStatus = "acknowledged"
	case errors.As(err, &protocolErr) && protocolErr.Kind == modbus.ErrorExceptionResponse:
		r.WriteStatus, r.ExceptionCode = "rejected", &protocolErr.ExceptionCode
	default:
		r.WriteStatus = "indeterminate"
	}
}

func handBESSCompletionWord(id handID, words []uint16) bool {
	if !handBESSModel(id.model) || len(words) != 1 || words[0] != 0 {
		return false
	}
	switch id.name {
	case "AlmRst", "StrSetEna", "StrSetCon", "SetCon":
		return true
	default:
		return false
	}
}

func handReadback(kind sunspec.PointType, wrote, got []uint16) sunspec.ReadbackState {
	if len(got) != len(wrote) || len(wrote) == 0 {
		return sunspec.ReadbackUnknown
	}
	same := true
	for i := range wrote {
		if wrote[i] != got[i] {
			same = false
			break
		}
	}
	if same {
		return sunspec.ReadbackMatch
	}
	if len(got) == 1 && handUnestablished(kind, got[0]) {
		return sunspec.ReadbackUnknown
	}
	return sunspec.ReadbackMismatch
}

func handUnestablished(kind sunspec.PointType, word uint16) bool {
	switch kind {
	case sunspec.TypeUint16, sunspec.TypeEnum16, sunspec.TypeBitfield16, sunspec.TypeCount:
		return word == 0xffff
	case sunspec.TypeInt16, sunspec.TypeScaleFactor:
		return word == 0x8000
	default:
		return false
	}
}

func (h *SunSpecByHand) readChain(ctx context.Context, inv Inverter) (sunspec.ChainSnapshot, error) {
	plan, err := sunspec.NewListedChainPlan([]uint16{123, 124, 802, 803, 804}, []uint16{inv.Base}, sunspec.ChainLimits{MaxTotalWords: 4096, MaxOccurrences: 16})
	if err != nil {
		return sunspec.ChainSnapshot{}, err
	}
	chain := sunspec.NewChain(plan)
	for step := 0; step < 64; step++ {
		next := chain.NextRequests()
		if len(next) == 0 {
			return sunspec.ChainSnapshot{}, errors.New("sunspec chain ended before the end marker")
		}
		req := next[0]
		words, err := h.cfg.Access.ReadHolding(ctx, inv.Unit, req.Address(), req.WordCount())
		if err != nil {
			return sunspec.ChainSnapshot{}, err
		}
		view, err := logicalView(inv, uint64(step+1), req.Address(), words)
		if err != nil {
			return sunspec.ChainSnapshot{}, err
		}
		snap, err := chain.AdmitReplay(req, view)
		if err != nil {
			return sunspec.ChainSnapshot{}, err
		}
		if len(snap.RawWords()) != 0 {
			return snap, nil
		}
	}
	return sunspec.ChainSnapshot{}, errors.New("sunspec chain walk did not finish")
}

func (h *SunSpecByHand) registry(revision sunspec.SchemaRevision) (sunspec.DecoderRegistry, error) {
	if reg, ok := h.reg[revision]; ok {
		return reg, nil
	}
	reg, err := sunspec.NewStandardSunSpecDecoderRegistry(revision)
	if err != nil {
		return sunspec.DecoderRegistry{}, err
	}
	if h.reg == nil {
		h.reg = make(map[sunspec.SchemaRevision]sunspec.DecoderRegistry)
	}
	h.reg[revision] = reg
	return reg, nil
}
