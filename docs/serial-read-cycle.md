# Serial read cycle

`growatt_bms_rs485`, `protocol_ii` and `sunspec_rtu` read the device at start
and then on a cycle while the instance runs. `pacing.cycle` in the family block,
expressed in nanoseconds, is the time between the starts of two cycles. An
omitted cycle and a cycle of zero both take 30 s. A negative cycle is refused.

A failed cycle publishes nothing: the former values keep their receipt and age
under their freshness policy until a cycle succeeds. After a transport fault the
next cycle recovers the serial line, and opens the port again when the line
cannot recover. The instance does not start again. The resources keep their
identifiers, and the native members answer with the last reading.

`observe-growatt-storage` reads the battery between cycles. A `protocol_ii`
inverter publishes either its operating status or its fault; a later reading
withdraws the one it no longer states.
