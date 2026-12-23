// SPDX-License-Identifier: MIT

package node

import (
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/emcy"
	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/lss"
	"github.com/otfabric/go-canopen/mpdo"
	"github.com/otfabric/go-canopen/nmt"
	"github.com/otfabric/go-canopen/pdo"
	"github.com/otfabric/go-canopen/sdo"
	syncobj "github.com/otfabric/go-canopen/sync"
	"github.com/otfabric/go-canopen/timestamp"
	"github.com/otfabric/go-canopen/usdo"
)

// Stats is a snapshot of the counters of a [Node] and its services.
// Services the dictionary does not configure report zero counters.
type Stats struct {
	NodeID canopen.NodeID `json:"nodeId"`
	// State is the NMT slave's state, the one the heartbeat reports; at
	// boot-up it follows the boot-up message, which [Node.State] precedes.
	State canopen.NMTState `json:"state"`
	// Resets counts NMT resets (node and communication).
	Resets uint64 `json:"resets"`
	// Suppressed counts EMCY, SYNC and TIME messages not sent because
	// the node was not pre-operational or operational.
	Suppressed uint64 `json:"suppressed"`
	// OwnSYNCCoalesced counts SYNCs the node produced that were not
	// handed to the PDOs because the hand-over of an earlier one had not
	// run yet and a later one replaced it. The SYNCs themselves were sent
	// on time. A PDO still processing an earlier SYNC counts the ones it
	// skips itself (pdo.TPDOStats.SyncsDropped, pdo.RPDOStats.Coalesced).
	OwnSYNCCoalesced uint64 `json:"ownSyncCoalesced"`
	// EventsDropped counts events of the application's handlers dropped
	// because the handler's queue was full, or discarded by Close
	// ([WithEventQueue]). The events of [WithNMTCommandHandler] are
	// counted in CommandEventsDropped, those of the SDO, USDO and LSS
	// servers' handlers in the servers' own counters.
	EventsDropped uint64 `json:"eventsDropped"`
	// CommandEventsDropped counts the events of [WithNMTCommandHandler]
	// (the decisions about NMT commands) dropped because the handler's
	// queue was full, or discarded by Close.
	CommandEventsDropped uint64 `json:"commandEventsDropped"`
	// HandlerAbandoned counts handlers of the application still running
	// when Close stopped waiting for them.
	HandlerAbandoned uint64 `json:"handlerAbandoned"`
	// LogsDropped counts log records the node and its services dropped
	// because the logger's handler did not take them in time.
	LogsDropped uint64 `json:"logsDropped"`
	// StoreBusy counts store transactions refused because another one
	// ran; StoreAbandoned those that did not end within their bound
	// (outcome unknown); StoreResetSkipped the NMT resets that went on
	// without the stored parameters ([WithStore]).
	StoreBusy         uint64 `json:"storeBusy"`
	StoreAbandoned    uint64 `json:"storeAbandoned"`
	StoreResetSkipped uint64 `json:"storeResetSkipped"`

	NMT               nmt.SlaveStats             `json:"nmt"`
	SDO               sdo.ServerStats            `json:"sdo"` // since the last reset (the server is renewed, also after a refused one); HandlerAbandoned, Busy and EventsDropped since New
	Heartbeat         nmt.HeartbeatProducerStats `json:"heartbeat"`
	HeartbeatConsumer nmt.HeartbeatConsumerStats `json:"heartbeatConsumer"`
	Guard             nmt.GuardStats             `json:"guard"`
	EMCY              emcy.ProducerStats         `json:"emcy"`
	SYNC              syncobj.ConsumerStats      `json:"sync"`
	SYNCProducer      syncobj.ProducerStats      `json:"syncProducer"`
	TIME              timestamp.ConsumerStats    `json:"time"`
	TIMEProducer      timestamp.ProducerStats    `json:"timeProducer"`
	// TPDO and RPDO are keyed by PDO number.
	TPDO map[int]pdo.TPDOStats `json:"tpdo"`
	RPDO map[int]pdo.RPDOStats `json:"rpdo"`
	// MPDOProducer and MPDOConsumer are keyed by PDO number (TPDO and
	// RPDO respectively).
	MPDOProducer map[int]mpdo.ProducerStats `json:"mpdoProducer"`
	MPDOConsumer map[int]mpdo.ConsumerStats `json:"mpdoConsumer"`
	// LSS counts the LSS slave of WithLSS.
	LSS lss.SlaveStats `json:"lss"`
	// USDO counts the USDO server of WithFD (which replaces the SDO
	// server).
	USDO usdo.ServerStats `json:"usdo"`
}

// Stats returns a snapshot of the counters.
func (n *Node) Stats() Stats {
	s := Stats{
		NodeID: n.slave.NodeID(), State: n.slave.State(),
		Resets: n.resets.Load(), Suppressed: n.suppressed.Load(), OwnSYNCCoalesced: n.syncCoalesced.Load(),
		LogsDropped: callback.LogDropped(n.log),
		StoreBusy:   n.storeBusy.Load(), StoreAbandoned: n.storeAbandoned.Load(), StoreResetSkipped: n.storeSkipped.Load(),
		NMT: n.slave.Stats(), EMCY: n.emcy.Stats(),
		TPDO: make(map[int]pdo.TPDOStats, len(n.tpdos)),
		RPDO: make(map[int]pdo.RPDOStats, len(n.rpdos)),
	}
	n.mu.Lock()
	if n.srv != nil {
		s.SDO = n.srv.Stats()
	}
	n.mu.Unlock()
	if n.hbProd != nil {
		s.Heartbeat = n.hbProd.Stats()
	}
	if n.hbCons != nil {
		s.HeartbeatConsumer = n.hbCons.Stats()
	}
	if n.guard != nil {
		s.Guard = n.guard.Stats()
	}
	if n.syncC != nil {
		s.SYNC = n.syncC.Stats()
	}
	if n.syncP != nil {
		s.SYNCProducer = n.syncP.Stats()
	}
	if n.timeC != nil {
		s.TIME, s.TIMEProducer = n.timeC.Stats(), n.timeP.Stats()
	}
	for _, t := range n.tpdos {
		s.TPDO[t.Number()] = t.Stats()
	}
	for _, r := range n.rpdos {
		s.RPDO[r.Number()] = r.Stats()
	}
	s.MPDOProducer, s.MPDOConsumer = n.mp.stats()
	if n.lssS != nil {
		s.LSS = n.lssS.Stats()
	}
	if n.usdoS != nil {
		s.USDO = n.usdoS.Stats()
	}
	qs := n.q.stats()
	cs := n.q.cmd.Stats()
	s.EventsDropped, s.HandlerAbandoned = qs.Dropped+qs.Discarded, qs.Abandoned+cs.Abandoned
	s.CommandEventsDropped = cs.Dropped + cs.Discarded
	return s
}
