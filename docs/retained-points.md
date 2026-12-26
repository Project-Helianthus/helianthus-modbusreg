# Retained points

A retained point is one numeric register value of one device. A host reads it
from the last poll; reading it sends no request.

## Shape

| Part | Value |
| --- | --- |
| Node kind | `native.device.inverter`, `native.device.battery` or `native.device.meter` |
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

## Left out

- Texts, identifiers, states, modes and bit words.
- Dates, heartbeats, scale factors, curve and schedule models (126 to 144 and
  705 to 712) and the environmental models.
- Ampere-hour values, and values without a native family: apparent and reactive
  power and energy, irradiance, resistance, conductance, angles and rates such
  as percent per second.
- Huawei registers that have an address for a name.
- The Tesla Gen 3 charger, Growatt Protocol II and the legacy Wall Connector.
