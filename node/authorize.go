// SPDX-License-Identifier: MIT

package node

import (
	"errors"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/nmt"
)

// WithNMTAuthorizer makes the node's NMT slave ask a about every NMT
// command addressed to the node before executing it (nmt.WithAuthorizer
// says when it runs, with which context, and what a refusal is: the
// command is discarded; NMT has no response). The node's other decision
// points are options of its services: sdo.WithAuthorizer in
// [WithSDOServerOptions], usdo.WithAuthorizer in
// [WithUSDOServerOptions] and lss.WithAuthorizer in [WithLSS].
//
// The SDO server stops answering when it receives a reset or stop
// command addressed to the node, so that no request after the command is
// answered by a server the reset replaces or by a stopped node
// (sdo.WithResetFence); the USDO server of a CANopen FD node stops
// answering at a stop command (usdo.WithStopFence). When a reset is
// refused, the node replaces its SDO server as a reset would, without
// the reset; when a stop is refused, the server (SDO or USDO) answers
// again. Either way a transfer in progress at the command ends without
// an abort, and the requests received while the decision was pending
// are not answered.
func WithNMTAuthorizer(a nmt.Authorizer) Option {
	return func(c *config) { c.nmtAuth = a }
}

// WithNMTCommandHandler calls h with the decision about every NMT
// command addressed to the node (nmt.WithCommandHandler); for a refused
// reset, after the SDO server was replaced (the requests received from
// then on are answered). It runs as [WithStateHandler] describes: the
// command may have been executed by the time it runs.
func WithNMTCommandHandler(h func(nmt.CommandEvent)) Option {
	return func(c *config) { c.onCommand = h }
}

// nmtOptions returns the options of the NMT slave for the decision
// points of the node.
func (n *Node) nmtOptions() []nmt.Option {
	var opts []nmt.Option
	if n.cfg.nmtAuth != nil {
		opts = append(opts, nmt.WithAuthorizer(n.cfg.nmtAuth))
	}
	if n.cfg.nmtAuth != nil || n.cfg.onCommand != nil {
		opts = append(opts, nmt.WithCommandHandler(callback.Lib(n.onCommand)))
	}
	return opts
}

// onCommand follows the decision about an NMT command: the SDO server
// fenced itself at a reset command, which is not executed when refused,
// so the node replaces the server, and the SDO or USDO server disabled
// itself at a stop command, so the node enables it again for the state
// that holds; then the application's handler, which finds the server
// answering.
func (n *Node) onCommand(ev nmt.CommandEvent) {
	reset := ev.Command == canopen.NMTResetNode || ev.Command == canopen.NMTResetCommunication
	switch {
	case !ev.Refused || n.closed.Load():
	case ev.Command == canopen.NMTStop:
		n.applyState()
	case reset && !n.cfg.fd:
		n.renewServer()
	}
	if q := n.q.cmd; q != nil {
		q.Push(ev)
	}
}

// renewServer replaces the SDO server, which fenced itself at a reset
// command the Authorizer refused. A Close meanwhile waits for it (the
// slave's goroutine runs it) and then closes the new server.
func (n *Node) renewServer() {
	n.mu.Lock()
	old := n.srv
	n.mu.Unlock()
	if old == nil {
		return // an unconfigured node: no server to renew
	}
	_ = old.Close()
	srv, err := n.newServer()
	n.mu.Lock()
	n.srv = srv // nil when it failed
	n.mu.Unlock()
	if err != nil {
		n.log.Warn("node: SDO server after a refused reset", "error", err)
		return
	}
	srv.Fence()
	n.applyState()
}

// errServerOptions is the error of New given the options of a server the
// node does not have.
var (
	errSDOOnFD     = errors.New("node: WithSDOServerOptions on a CANopen FD node, which has a USDO server instead (WithUSDOServerOptions)")
	errUSDOClassic = errors.New("node: WithUSDOServerOptions without WithFD: a classical node has an SDO server (WithSDOServerOptions)")
)

// checkServerOptions fails when options are given for a server the node
// does not run, which would leave them (an Authorizer among them)
// unused.
func (c *config) checkServerOptions() error {
	switch {
	case c.fd && len(c.sdoOpts) > 0:
		return errSDOOnFD
	case !c.fd && len(c.usdoOpts) > 0:
		return errUSDOClassic
	}
	return nil
}
