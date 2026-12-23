## Huawei PV strings

Each present photovoltaic string of a Huawei SUN2000 inverter, behind a
SmartLogger or an S-Dongle, is now published as a string below its inverter with
`pv.string.voltage`, `pv.string.current` and `pv.string.power`. The power is
computed from the voltage and current of one read. A string is present when both
words have a value and at least one of them is nonzero.

These readings are no longer published as DC inputs: `pv.dc.voltage` and
`pv.dc.current` of a Huawei `resource.dc_input` end, so a history kept under
them does not continue under the string facts. The inverter's aggregate DC power
is unchanged. The unused `HuaweiStringRows` builder of `driver/rows/pv` is
removed, and the SemReg module moves to the release that has the
inverter-to-string relation.
