# helianthus-modbusreg

`helianthus-modbusreg` is the single public multi-vendor Modbus profile
registry for Helianthus.

## Status

M2-01 defines immutable profile and observation contracts and consumes the
public M1-06 opaque runtime-acquisition API. M2-02 adds bounded, deterministic,
read-only profile detection over the immutable catalog. M2-03 adds an immutable
transport-neutral corpus for sanitized synthetic fixture replay and cross-profile
conformance. M3-02 adds the bounded, read-only SunSpec phase-one standard-family
profile and parser. M3-03 records its historical evidence-qualified
`STANDARD_ONLY` disposition. The generic SunSpec R1-R3 wave now adds the
bounded model chain and decoder registry, standard Models
1/101-103/111-113/120-124/160/201-204/211-214/302-308, the encoding-neutral three-phase monitoring
capability, and Fronius GEN24 read-only replay. The Fronius evaluator checks
the Common manufacturer and model and the ordered wire chain regardless of
the reported firmware. The qualification card replays the chain with model
123 through bounded FC03 reads and retains the native observation.

## One Registry, Multiple Vendors

Helianthus does not create one repository per inverter vendor. This repository
owns one versioned catalog for standard families and evidence-backed Fronius,
Growatt, Huawei, and future vendor overlays.

A standard family contains only vendor-neutral behavior established by its
public standard. A vendor overlay contains only proven applicability,
normalization, or behavior differences that cannot be represented by the
standard family. Vendor names alone do not justify an overlay.

SmartLogger, EMMA, S-Dongle, model, and firmware distinctions are profile
applicability and qualification dimensions, not separate repositories.
The Huawei qualification package now exposes separate inert cards for bounded
SmartLogger and EMMA evidence plus the retained S-Dongle non-response hard
stop. Identity results carry no telemetry, automatic request, catalog, support,
live-qualification, or write authority.
One further SmartLogger card admits only the exact tuple that a read-only
observation established, replayed from synthetic fixtures under
`testdata/huawei/identity`; every other tuple stays insufficient evidence and
the profile outcome stays `NO_ADMISSIBLE_PROFILE`. See
[`docs/huawei-smartlogger-observed-identity.md`](docs/huawei-smartlogger-observed-identity.md).
One S-Dongle card does the same for the single-inverter tuple that a read-only
observation established: the gateway unit refuses basic identification and
answers its status reads, and one child unit answers the model, basic and
extended identification. It supersedes the recorded hard stop for that identity
only; the profile outcome stays `PRE_LIVE_INSUFFICIENT_EVIDENCE`. See
[`docs/huawei-sdongle-observed-identity.md`](docs/huawei-sdongle-observed-identity.md).
One EMMA card does the same for the gateway that a read-only observation
established: the gateway unit names its family label and model, answers basic
and extended identification, and lists two SUN2000-family inverter units that
answer their own model blocks. It supersedes the recorded absence of a response
for that identity only; monitoring and the battery group stay unadmitted. See
[`docs/huawei-emma-observed-identity.md`](docs/huawei-emma-observed-identity.md).
A Huawei monitoring profile may rest on official vendor documentation that is
cited, never copied: it needs a named document, pinned in its disposition as
identity only (title, version, and date, each as the document states it, with no
excerpt, link, or digest), together with observation fixtures from operator
sites. The identity set is optional and empty until the operator supplies it. A
pin changes no outcome, and exact tuples, negative overlap, and fail-closed
admission stay required. See
[`docs/huawei-vendor-documentation.md`](docs/huawei-vendor-documentation.md) and
the
[applicability and licensing policy](https://github.com/Project-Helianthus/helianthus-docs-modbus/blob/main/protocols/applicability-and-licensing.md).
Two SUN2000 monitoring profiles implement the public Huawei read-only
monitoring contract for two families: the M3 series behind the observed
SmartLogger tuple and the M1 series behind the observed S-Dongle tuple, each
reading the layout checked against the one pinned SUN2000MC edition.
Capability detection evaluates the gateway card and the routed unit, and routes
a profile by the catalogue row of its family that the catalogue decision
selects from the model text or a recorded wire alias, the model identifier,
the map scope and the row floor, graded Hypothesis; two rows that cannot be
told apart are ambiguous, and everything else stays insufficient evidence or
`NO_ADMISSIBLE_PROFILE`.
The read plans are bounded FC03 groups that the family answered, a refused
group is never read, and the observer session exposes reads only. The MAP0
series has a catalogue row and no profile, no battery or meter fact is
admitted, and catalog registration, live qualification, support claims and
write authority stay false. See
[`docs/huawei-sun2000-monitoring-profiles.md`](docs/huawei-sun2000-monitoring-profiles.md).
Two read-only providers drive a supplied session through the public Huawei read
pacing and acquisition contract: one for the observed SmartLogger path and one
for the observed S-Dongle path, each admitted by an enablement gate that reads
the recorded dispositions and fails closed. Each cycle runs the observed
gateway card, routes children only to listed and allowed units with a class
contract, admits a child only when the catalogue decision over the identity
words read at its admission (the model text, the model identifier, the software
text and the firmware text) selects its family's row, reads the admitted SUN2000
groups with the contract's gap, deadline and attempt bounds, and keeps stale,
retained and fenced readings explicit. The
EMMA path gets no provider while its inverter family has no consulted edition.
The providers open no socket and start no goroutine, and they send only FC03
and FC2B / MEI 0x0e reads. See
[`docs/huawei-readonly-providers.md`](docs/huawei-readonly-providers.md).
The Huawei SUN2000 catalogue under `profiles/vendors/huawei/catalog` is
registry data generated by `tools/huaweicatalog` from reference baseline
2026-10-26.1 of the consulted CC0 inverter reference: every documented model
row with its floor (the row minimum or the document-wide requirement), the
read-only and control rows of the sixteen profile cards with their class, the
value-aligned read extents, the dictionaries and the quarantined
contradictions. Raw-only, conflict and control rows carry no decode fields. The
SUN2000 selection is its one consumer and decodes none of its registers.
See [`docs/huawei-catalogue.md`](docs/huawei-catalogue.md).

## Ownership

This repository owns:

- versioned profile, codec, dependency-set, normalization, and coherence
  contracts;
- exact replayable source facts and wire-order provenance;
- production ingestion from one exact M1-06 runtime attempt;
- bounded retained attempts, claim entries, diagnostics, terminal sequences,
  and non-reconstructing audit tombstones;
- deterministic restart state for terminal sequences and audit records;
- a transactional publication interface joining the irreversible external
  effect and terminal publication decision;
- strict bounded serialization for contracts, observations, and ledger state;
- bounded read-only probe plans and deterministic qualification-aware profile
  detection;
- strict bounded synthetic fixture corpus serialization, replay, mutation
  classification, and deterministic conformance reports; and
- evidence-gated, versioned vendor flavors that cannot override standard model
  semantics or create acquisition authority;
- the mapping of Modbus profile data and operations to SemReg through the SemReg
  driver contract, in the `driver/` leaf, which imports only the exact public
  SemReg packages `semreg/v1`, `semreg/v1/driver`, `semreg/v1/roweval`,
  `semreg/v1/catalog` and `semreg/v1/operation` of
  `github.com/Project-Helianthus/helianthus-semreg`.

The [Modbus family records](driverdata/families/) carry native evidence and
qualification in the [SemReg family catalog contract](https://github.com/Project-Helianthus/helianthus-docs-semantic/blob/main/api/v1/family-catalog-v1.md).
The `driverdata/families.Records` function returns detached copies of the
compiled records. Historical exposure remains in each row's evidence. A
composition claim requires the registering driver's module and version.
The verification field records public hardware test evidence separately from
qualification.

This repository does not own:

- sockets, serial ports, endpoint scheduling, retries, or transport recovery;
- Modbus TCP/RTU framing or arbitrary protocol operations;
- transport I/O behind the caller-supplied read-only probe interface or
  hardware qualification execution;
- the SemReg catalog itself (owned by `helianthus-semreg`);
- gateway composition or private output bindings.

Transport and runtime authority come from the public
[`helianthus-modbus`](https://github.com/Project-Helianthus/helianthus-modbus)
module, pinned as
`v0.0.0-20260810083147-eab30aed9eb6`. `ObservationFactory` begins and retains
the exact producer attempt from the supplied source and attempt key.
`ObservationAttempt.Issue` passes a successful `LogicalReadView` and its exact
`RuntimeNormalizationRecord` into that retained attempt. `Admit` closes the
private ordered acquisition set; no M1 attempt, instance, acquisition, or
capability is exposed by the registry API. Claims use the retained exact
instance, and cancellation drains it through the retained source.

Fixture bytes use `FixtureReplayer.Replay`. `FixtureReplay` has a fixture
content identity and immutable replay facts, but no runtime capability,
production sample ID, seal, or publish method.

The detailed contracts are in [`docs/m2-01-api.md`](docs/m2-01-api.md),
[`docs/m2-02-detection.md`](docs/m2-02-detection.md), and
[`docs/m2-03-fixture-conformance.md`](docs/m2-03-fixture-conformance.md). The
phase-one API, evidence boundary, limits, compatibility gates, and rollback
are documented in [`docs/sunspec-phase-one.md`](docs/sunspec-phase-one.md). The
M3-03 completion decision, checked-in golden JSON, and hard stop are documented
in [`docs/fmv3-m3-03-completion.md`](docs/fmv3-m3-03-completion.md). The
cross-repository architecture remains documented in the public Helianthus
protocol documentation repository.

## Native reads of a driver instance

Each running driver instance serves its native data through methods on its own
root. A method that reads the device uses the connection, the request slot and
the pacing of the instance; the others answer from retained data and send no
request. The methods accept only the fields named here.

| Method | Instances | Input | Result |
| --- | --- | --- | --- |
| `read-registers` | SunSpec and Huawei over Modbus TCP | `unit_id` 1-247, `function` 3 or 4, `offset`, `quantity` 1-125 | The words, the wire bytes and the provenance of one read |
| `read-profile-observation` | SunSpec over Modbus TCP | optional `sample_id` | One of the newest 32 qualified observations, by default the newest |
| `read-instance-status` | Huawei | none | The outcome of the last poll, each child, the published resources and the loss |
| `read-instance-status` | SunSpec over Modbus TCP with two or more `units` | none | Each unit and the failed step of its last poll |
| `read-current-limits` | Wall Connector Gen 3 | none | The persistent and the provisional current limit with their payloads and receipts |
| `read-charger-status` | Wall Connector Gen 3 | none | The profile state and a native record for each retained payload |
| `observe-growatt-storage` | Growatt RS-485 battery | none | A new observation of the battery |

An instance admits four `read-registers` calls in any one second. A call ends
after three seconds, reconnect included. Results carry a digest in place of the
endpoint. A device whose SunSpec layout is not qualified has no profile
observation, and a current limit whose payloads were never received, or do not
agree, states that reason in place of a value.

A SunSpec read over Modbus TCP that another unit answers is refused. The start
then ends with class `OTHER` and a cause that names both units, such as
`the device answered for unit 2 instead of unit 1`, and is retried like any
other failed start. With two or more `units`, `read-instance-status` gives the
unit the failure `unit_conflict`. The refusal needs a frame that the transport
dropped on the transaction, function and connection generation of the read in
flight. The driver still waits for the matching reply until the read times out
or its connection ends, and a matching reply is used. A frame of any other
request, a late reply or a missing one keeps its own reason. After 65,536
requests a connection reuses transaction identifiers. The transport does not
state the reuse, so a late reply could pass for one to the read in flight. From
then on, until the next connection, a read that another unit answers ends as a
missing reply.

`Factory.NativeReply` returns the declared reply of a native contract: its
owner, method, schema and version, and each field with its JSON path, its type
and whether it can be absent. The fields of an array element are declared as
`children.unit`, whether or not a reply has an element. The reply of the Huawei
`read-instance-status` is declared, and the Portal page of a Huawei instance
names only fields of that declaration. The call needs no planned or started
instance, invokes no method and sends nothing. A host admits a page diagnostic
of kind `field` when the declaration has its member:

```go
reply, declared := factory.NativeReply(
	semdriver.DriverKind(contract.Owner), semdriver.SchemaRef(contract.Contract), contract.Version)
if !declared {
	return false
}
_, found := reply.Member(memberID)
return found && kind == "field"
```

Photovoltaic publications include the system, inverter and phase services that
their facts name, each with its read capability. Battery publications include
the read capability of each storage service they publish. While the identity of
a Huawei child is refused, its services are unavailable.

## Provider-port documentation

The public provider-port documentation is owned by
`helianthus-docs-modbus`:

- [EMMA](https://github.com/Project-Helianthus/helianthus-docs-modbus/blob/main/architecture/emma-provider-port.md)
- [Fronius](https://github.com/Project-Helianthus/helianthus-docs-modbus/blob/main/architecture/fronius-provider-port.md)
- [Growatt aggregate](https://github.com/Project-Helianthus/helianthus-docs-modbus/blob/main/architecture/growatt-aggregate-provider-port.md)
- [LUNA](https://github.com/Project-Helianthus/helianthus-docs-modbus/blob/main/architecture/luna-provider-port.md)
- [OutBack](https://github.com/Project-Helianthus/helianthus-docs-modbus/blob/main/architecture/outback-provider-port.md)
- [S-Dongle](https://github.com/Project-Helianthus/helianthus-docs-modbus/blob/main/architecture/sdongle-provider-port.md)
- [SmartLogger](https://github.com/Project-Helianthus/helianthus-docs-modbus/blob/main/architecture/smartlogger-provider-port.md)
- [SUN2000](https://github.com/Project-Helianthus/helianthus-docs-modbus/blob/main/architecture/sun2000-provider-port.md)

This registry owns the implementation. The linked pages describe each
family-local provider port and its native evidence and admission boundaries.

## Managed endpoint defaults

A `sunspec`, `huawei.smartlogger` or `huawei.sdongle` endpoint publishes PV
values from its label, family, units and pacing. The driver forms an operand
that the options leave out. It uses an operand that the options hold as given
and validates it.

| Family | PV system and inverter anchors | PV freshness |
| --- | --- | --- |
| `sunspec`, `sunspec_rtu` | One digest of the Common manufacturer, model and serial | `pv.telemetry.fast.v1` 30 s, retained 300 s; `pv.accumulator.v1` 900 s, retained 86400 s; `pv.status.v1` 60 s, retained 600 s |
| `huawei.smartlogger`, `huawei.sdongle` | `label/unit` for the system and `label/unit#1` for the inverter | `pv.telemetry.fast.v1` 60 s, retained 300 s, for every value |

An explicit `pv.freshness` applies to every PV value. An explicit `pv.system`
names the SunSpec PV system or the Huawei plant, and Huawei children then keep
their instance-key anchors. When the options hold no `pv` block, the driver
publishes PV values and starts no PV setting owner. A `pv` block, which can be
empty for these families, starts them.

A battery block without `freshness` takes `policy:gateway-storage-native-receipt`,
60 s and retained 300 s. This covers `growatt_bms_rs485`, `storage` and
`huawei_storage`. An omitted battery or system operand stays unset.

`Factory.TransportMetrics` returns the transport event counts of the running
SmartLogger and S-Dongle instances in Prometheus text format, as
`helianthus_huawei_transport_events_total` with the labels `family`, `function`
and `outcome`. It returns an empty string while nothing has been counted.

A `sunspec` endpoint whose options hold no `pv`, `storage` or `meter` block
also publishes the batteries and meters of its chain. An endpoint that holds one
of these blocks publishes what its blocks state.

| Values | Resource slot | Freshness |
| --- | --- | --- |
| Battery pack of each Common model that shows storage | `unit-1.position-<Common position>`, a model 714 storage port `…-port-<port>` | `policy:gateway-storage-native-receipt`, 60 s, retained 300 s |
| Each meter model | `unit-1.position-<meter position>` | `pv.telemetry.fast.v1`, 30 s, retained 300 s |

Storage is shown by model 124, 713 or 802 to 805, or by a model 714 port of type
storage. The rating model 120 alone shows none. No battery or storage system
resource is named: each pack has a DC interface, and the inverter of the same
Common model is coupled to it. No storage setting owner starts. A meter has no
role and no grid connection. A meter on another unit needs the `meter` block.

With no `sunspec_models`, the reads of the chain are also decoded under the 700
and 800 series, without a further request. A chain without a 100 series
inverter model then publishes its model 701 inverter. A declared model list
decides what is decoded.

A `meter` block without `freshness` takes `pv.telemetry.fast.v1`, 30 s and
retained 300 s. A `protocol_ii` selection without `freshness` takes the same
policy for every value.

For a managed S-Dongle or SmartLogger, compose the factory's
[`StartupRequirement`](docs/huawei-readonly-providers.md#managed-host-startup)
with the host's startup budget before opening the host.

## Managed SunSpec RTU

On Linux, use `options.sunspec_rtu` with the managed serial `transport`.
Set `unit_id` to the inverter's configured station (1–247). `pv.system` and
`pv.freshness` are optional and follow the SunSpec defaults above. The serial
transport takes `serial_path`, `baud`, `parity`, `stop_bits` and the existing
RTU response and quiescence timing operands.

The driver claims one port and walks one inverter's SunSpec chain using FC03.
An optional `sunspec_rtu.pacing.cycle`, expressed in nanoseconds, schedules
refreshes after startup. With the cycle omitted or zero, acquisition runs
at startup. Freshness follows the PV policy in both cases. A failed walk
leaves the previous observation at its original receipt. The native
diagnostic includes the accepted exchange bytes and register words.

The RTU selection is read-only and exclusive with the TCP and other serial
options. Configure separately addressed TCP-bridged meters with the managed
TCP selection below. The addressed inverter's Common version represents
inverter software. The logger bundle and its floor check remain unknown
without independent interface version evidence. The chain identifies the
active wire layout and leaves the map edition unknown.

## Managed SunSpec meters

Set `unit` on an entry in `meter.meters` to read a meter at a separate
Modbus unit on the managed inverter's TCP connection. For example, an entry
can be `{"unit":240,"position":2,"role":"grid_connection","grid_connection":"grid-east"}`
when the site's configuration declares that unit and grid connection. The
valid unit range is 1–247. Omitting `unit` selects the first unit of the
inverter's `units`.
`position` is the one-based occurrence of the meter model in the chain on
the selected unit. A chain consisting of Common followed by a meter model
uses position 2. Each unit and position pair can be assigned once, and
each grid connection can have one configured SunSpec meter. The
`grid_connection` role requires a declared grid connection on the site.
The `feeder` role and an omitted role leave the meter unbound to a grid
connection.

The driver reads each separately configured unit with FC03 at startup and
on the existing refresh cycle. Units come from configuration. The inverter's
`units` setting takes one or more different units from 1 to 247, unit 1 when
absent, and the settings of each unit are written to and confirmed from that
unit. External meter chains use
the standard meter decoder independently of the inverter's `sunspec_models`
list. Each complete meter chain carries its response unit, model position,
and its own acquisition evidence and receipt. A failed walk or rejected meter
observation produces no new reading for that meter. Inverter readings remain
available, and any prior meter reading retains its original receipt and ages
under `meter.freshness`.

## Development

Prerequisites:

- Go 1.22 or newer;
- Python 3; and
- `golangci-lint` v2.11.4 on `PATH` for the complete local gate.

Run:

```bash
./scripts/ci_local.sh
```

The offline gate validates
[`policy/registry-boundary.json`](policy/registry-boundary.json) against the
current tree. It enforces the one-registry public semantic boundary,
the public Modbus dependency, product import restrictions, forbidden ownership
directories, vendor neutrality for future standard-family source, and public
evidence for future vendor overlays. Python mutation tests prove that forbidden
imports and scope leakage fail while ordinary new domain files require no
inventory or hash update.

The policy does not inventory repository files, hash product code, lock a
documentation commit, inspect Git history, call GitHub, or access the network.
Local CI also runs terminology, formatting, vet, build, race tests, and lint.

Work remains one issue and one pull request at a time, with squash merge,
proportionate test-first evidence, applicable public documentation/evidence,
and blocker-driven review of the current head.

Gateway composition, registry dispatch, and live qualification remain separate
milestones outside this repository.

See [CONTRIBUTING.md](CONTRIBUTING.md) and [AGENTS.md](AGENTS.md).

## License

Implementation code and repository documentation are licensed under
[AGPL-3.0](LICENSE). Independently authored implementation-neutral protocol
facts belong in the public CC0-1.0 documentation lane, not in private fixtures
or bindings. See the
[Helianthus licensing model](https://github.com/Project-Helianthus/.github/blob/main/LICENSING.md).

## OutBack AXS candidate disposition

OutBack AXS source selection is `NO_GO` under
[docs-modbus PR #145](https://github.com/Project-Helianthus/helianthus-docs-modbus/pull/145)
and its [source/profile matrix](https://github.com/Project-Helianthus/helianthus-docs-modbus/blob/main/protocols/outback/axs-port-source-profile-matrix-v1.md).
The owner manual revision C declares `64110/282`; application note revision 5
declares `64110/420`. Neither supplies the required public product/firmware
binding and bounded read-operation contract. The historical 282-word constant
is candidate evidence only, and no OutBack layout is registered for decoding.

`NewAXSReadOnlyDecoder` creates an inert compatibility object. `Decode`
returns `ErrOutBackAXSSourceNotQualified` and an empty model for every input;
`EvaluateSnapshot` returns `NO_GO`, no match, and no selected interface or typed
model. Caller-supplied raw blocks and snapshots remain unchanged as evidence.
Model 64111 remains opaque; its conflicting source lengths do not admit it.
The OutBack API creates no acquisition request and exposes no transport or send
method. Future admission requires the additional public evidence specified by
the matrix and a separately reviewed implementation. This change does not
establish live qualification or product support.

## Tesla FC100 EVSE catalog

The Tesla Gen3 FC100 catalog is limited to the documented
[retained EVSE operation set](docs/tesla-fc100-evse-scope.md).
The Gen3 [read-path acquisition lifecycle](docs/tesla-gen3-read-acquisition.md)
acquires only the five retained observation operations through the
helianthus-modbus production endpoint; it adds no mutation path.

## Python lint baseline

Install the pinned tool from `requirements-lint.txt`, then run
`python3 scripts/check_python_lint.py`. All repository Python sources and tests
are checked with Ruff naming (`N`), complexity (`C90`, maximum 10), and statement
count (`PLR0915`, maximum 50) rules. Local caches, virtual environments and
vendored dependencies are excluded; source ignores and noqa do not hide debt.
The offline checker requires Ruff 0.15.10 and rejects source symlinks.

The generated [baseline](scripts/python-lint-baseline.json) records path, rule,
qualified symbol, diagnostic detail and measured values. New violations,
measured growth, duplicate occurrences and stale entries fail, including in
files with existing debt. After removing debt, regenerate with
`python3 scripts/check_python_lint.py --generate` and review the exact changes;
regeneration must never approve new or growing debt. Run the synthetic guard
tests with `python3 -m unittest discover -s tests -p test_python_lint.py`.
