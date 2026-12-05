// SPDX-License-Identifier: MIT

package usdo

import (
	"context"
	"testing"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/virtual"
	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/nmt"
)

// nmtFrame sends an NMT module control command, as a CANopen FD master
// does (fd) or as a classical frame.
func nmtFrame(t testing.TB, bus *canbus.Bus, fd bool, data ...byte) {
	t.Helper()
	f, err := canbus.NewStandard(canopen.FuncNMT, data)
	if err != nil {
		t.Fatal(err)
	}
	if fd {
		f = nmt.ToFD(f, false)
	}
	if err := bus.Send(context.Background(), &f); err != nil {
		t.Fatal(err)
	}
}

// nextTick waits until the clock moved on: on a clock that ticks
// coarsely (Windows), frames sent at once carry the time of a call made
// just before.
func nextTick() {
	t0 := time.Now()
	for !time.Now().After(t0) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(time.Millisecond)
}

// TestServerStopFence: with WithStopFence the server disables itself at
// a stop command for its node-ID (or all nodes), in the order the
// command and the requests arrived: a request after the command is not
// answered and the transfers in progress are dropped, whenever the
// node's state change gets to disable the server. A SetEnabled(true)
// after the command (the node entered another state) enables it again,
// and a stop command received before that SetEnabled(true) but handled
// after it does not disable it again.
func TestServerStopFence(t *testing.T) {
	p := fdPorts(t, 2)
	srv, _ := startServer(t, p[0], 5, WithStopFence())
	r := newRaw(t, p[1])
	upload := func() bool {
		t.Helper()
		r.send(1, Message{Dest: 5, Cmd: CmdUpload, Session: 1, Index: idxU8})
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err := r.sub.Receive(ctx)
		return err == nil
	}
	nmtFrame(t, p[1], true, byte(canopen.NMTStop), 6) // another node
	nmtFrame(t, p[1], true, byte(canopen.NMTStart), 5)
	nmtFrame(t, p[1], true, byte(canopen.NMTStop)) // malformed: 1 byte
	nmtFrame(t, p[1], true, byte(canopen.NMTStop), 0x80)
	if !upload() || !srv.Enabled() {
		t.Fatal("disabled by a frame that stops no node or another one")
	}
	// A transfer in progress at the stop is dropped without an abort.
	r.send(1, Message{Dest: 5, Cmd: CmdDownloadInit, Session: 2, Index: idxDomain, Size: 100})
	if _, m := r.recv(time.Second); m.Cmd != CmdDownloadInitOK {
		t.Fatal(m)
	}
	nmtFrame(t, p[1], true, byte(canopen.NMTStop), 5)
	if upload() || srv.Enabled() {
		t.Fatal("answered after a stop of its node")
	}
	if srv.Sessions() != 0 {
		t.Fatalf("%d sessions after the stop", srv.Sessions())
	}
	srv.SetEnabled(true) // the node entered Pre-operational after the stop
	if !upload() || !srv.Enabled() {
		t.Fatal("not enabled again")
	}
	nextTick()                                         // a stop at the time of SetEnabled(true) cannot be ordered
	nmtFrame(t, p[1], false, byte(canopen.NMTStop), 0) // classical, all nodes
	if upload() || srv.Enabled() {
		t.Fatal("answered after a stop of all nodes")
	}
	// The node-ID the server follows is the one it has now.
	if err := srv.SetNodeID(7); err != nil {
		t.Fatal(err)
	}
	srv.SetEnabled(true)
	nextTick()
	nmtFrame(t, p[1], true, byte(canopen.NMTStop), 5)
	nmtFrame(t, p[1], true, byte(canopen.NMTStop), 7)
	eventually(t, "a stop of the new node-ID", func() bool { return !srv.Enabled() })

	// A stop received before the last SetEnabled(true) is stale.
	before := time.Now()
	srv.SetEnabled(true)
	if srv.stopped(before) || !srv.Enabled() {
		t.Fatal("disabled by a stop received before SetEnabled(true)")
	}
	if !srv.stopped(time.Now().Add(time.Millisecond)) || srv.Enabled() {
		t.Fatal("not disabled by a stop received after SetEnabled(true)")
	}
	// A stop with the time of SetEnabled(true) cannot be ordered.
	srv.SetEnabled(true)
	srv.enMu.Lock()
	at := srv.enabledAt
	srv.enMu.Unlock()
	if srv.stopped(at) || !srv.Enabled() {
		t.Fatal("disabled by a stop with the time of SetEnabled(true)")
	}
}

// TestServerNoStopFence: without WithStopFence a stop command does not
// concern the server (the application disables it with SetEnabled).
func TestServerNoStopFence(t *testing.T) {
	p := fdPorts(t, 2)
	srv, _ := startServer(t, p[0], 5)
	r := newRaw(t, p[1])
	nmtFrame(t, p[1], true, byte(canopen.NMTStop), 5)
	r.send(1, Message{Dest: 5, Cmd: CmdUpload, Session: 1, Index: idxU8})
	if _, m := r.recv(time.Second); m.Cmd != CmdUploadExpedited || !srv.Enabled() {
		t.Fatalf("%v, enabled %v", m, srv.Enabled())
	}
	// handle, as a test or a fuzz target calls it: an NMT frame is not a
	// request.
	f, _ := canbus.NewStandard(canopen.FuncNMT, []byte{byte(canopen.NMTStop), 5})
	f.Timestamp = time.Now().Add(time.Second)
	if rs := srv.handle(&f); len(rs) != 0 || !srv.Enabled() {
		t.Fatalf("NMT frame without the fence: %v, enabled %v", rs, srv.Enabled())
	}
}

// noStamp is a transport whose frames carry no receive timestamp.
type noStamp struct{ canbus.Transport }

func (n noStamp) Receive(ctx context.Context, f *canbus.Frame) error {
	err := n.Transport.Receive(ctx, f)
	f.Timestamp = time.Time{}
	return err
}

// TestServerStopFenceNoTimestamp: a stop command without a receive
// timestamp cannot be ordered against SetEnabled, so it leaves the server
// to the node's state change (a late, stale command must not disable a
// server enabled after it).
func TestServerStopFenceNoTimestamp(t *testing.T) {
	vb := virtual.New(virtual.Config{Name: "usdo-nostamp"})
	t.Cleanup(func() { _ = vb.Close() })
	port := func(wrap func(canbus.Transport) canbus.Transport) *canbus.Bus {
		p, err := vb.Open(virtual.WithFD())
		if err != nil {
			t.Fatal(err)
		}
		b, err := canbus.NewBus(wrap(p))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = b.Close() })
		return b
	}
	a := port(func(p canbus.Transport) canbus.Transport { return p })
	b := port(func(p canbus.Transport) canbus.Transport { return noStamp{p} })
	srv, _ := startServer(t, b, 5, WithStopFence())
	r := newRaw(t, a)
	nmtFrame(t, a, true, byte(canopen.NMTStop), 5)
	r.send(1, Message{Dest: 5, Cmd: CmdUpload, Session: 1, Index: idxU8})
	if _, m := r.recv(time.Second); m.Cmd != CmdUploadExpedited || !srv.Enabled() {
		t.Fatal("a stop without timestamp disabled the server")
	}
}

// TestStopCommandFrames: the server takes for a stop command exactly the
// frames the NMT slave of a CANopen FD node executes as one for its node.
func TestStopCommandFrames(t *testing.T) {
	p := fdPorts(t, 1)
	srv, _ := startServer(t, p[0], 5, WithStopFence())
	mk := func(flags canbus.Flags, n uint8, data ...byte) canbus.Frame {
		f := canbus.Frame{ID: canopen.FuncNMT, Flags: flags, Len: n}
		copy(f.Data[:], data)
		return f
	}
	stop := byte(canopen.NMTStop)
	tests := []struct {
		name string
		f    canbus.Frame
		want bool
	}{
		{"stop", mk(0, 2, stop, 5), true},
		{"stop FD", mk(canbus.FlagFD, 2, stop, 5), true},
		{"stop FD BRS", mk(canbus.FlagFD|canbus.FlagBRS, 2, stop, 5), true},
		{"stop, all", mk(canbus.FlagFD, 2, stop, 0), true},
		{"stop other node", mk(canbus.FlagFD, 2, stop, 6), false},
		{"start", mk(canbus.FlagFD, 2, byte(canopen.NMTStart), 5), false},
		{"reset node", mk(canbus.FlagFD, 2, byte(canopen.NMTResetNode), 5), false},
		{"1 byte", mk(canbus.FlagFD, 1, stop), false},
		{"3 bytes", mk(canbus.FlagFD, 3, stop, 5), false},
		{"8 bytes", mk(0, 8, stop, 5), false},
		{"remote", mk(canbus.FlagRemote, 2, stop, 5), false},
		{"error", mk(canbus.FlagError, 2, stop, 5), false},
		{"extended", mk(canbus.FlagExtended, 2, stop, 5), false},
		{"node 0x80", mk(canbus.FlagFD, 2, stop, 0x80), false},
	}
	for _, tt := range tests {
		f := tt.f
		if got := srv.stopCommand(&f); got != tt.want {
			t.Errorf("%s: stop %v, want %v", tt.name, got, tt.want)
		}
		// The NMT slave of a CANopen FD node must agree.
		cmd, node, err := nmt.ParseCommandFD(&f)
		slave := err == nil && cmd == canopen.NMTStop && (node == 0 || node == 5)
		if slave != tt.want {
			t.Errorf("%s: NMT slave stops %v, want %v", tt.name, slave, tt.want)
		}
	}
}
