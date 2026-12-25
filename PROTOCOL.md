# CANopen protocol introduction

For readers who do not know CANopen yet. It explains the words and the shape
of the protocol that the other documents of `go-canopen` assume. It does not
replace the CiA specifications. If CAN itself is new to you, read
[go-canbus's introduction](https://github.com/otfabric/go-canbus/blob/main/PROTOCOL.md)
first.

## What it is

CAN moves small frames without saying what they mean. CANopen gives them a
meaning: it defines how a device describes itself, how it is configured,
started and watched, and how it exchanges process data. It is used in motion
control, machines, medical devices, lifts and battery systems.

CAN in Automation (CiA) publishes it. CiA 301 is the base; device profiles
build on it, such as CiA 402 for drives and CiA 401 for I/O modules. CANopen
FD (CiA 1301) is the version for CAN FD.

`go-canopen` implements both the device and the network manager;
[LIMITATIONS.md](LIMITATIONS.md) lists what it does not do.

## Roles and data model

A network has up to 127 **nodes**, each with a **node-ID** from 1 to 127. One
of them is usually the **NMT master**, which starts and stops the others.

Everything in a node is an entry of its **object dictionary**, a table with a
16-bit index and an 8-bit sub-index. `0x1000` is the device type, `0x1018`
the identity, `0x6041` the status word of a drive. Reading a parameter,
changing a setting and defining the process data are all reads and writes of
this table. A text file from the vendor, the **EDS**, lists it.

Two services move the data:

- **SDO** reads or writes one entry, with an answer. For configuration.
- **PDO** sends up to 8 octets of process data without a request or an
  answer. For values that change all the time.

## On the wire

A CAN identifier in CANopen is called a **COB-ID**. By default it is a
function code plus the node-ID, so a trace can be read at sight:

| COB-ID | Service | From |
|---|---|---|
| `0x000` | NMT command | master |
| `0x080` | SYNC | one producer |
| `0x080` + node | EMCY, emergency | node |
| `0x180` + node | first transmit PDO | node |
| `0x200` + node | first receive PDO | the node's controller |
| `0x580` + node | SDO answer | node |
| `0x600` + node | SDO request | client |
| `0x700` + node | heartbeat and boot-up | node |

| Layer | Role | Package |
|---|---|---|
| CAN | frames and adapters | [go-canbus](https://github.com/otfabric/go-canbus) |
| Services | one package each | `sdo`, `pdo`, `nmt`, `emcy`, `sync`, `lss` |
| Data | object dictionary, EDS files | `od`, `eds` |
| Roles | a complete device, a network manager | `node`, `master` |

Numbers are sent with the least significant octet first.

## A typical exchange

```mermaid
sequenceDiagram
    participant M as Master
    participant N as Node 5
    N-->>M: 0x705 boot-up
    M->>N: 0x605 SDO: write 0x1017, heartbeat every 1000 ms
    N-->>M: 0x585 SDO: done
    M->>N: 0x000 NMT: start node 5
    loop while operational
        N-->>M: 0x185 PDO: inputs
        M->>N: 0x205 PDO: outputs
        N-->>M: 0x705 heartbeat: operational
    end
```

A refused SDO is answered with an abort code that says why. A heartbeat that
stays away tells the master that the node is gone.

## Terms

| Term | Meaning |
|---|---|
| Object dictionary, OD | the table of everything a node has |
| COB-ID | the CAN identifier of a service |
| SDO | service data object: confirmed access to one entry |
| PDO | process data object; TPDO is sent by the node, RPDO received by it |
| PDO mapping | the entries that say which objects a PDO carries |
| NMT state | initialising, pre-operational, operational or stopped; PDOs flow only when operational |
| SYNC | a frame that makes nodes sample or apply values at the same time |
| EMCY | a frame a node sends when it finds an internal error |
| LSS | the service that gives a node its node-ID and bit rate |
| EDS, DCF | the description file of a device type, and of one configured device |

## Security

CANopen adds none to CAN: every node on the bus can write any object, stop
any other node or pretend to be the master. Keep the bus closed.
[SECURITY.md](SECURITY.md) describes what this library checks.

## What to read next

- [README.md](README.md): install and quick start
- [examples/README.md](examples/README.md): runnable examples
- [LIMITATIONS.md](LIMITATIONS.md): what is not implemented
- the [CiA specifications](https://www.can-cia.org/), available from CAN in
  Automation
