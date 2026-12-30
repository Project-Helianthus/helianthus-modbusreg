# Retained points

A retained point is one numeric register value of one device. A host reads it
from the last poll; reading it sends no request.

## Shape

| Part | Value |
| --- | --- |
| Node kind | `native.device.inverter`, `native.device.battery`, `native.device.meter` or `native.device.charger` |
| Node contract | `modbusreg.retained_point` |
| Member schema | `modbusreg.retained_point.number`, or `.temperature` for kelvin |
| Member mode | `retained` |
| Member name | the point name |
| Member channel | the index, for an indexed point only |

One node holds one member. An observation carries the value and its time of
receipt. It is fresh for as long as the endpoint's freshness policy for the
device class states; an inverter energy counter takes the accumulator policy.
After that it is stale: it has an age and no value.

The time of receipt of a Huawei value is the completion of the read cycle that
read it, as for the endpoint's semantic publication. A paced cycle can last
minutes, so the age does not count the time between the read of a register group
and the end of its cycle. A point that the device
marks as not implemented, or for which it states no value, has no observation.
A value that cannot be decoded is stale without a value.

A value is converted to the unit of its point: a temperature to kelvin, `kW` to
watts, `Wh` to joules, `mV` to volts, and minutes and milliseconds to seconds.
A `kWh` value stays in kilowatt hours and a percentage stays a percentage.

## Names

| Family | Name | Index |
| --- | --- | --- |
| Growatt RS-485 battery | the field name, such as `soc` or `voltage` | `cell_voltage`: the cell, 1 to 32 |
| Growatt Protocol II inverter | the reading name, such as `aggregate_output_power` | `pv_input_…`: the PV input, 1 to 8; `string_…`: the string, 1 to 16 |
| Tesla Gen 3 charger | `vitals.…` or `lifetime.…` | none |
| SunSpec | `m<model>.<point>`, such as `m103.W` | the group of models 160, 714, 803 and 804 |
| Huawei inverter and meter | the reading name, such as `active_power` | PV string or MPPT tracker |
| Huawei plant and EMMA site | `plant_…` or `site_…` | none |
| Huawei battery | `storage_unit_…`, `storage_unit_<u>_pack_…` or `storage_system_…` | the storage unit, or the pack of storage unit `u` |

A label never holds a unit number, an address or a serial. A second or later
unit of an endpoint adds its place in the configured unit list, as in
`m103.p2.W` or `p2.active_power`; the meter units of a SunSpec endpoint take the
places after its inverter units. A second or later occurrence of one model in a
SunSpec chain adds its place among them, as in `m203.o2.W`. These names change
when the configured order of units, or the order of models in a chain, changes.

The built-in meter of a Huawei EMMA belongs to the EMMA itself, which the unit
list does not hold: its points add no place.

For SunSpec model 714, `PrtTyp` assigns each PV port to the inverter class and
each storage port to the battery class. Ports without either type have no
retained points. The fixed readings belong to the inverter class.

Huawei admission ratings keep the receipt of the cycle that read them.
Subsequent monitoring polls leave their age to increase until a new rating
read.

## Growatt Protocol II inverter

Every point is of the inverter class and has the reading of the last complete
FC04 image. Its time of receipt is that of the second window of the image, as
for the semantic publication, and it stays fresh for the `freshness` of the
options. A failed cycle, and an image with an undocumented run state, leave the
former reading to age. The register map states no sentinel, so a zero word is a
value of zero, also at a PV input or string without a connection.

| Unit | Points |
| --- | --- |
| watt | `aggregate_pv_input_power`, `aggregate_output_power`, `output_power_limit`, `pv_input_power` |
| volt | `phase_1_voltage` to `phase_3_voltage`, `line_voltage_rs`, `line_voltage_st`, `line_voltage_tr`, `battery_voltage`, `positive_bus_voltage`, `negative_bus_voltage`, `pid_bus_voltage`, `pv_input_voltage`, `string_voltage` |
| ampere | `phase_1_current` to `phase_3_current`, `pv_input_current`, `string_current`, and the `_load_current`, `_load_harmonic_current` and `_compensated_harmonic_current` of `phase_r`, `phase_s` and `phase_t` |
| kilowatt hour | `generated_energy_today`, `generated_energy_total`, `pv_energy_total`, `pv_input_energy_today`, `pv_input_energy_total` |
| hertz, second, percent, kelvin | `grid_frequency`, `total_work_time`, `real_output_power_percent`, `inverter_temperature` |

## Tesla Gen 3 charger

A charger declares the points of a message when its options name the read of
that message. They stay fresh for the `freshness` of the options.

| Unit | `vitals.` | `lifetime.` |
| --- | --- | --- |
| second | `uptime`, `session_duration` | `uptime`, `charging_time` |
| kelvin | `pcba_temperature`, `handle_temperature`, `mcu_temperature` | `average_startup_temperature` |
| volt | `input_thermopile_voltage`, `prox_voltage`, `pilot_high_voltage`, `pilot_low_voltage`, `vehicle_voltage`, `line_earth_voltage`, `neutral_earth_voltage` | |
| watt | `instantaneous_power` | |
| count | | `alert_count`, `contactor_cycles`, `contactor_cycles_loaded`, `thermal_foldbacks`, `charge_starts` |
| joule | | `charging_energy`, `discharging_energy` |

A member that the last reply leaves out has no observation. The station omits a
scalar that is zero, and the reply does not tell that from a member it does not
report, so the point states no zero. The power is a wrapper: a reply that
carries it without a number states a power of zero. A number that is not finite,
and an energy that is negative, covers a period or does not have accumulation
type 1, are an observation without a value.

A vitals reply without its vitals message changes nothing, as for the semantic
publication. A lifetime reply without its statistics leaves the lifetime points
without an observation. The driver has a layout of both messages for firmware
26.34.0 and 26.42.0. On another firmware the points have no observation.

## Left out

- Texts, identifiers, states, modes and bit words.
- Dates, heartbeats, scale factors, curve and schedule models (126 to 144 and
  705 to 712) and the environmental models.
- Ampere-hour values, and values without a native family: apparent and reactive
  power and energy, irradiance, resistance, conductance, angles and rates such
  as percent per second.
- Huawei registers that have an address for a name.
- Growatt Protocol II: the apparent power of the phases and the reactive power
  and energy readings; `output_apparent_power` and `output_reactive_power`,
  which the register map states in watts, and `reactive_energy`, which it states
  in kilowatt hours; `pv_isolation` in kilohm; every word that the decoder keeps
  raw, such as the IPM and boost temperatures and the power factor; and word 113
  of the MAX family, which has the name of word 101,
  `real_output_power_percent`, and nothing that tells the two apart.
- Tesla Gen 3 charger: the ground resistance in ohm; the line current, whose unit
  is provisional; the connector cycles, which have no description; the vehicle
  identification number; the persistent and provisional current limits, which are
  settings that `read-current-limits` serves; and the readings of the other
  messages, which the driver keeps as payloads.
- The legacy Wall Connector.
