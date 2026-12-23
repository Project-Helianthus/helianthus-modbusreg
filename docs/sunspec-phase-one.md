# SunSpec phase one

The SunSpec phase-one standard-family profile is **qualified and default-enabled**.
`NewSunSpecPhaseOneProfile` declares Common model 1 and integer inverter models
101, 102, and 103. Qualification describes the standard-family profile, not a
particular device or live installation.

## Discovery and compatibility

`NewSunSpecPhaseOneProfile` accepts profile and codec version `1.0.0`, and
`NewPhaseOneDecoder` accepts that exact profile. Its `DiscoveryRequest` is a
read-only FC03 holding-register request at PDU offset `40000` (register `40001`
in one-based notation).

The compatibility parser accepts at most 512 words. It requires the `SunS`
signature, exactly one Common model first, valid model extents, and a terminal
zero-length end marker with no trailing words. It exposes models 1, 101, 102,
and 103, skips bounded unknown models, and rejects explicitly deferred
families. Common lengths 65 and 66 are accepted; the extra pad in length 66
stays in the raw words, not in the typed values. `Activate` binds the parsed
chain to the exact contiguous FC03 source views and the observation dependency
to the captured base view. These are rules of the compatibility API, not of the
general chain walk below.

## Vendor-neutral observation and Common segments

`sunspec.NewObservation` builds an immutable, vendor-neutral `Observation`
from a verified terminal chain with one consistent sample identity and an
admitted three-phase monitoring decision. It retains the sample identity, raw
words, ordered model occurrences, source views, wire chain, and capability
decision. The Fronius inverter-family wrapper,
`fronius.NewSunSpecQualificationObservation`, retains the same evidence.
The Fronius card verifies the Common manufacturer and model, its ordered
model chain, and the complete read replay independently of firmware.

`PlanAllowlistedUnits` keeps a separate chain walk for each configured unit,
including a meter on the same endpoint as an inverter. A listed 7xx or 8xx model
selects the V2 registry alongside applicable V1 definitions, including the
nameplate model 120 when listed.

`SegmentChain` starts a device segment at each Common model (model 1). A segment
includes that Common and every model after it up to the next Common or the end
marker. An inverter and a meter under different Common models are separate
devices even when read in the same chain. A source before the first Common has
no device anchor and is reported as ambiguous by `EvaluateCapabilities`.

## Capability evaluators

`EvaluateCapabilities` applies the same evaluation table to every Common
segment and keeps separate decisions for distinct source occurrences. The
three-phase compatibility evaluator retains its existing identifier and
required facts.

| Evaluator identifier | Family and facts |
| --- | --- |
| `sunspec.inverter.three_phase.monitoring@1.0.0` | `EvaluateThreePhaseMonitoring`: three-phase inverter models 103 and 113, with the required monitoring set and valid optional inverter facts. |
| `sunspec.inverter.monitoring` | Single-, split-, and three-phase inverters (101–103 and 111–113). Reports only the phases the model defines, along with decoded AC, DC, temperature, state, and event facts. |
| `sunspec.der.state` | DER models 120–123: nameplate ratings, settings, connection status, and observed controls. Model 702: the active power rating `WMaxRtg`, under the identifier of the model 120 rating; its other points stay native. |
| `sunspec.mppt.monitoring` | One entry per model 160 module, with its index and available identifier, label, and measurements. The module role is unknown; a label alone does not establish it. |
| `sunspec.storage.monitoring` | Storage nameplate ratings and state or control facts (models 120 and 124), V2 storage capacity (713), and battery facts (802–805). |
| `sunspec.meter.monitoring` | Meter models 201–204 and 211–214. Retains each meter occurrence and the native sign convention of its measurements. |
| `sunspec.der.measurement` | V2 DER AC measurements (701) and DC measurements (714), retaining the type of each DC port when available. Reuses a V1 fact identifier only when the quantity and sign agree. |

Facts retain native values and units. Absent or unimplemented points, including
values whose scale factor is unimplemented, are omitted rather than reported
as zero. An invalid required fact rejects that capability decision without
invalidating otherwise valid sibling sources.

## What a SunSpec inverter publishes about itself

Each inverter resource carries the texts of its Common model as facts of the
equipment pack, subject `equipment.dimension.unit`:

| Common point | Element |
| --- | --- |
| `Mn` | `equipment.identification.vendor_name` |
| `Md` | `equipment.identification.product_name` |
| `SN` | `equipment.identification.serial_number` |
| `Vr` | `equipment.identification.software_revision` |

A text that is empty or not implemented publishes nothing. `Mn`, `Md` and `SN`
are required points: a Common model that does not implement one of them does not
qualify, and its chain publishes nothing.

A text that is not in Unicode NFC, or that holds a control character other than
tab, line feed or carriage return, is not admitted by SemReg. It is withheld with
the reason `native_text_not_admitted_by_the_semantic_contract`; the other facts
of the inverter and of its siblings are published.

`pv.nameplate.apparent_production_nominal_maximum` in volt-ampere comes from
`VARtg` of model 120 or `VAMaxRtg` of model 702, with the scale factor applied.
The first model of the device that states a rating supplies it. The apparent
power setting `VAMax` is not used.

Models 101–103 and 111–113 publish two sets of states. A set with no member says
that no state of the set is active.

`pv.status.functional_states` follows the operating state:

| Operating state | Member |
| --- | --- |
| `SLEEPING` | `functional_8` (sleeping) |
| `STARTING` | `functional_9` (starting) |
| `MPPT` | `functional_10` (MPPT) |
| `THROTTLED` | `functional_11` (throttled) |
| `SHUTTING_DOWN` | `functional_12` (shutting down) |
| `OFF`, `STANDBY`, `FAULT` | none |

Bit 6 of event word 1 (manual shutdown) adds `functional_13`.

`pv.status.failure_states` follows event word 1:

| Bit | SunSpec name | Member |
| --- | --- | --- |
| 0 | `GROUND_FAULT` | `failure_5` |
| 1 | `DC_OVER_VOLT` | `failure_15` |
| 2 | `AC_DISCONNECT` | `failure_6` |
| 3 | `DC_DISCONNECT` | `failure_7` |
| 4 | `GRID_DISCONNECT` | none: it states no fault of the grid and stays a native point |
| 5 | `CABINET_OPEN` | `failure_8` |
| 6 | `MANUAL_SHUTDOWN` | none: a functional state |
| 7 | `OVER_TEMP` | `failure_9` |
| 8 | `OVER_FREQUENCY` | `failure_11` |
| 9 | `UNDER_FREQUENCY` | `failure_12` |
| 10 | `AC_OVER_VOLT` | `failure_13` |
| 11 | `AC_UNDER_VOLT` | `failure_14` |
| 12 | `BLOWN_STRING_FUSE` | `failure_3` |
| 13 | `UNDER_TEMP` | `failure_10` |
| 14 | `MEMORY_LOSS` | `failure_18` |
| 15 | `HW_TEST_FAILURE` | `failure_17` |

The operating state `FAULT` names no cause and adds no failure state. The
operating state and event word 1 are required points of these models: an inverter
model that does not implement either one, or sets a bit of the word that the
model does not define, is not admitted and gives no set.
`pv.status.operating`, `pv.status.derating` and `pv.status.fault` are as before.

A host must compose the SemReg equipment pack to accept these publications.

## Grid support and hand writes

Native reads cover grid-support models **125 to 145**, the V2 enter-service
model **703**, and the V2 DER trip curves **708** (high voltage) and **709**
(low frequency). Models 708 and 709 use their own field definitions and curve
layouts, not the model 707 layout. Model 707 (low voltage) remains a structural
read through `ProjectSunSpecStructuralFacts`, without a decoder key.

For manual writes, `sunspec.PointWrites` lists writable points for a selected
occurrence in a verified chain. This includes documented writable points in
models 120 to 145, 703, 708, and 709, and writable points in the validated
structural layout for 707. Read-only points and read-only curve instances
remain reads; a scaled point without a usable scale offers no write.
`PointWrite.Encode` takes a typed value in the point's native unit and returns
the register words and a single FC16 request for that point's span. If the
value cannot be encoded exactly, it returns an error and no request.

For grid-code settings with no SemReg element, the same native hand-write
operation is for use through MCP and GraphQL in the `modbusreg` namespace. This
is separate from semantic-operation dispatch and does not change the raw-bus
command policy. Discovery and monitoring never write, and the registry encodes
but does not send a write request. A live write requires an explicit call and
operator confirmation at the time of the action.

Model 123 is written.
Model 124 is written.

## Rollback

To stop using the phase-one compatibility profile, remove it from the caller's
catalog and stop invoking its decoder. Retained observations remain immutable.

### Fixed point layout

`DecoderRegistry.FixedPointLayout` looks up a field by its exact `DecoderKey` in
the registry’s fixed model definitions. It returns the point name, field ID,
type, native unit, word offset and width, plus the linked scale-factor layout
when present. Offsets include the ID and length header: ID is word 0 and
length is word 1. Dynamic layouts, unsupported keys and absent fields do not
match. Returned layouts are values; this lookup neither decodes nor admits a
model occurrence.
