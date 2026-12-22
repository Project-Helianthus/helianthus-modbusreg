## Relations of an inverter to its battery and PV array

An inverter read as one device with a battery is now coupled to that battery
and to its storage interface in the shared graph. This covers SunSpec devices
over Modbus TCP and each dongle-family inverter with a battery configured on
its own unit. A battery without a configured slot is coupled through its
interface only. When a PV system is configured, the graph also holds the PV
array behind each inverter and its relation to that inverter.
