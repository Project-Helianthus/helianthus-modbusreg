# Tesla Gen3 read-path acquisition lifecycle

`Gen3ReadAcquisition` owns the configured Wall Connector Gen3 endpoint and
admits five baseline FC100 observations: Common system information, vitals,
lifetime statistics, Wall Connector system information, and load-sharing state.
See the [catalog](tesla-fc100-evse-scope.md) for the family/tag pairs.

The driver's read floor is `wc3_24_44_3`. It compares identified firmware
versions numerically, admits later builds with compatible activation,
private-function and operation capabilities, and retains the incoming label
and disposition. The baseline has grade `Proven` and the other admitted
builds have grade `Hypothesis`. A below-floor, unidentified, or
capability-incompatible build has a named reason and sends nothing; a legacy
identity is not a Gen3 candidate. This is product admission, not a statement
of protocol applicability. The RS-485 Site Controller Protocol §§1.5 and 4.2
states applicability per firmware; behavior for an unnamed build is not
specified. MID is a separate firmware line.

## State machine

```text
stopped --Start--> activating --driver confirmation or qualified probe--> ready
ready --Acquire/PollOnce or an admitted native call--> ready
ready --observation fencing failure--> recovering --Recover ok--> ready
ready --fenced mutation exchange or rejected terminal decoding--> unavailable
recovering|activating --failure--> unavailable
unavailable --Restart with an unchanged activation epoch--> ready
unavailable --Restart before observed activation--> activating
any --Close--> closed
```

The host supplies the activation driver. The RS-485 Site Controller Protocol
§§3.1–3.6 defines conditions, reevaluation, and firmware-specific attempts.
For 24.44.3 and 26.34.0 the start-up tokens have no RTU envelope. The peer
returns the six probe bytes unchanged without added delay; evaluation waits
at most 2 ms nominally when no echo byte has arrived. The station attempts ten times on 24.44.3, MID 25.2.2, 26.18.0 and 26.34.0;
24.28.3 keeps probing. Latest accepted arrival and the interval between
attempts are not specified. The local lifecycle
reuses activation across transport recovery or local Restart only while the
station's activation epoch is unchanged. After observed activation, local
`Restart` opens a successor endpoint in the same epoch, enters `ready`, and
sends nothing. It neither resets the station nor detects a station reset.
A station reset or a change that invalidates activation requires a new
lifecycle and activation decision. The optional readiness probe is a single
planned observation when the driver sees no activation event.

Admission binds the owned endpoint instance, node, endpoint label, exact
planned payload and transport generation. Modbus owns framing, integrity,
single-attempt exchanges and bounded recovery. The lifecycle owns admission,
decoding and retained evidence. Concurrent acquisitions, restart and native
mutations contend for the same single-flight reservation, the line. Observation
retries stay within `MaxAttempts` and `AcquisitionDeadline`. Mutation exchanges
and their reserved reads do not retry or cross into a successor generation.

## Who waits for the line

| Call | Line taken |
| --- | --- |
| `PollOnce`, `Run`, `Start` | returns `ErrTeslaGen3ReadAcquisitionBusy` at once |
| `Acquire`, `ConfigurePersistentCurrent`, `SetProvisionalCurrentLimit`, native commands | waits, in the order of arrival |
| `Restart` | busy while no command waits; otherwise ends the waits, then waits for the running exchange |

A wait ends with the context of the call, and for the stored current also with
`input.Deadline`; no other limit applies to it. It then sends nothing and returns
an error that matches `ErrTeslaLineWait` and the context's error.
`AcquisitionDeadline` starts when the call takes the line, except for the stored
current, whose deadline is its own. The checks of a command keep their order and
run once it has the line. Before each operation `PollOnce` gives way to the
waiting commands and continues after the last of them.

`Close` ends every wait with `ErrTeslaGen3ReadAcquisitionClosed`. `Restart` ends
it with `ErrTeslaLineWaitRestarted`, also for a command that finds the line taken
while the restart runs. `Withdraw` ends it with the reason of the owner and
refuses every later command; the charger reader calls it when it stops.
`WithTeslaLineWaitEnd` adds a second end to the wait of one call, which the
current-limit writer uses for its stop and for a stated end time.
`WithTeslaLimitEnd` states that end for a limit: after a wait the setter sends
the seconds then left.

## Vitals

`Acquire` and `PollOnce` decode a correlated family-6 tag-2 terminal on
identified firmware 26.34.0 or 26.42.0. The TEDAPI Specification
§§6.4.1, 6.6.1, 8 and 9.3 defines the `vitals` member and its layout.
This is a decoding decision, not an extension of read admission. Other
builds keep the native terminal without assigning typed values. The
optional activation probe establishes readiness, not a typed vitals read.

`Gen3ReadRecord.Vitals()` gives a copy of the decoded record for an accepted
read containing that member. Scalar defaults do not erase wire presence:
explicit zero or false differs from an omitted scalar. An omitted wrapper
reports no value; an empty wrapper reports the default scalar and records
that the scalar itself was omitted. See the [vitals catalog entry](tesla-fc100-evse-scope.md)
for units and interpretation.

The charger reader publishes two facts from that record:

- `evse.status.connection` on the connector;
- `evse.ac.total_active_power` on the charger, from `instantaneousPowerWatts`,
  in `unit.watt`, positive from the supply through the connector into the
  vehicle. The specification gives no meaning to a negative value; the value is
  published as read.

The power fact holds the exact binary32 number, never a rounded one. A
canonical decimal holds 18 decimal places; a number that needs more, which only
a magnitude below 32 W can, gives no power fact. A later reply without the
wrapper, with a number that is not finite or with one that needs more places
takes the power fact away; an absent value is never published as 0. A reply
without the `vitals` member changes neither fact. The other members stay native
(`NativeOnlyVitals()`).

`TerminalBody()` and `ResponseADUs()` return detached copies. Additional
members remain in the native body. A malformed typed response, including a
wrong documented singular wire type or a duplicate singular member, retains
the receipt as the last attempt without replacing `LastGood`. An out-of-date
receipt or a receipt from the wrong transport generation likewise cannot
publish a new typed value. Retained historical values still carry the
existing `Fresh` and `Current` flags. Poll selection, cadence and write
admission are unchanged.

## Readback and native calls

The current-limit operation is admitted on 24.44.3 and on every later version,
with nothing but the version in the configuration, and is refused below 24.44.3
or for an unidentified version. A version uses the layout of the highest of
24.44.3, 26.34.0 and 26.42.0 that is not above it; MID 25.2.2 follows the same
rule. The TEDAPI Specification §§6.4.10–6.4.11 specifies the RS-485 exchange on
26.34.0 and 26.42.0 and states no behaviour for a version it does not name, so
the choice of the layout for such a version is the choice of the driver.

The empty family-6 t27 request and t28 reply are selected separately from the
baseline reads and the setter. Only inclusion in `Operations` schedules a poll;
a valid t28 window can separately enable a reserved read, and the setter needs
that window. `Retained` exposes the last good t28 and the latest attempt;
`ProvisionalReadback` returns a copy of the typed values and their wire
presence. Malformed, duplicate, or wrong-type documented members cannot replace
last-known-good evidence.

`SetProvisionalCurrentLimit` requires ready state and a valid t28 window. It
sends t25 once and reads t27 → t28 within one single-flight reservation and
deadline. No bound is read before it: the station decides about the current and
the lifetime, and a status reply, such as 9, 3 or 13, is the result of the set
with its code. A request is one of these:

- a current of at least 6 A with a lifetime of 0 to 86399 seconds, sent as
  given, and inhibit false. A larger lifetime is refused with the bound of the
  t25 `limitTimeoutS` field, and 1 to 5 A is refused;
- a current of 0 A, a pause, sent as 6 A with the stated lifetime and inhibit
  true;
- `Release`, with no other member, on the layouts of 26.34.0 and 26.42.0.

With the layout of 24.44.3 the reply to t25 is the empty t26. With the layouts
of 26.34.0 and 26.42.0 it is a t25, which can equal the request (RS-485 Site
Controller Protocol §5.4). On 26.34.0 the returned timeout is remaining time, so
a smaller present value is not a mismatch; expiry returns to the hardware
default, and a zero timeout removes the limit (TEDAPI Specification §7.1.1). The
effect of a zero lifetime on other versions is not specified.

A release ends the renewal and is not renewed. It is acknowledged and its t28
kept; it is not reported as a confirmation of an allocated current.

| Layout | t25 of the release |
| --- | --- |
| 26.34.0 | the removal form: current 0, timeout 0, inhibit false |
| 26.42.0 | `maxOutputCurrentAmps` of the 6/5 → 6/6 settings reply, read in the same reservation; 900 seconds, inhibit false |
| 24.44.3 | the configured current of the latest t28 of the generation, read first if there is none; 900 seconds, inhibit false |

Without a configured current on the last two, because it is missing, zero,
below 6 A or the read failed, no t25 is sent, the renewal ends and the result
says that the limit runs out by itself.

## Limit lifetime

`evse.operation.set_allocated_current` sends a lifetime of 900 seconds and the
writer sends the same request again every 300 seconds while the limit is in
force. A set that the station rejects had no effect and leaves that renewal.

`evse.operation.set_allocated_current_with_expiry` takes
`evse.limit.allocated_current` and `evse.limit.allocated_current_expiry`, a UTC
time after the present one and at most 86399 seconds ahead. The t25 carries the
whole seconds up to that time, a started second counted as one. The request is
not renewed: the station ends it, and the graph shows its end as
`evse.limit.allocated_current_expiry`. SemReg requires the capability of this
operation to carry one constraint of `evse.limit.allocated_current`; it states
the minimum limit of 6 A and admits or refuses no request.

## Supply operation

A build with a setter offers three operations on the charger:
`evse.operation.set_allocated_current` and
`evse.operation.set_allocated_current_with_expiry` on the connector and
`evse.operation.set_supply` on the charger. They share one request in force. A
build without a setter offers none of them.

| `evse.operation.set_supply` | Native request |
| --- | --- |
| `disabled` | the pause |
| `charging_enabled` with `evse.limit.allocated_current` | a set of this current, rounded down to whole amperes |
| `charging_enabled` without a current | the release |

`disabled` takes no parameter. A rounded current below 6 A is refused before the
set; no configured current bounds it. `evse.limit.minimum_charge_current`
is satisfied when it is not above the current that is sent and refused
otherwise. On the layouts of 26.34.0 and 26.42.0 no station current is known
before the send, so a release accepts a minimum of at most 6 A. `discharging_enabled`,
`evse.limit.discharging_enabled_until` and
`evse.limit.maximum_discharge_current` are refused with a reason that names
them.

`evse.limit.charging_enabled_until` is a UTC time after the present one. At
that time the writer ends the renewal and sends the pause, which is then renewed
like any pause; while no t25 is handed to the station it tries again every
second. A later request of either operation that sends a t25 replaces the end
time, except one that the station rejects. The end time is not kept across a
restart of the host; the native timeout of 900 seconds then ends the limit.

The reader publishes `evse.status.supply` on the charger: `disabled` while the
charger inhibits charging, and `charging_enabled` once the readback of a set
reports no pause. A later readback without a pause keeps that value. The
capability of the operation carries `charging_enabled` as its one constraint,
as the pack requires, also before any such observation.

The result keeps intent, encoded values and the native phase
receipts separately. A successful set reply does not confirm applied current.
Only correlated readback in the same generation contributes to `match`,
`mismatch` or `unknown`; absent members are not synthesized. The legacy
matching-only record is limited to the compatibility path. A failed
confirmation keeps the successful set receipt. A transmitted t25 or a
post-acknowledgement readback can time out without confirming the effect.
If only the settings query of a release ran and no t25 was sent, `NoSend`
refers to t25; the query receipt is retained in the result.

`ConfigurePersistentCurrent` writes the stored maximum current. It takes a
`PersistentSettingsRequest` with signed current, a caller operation identity,
and a deadline, and returns a `PersistentSettingsResult` that keeps requested
and returned current separate. It requires the settings write to be qualified
(`PersistentCurrentOnlyQualified` and the exact schema), a version of 24.44.3 or
later, a valid settings retention window and caller-supplied
`PersistentIdentityCapacity`.

One call uses one reservation, lifecycle generation and deadline for two
exchanges:

1. 6/5 → 6/6 reads the present settings. A member absent from them has its
   default value.
2. 6/7 sends `maxOutputCurrentAmps` as requested and `gmiMode`, `country` and
   `thirdPartyVehicleMode` as read, all four also with a default value. The
   6/8 reply returns settings.

No 6/7 is sent when the read gets a status reply, a Modbus exception, no reply,
another reply or an invalid one, or a reply without settings, as in factory
state. The result is then a refusal with `NoSend`, which refers to the 6/7, and
states the reason.

The 6/8 reply decides the result: the returned current equals the requested one
(`match`) or differs from it (`mismatch`). Without a reply the outcome is a
timeout and the comparison stays `unknown`; a status reply keeps its status.
`Prerequisite` holds the record of the read and `Receipt` that of the write. A
returned current becomes the configured current of the graph; a t28 received
before that reply does not replace it.

Once a frame of a call has gone to the station, its identity keeps the first
result. A matching duplicate returns historical disposition rather than sending
or promoting freshness. A changed intent for an existing identity is rejected.
The receipt expires according to the caller's window; the identity still
occupies capacity so expiry cannot turn an old call into a new mutation.
Reaching capacity denies new identities rather than overwriting the duplicate
guard. Restart does not rebind history. The write is never retried and never
renewed.

A driver instance with the persistent setting offers the native method
`configure_persistent_current` with the members `max_output_current_amps`,
`operation_identity` and `deadline`. Its reply holds the native result, the
frames of the read and of the write, and a publication error if there is one.
The method is not a shared operation of the graph.

## Evidence boundary

Records retain the version, operation and family/tag pair, lifecycle epoch,
endpoint instance, transport generation and request identifier, timestamps,
exact request and response ADUs, outcome and available status. `Current`
requires the live epoch, instance, and generation; expiry discards reusable
ordinary retained payloads. Evidence is not charging-current confirmation,
qualification for a different operation, or permission to act on hardware.
