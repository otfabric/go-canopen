// SPDX-License-Identifier: MIT

// Package od is the CANopen object dictionary (CiA 301 7.4): objects
// addressed by a 16-bit index and an 8-bit sub-index, with data types,
// access rights, PDO mappability, default values and limits.
//
// A [Dictionary] distinguishes two kinds of access. Remote accesses ([Dictionary.Read],
// [Dictionary.Write]) come from the bus (an SDO server, a received PDO):
// they obey the access rights and limits and call the hooks, and refuse
// with an [canopen.AbortCode] that an SDO server sends unchanged. Local
// accesses ([Dictionary.Get], [Dictionary.Set]) come from the application:
// they bypass access rights but still check the data type. Watchers see
// every successful change of either kind.
//
// A Dictionary is safe for concurrent use. Hooks and watchers run without
// the dictionary lock held, so they may access the dictionary.
package od

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/internal/callback"
	"github.com/otfabric/go-canopen/internal/odcode"
)

// ObjectType is the object code of an object (CiA 301 table 42).
type ObjectType uint8

// Object codes.
const (
	ObjectNull      ObjectType = 0x0
	ObjectDomain    ObjectType = 0x2
	ObjectDefType   ObjectType = 0x5
	ObjectDefStruct ObjectType = 0x6
	ObjectVar       ObjectType = 0x7
	ObjectArray     ObjectType = 0x8
	ObjectRecord    ObjectType = 0x9
)

// String returns the CiA 301 name.
func (t ObjectType) String() string {
	switch t {
	case ObjectNull:
		return "NULL"
	case ObjectDomain:
		return "DOMAIN"
	case ObjectDefType:
		return "DEFTYPE"
	case ObjectDefStruct:
		return "DEFSTRUCT"
	case ObjectVar:
		return "VAR"
	case ObjectArray:
		return "ARRAY"
	case ObjectRecord:
		return "RECORD"
	}
	return fmt.Sprintf("ObjectType(%d)", uint8(t))
}

// Access is the access right of a sub-object.
type Access uint8

// Access rights (CiA 306 AccessType).
const (
	AccessRO    Access = iota + 1 // read only; the value may change
	AccessWO                      // write only
	AccessRW                      // read and write
	AccessRWR                     // read and write, mapped in a TPDO (process input)
	AccessRWW                     // read and write, mapped in an RPDO (process output)
	AccessConst                   // read only, the value never changes
)

var accessNames = [...]string{"", "ro", "wo", "rw", "rwr", "rww", "const"}

// String returns the CiA 306 spelling.
func (a Access) String() string {
	if int(a) < len(accessNames) && a != 0 {
		return accessNames[a]
	}
	return fmt.Sprintf("Access(%d)", uint8(a))
}

// ParseAccess parses a CiA 306 AccessType, case-insensitively.
func ParseAccess(s string) (Access, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	for i, n := range accessNames {
		if n != "" && n == s {
			return Access(i), nil
		}
	}
	return 0, fmt.Errorf("od: unknown access type %q", s)
}

// Readable reports whether the bus may read the value.
func (a Access) Readable() bool { return a != AccessWO && a != 0 }

// Writable reports whether the bus may write the value.
func (a Access) Writable() bool {
	return a == AccessWO || a == AccessRW || a == AccessRWR || a == AccessRWW
}

// Variable is one sub-object: the unit an SDO transfers and a PDO maps.
// Its fields describe it; the current value is held by the [Dictionary]
// it belongs to. Do not change the fields of a Variable once it has been
// added to a dictionary.
type Variable struct {
	Index    uint16
	SubIndex uint8
	Name     string
	DataType canopen.DataType
	Access   Access
	// PDOMappable allows mapping into a PDO.
	PDOMappable bool
	// Default is the encoded default value. When NodeIDRelative is true
	// the node-ID is added to it (EDS "$NODEID+..." defaults); Add
	// refuses a default to which node-ID 127 cannot be added without
	// leaving the type.
	Default        []byte
	NodeIDRelative bool
	// Low and High are optional encoded inclusive limits for numeric
	// types; nil means no limit. A float with a limit refuses a NaN
	// ([canopen.AbortInvalidValue]); a float limit is not NaN itself
	// (Add refuses it).
	Low, High []byte
	// MaxSize bounds the length of a variable-length value (strings,
	// DOMAIN); 0 means unbounded.
	MaxSize int
}

// Key returns "IIII:SS", the index and sub-index in hexadecimal.
func (v *Variable) Key() string { return fmt.Sprintf("%04X:%02X", v.Index, v.SubIndex) }

// Object is one entry of the dictionary: a VAR (one sub-object, sub-index
// 0), an ARRAY or a RECORD (sub-index 0 holding the highest sub-index, and
// the sub-objects), or a DOMAIN.
type Object struct {
	Index uint16
	Name  string
	Type  ObjectType
	// Subs are the sub-objects in ascending sub-index order. Records may
	// have gaps.
	Subs []*Variable
}

// Sub returns the sub-object with the sub-index, or nil.
func (o *Object) Sub(sub uint8) *Variable {
	i := sort.Search(len(o.Subs), func(i int) bool { return o.Subs[i].SubIndex >= sub })
	if i < len(o.Subs) && o.Subs[i].SubIndex == sub {
		return o.Subs[i]
	}
	return nil
}

// ReadHook is called on a remote read of a sub-object with its stored
// value; it returns the value to deliver (e.g. a value computed on
// demand). Returning an error (preferably an [canopen.AbortCode]) refuses
// the read.
//
// stored is the hook's own copy of the stored value, or the value the
// previous hook returned. The slice the hook returns is passed on without
// a copy, to the next hook and then to the caller of [Dictionary.Read].
// The SDO and USDO servers keep it for the whole of a segmented or block
// upload: the hook must not modify it afterwards, nor return a buffer
// that other code modifies.
//
// Hooks run on the goroutine that accesses the dictionary: the
// application's own for its calls; for a remote access a service makes
// (the SDO or USDO server, an RPDO, an MPDO consumer, the caller of a
// TPDO's OnSync or Transmit, the NMT slave for the restore of a reset) a
// goroutine of their own, on which the access runs while the service
// waits for it. Services keep that wait off the goroutines that receive
// frames and supervise: an RPDO writes on a goroutine of its own, so its
// deadline monitoring goes on; the USDO server runs each access on its
// own goroutine, bounded by its session limit, so other transfers go on.
// The dictionary holds no lock while they run: they may call the
// dictionary, and the service. When the service is closed while a hook
// runs, the access is abandoned: the hook goes on on its goroutine, and
// the dictionary refuses the writes it makes from then on
// ([canopen.ErrClosed]). A PDO's access of
// its mapped objects is a reservation: a call that would access the same
// PDO's objects again while it is held (TPDO.Transmit of its own PDO from
// a read hook) fails at once with [canopen.ErrBusy] instead of waiting. A hook may close
// the service that runs it, or its node (see the Close of that service).
// A hook or watcher that panics or calls runtime.Goexit ends the
// application's own call as it would end any call; when a service made
// the access, the service logs it with its stack ("callback did not
// return normally"), treats the access as refused with
// [canopen.AbortGeneral], and goes on (a PDO: the object and the objects
// mapped after it).
type ReadHook func(v *Variable, stored []byte) ([]byte, error)

// WriteHook is called on a remote write of a sub-object before the value
// is stored, after the access, length and limit checks. Returning an
// error (preferably an [canopen.AbortCode]) refuses the write.
//
// data is the slice the caller passed to [Dictionary.Write] (for the SDO
// and USDO servers, the data received), and the value then stored is a
// copy of it. It is valid until the hook returns: the hook must not
// modify it, and must copy what it keeps. The goroutine it runs on, what
// it may call and what happens when it does not return normally are as
// for a [ReadHook].
type WriteHook func(v *Variable, data []byte) error

// Watcher is called after a value changed, by a remote or a local write.
// data is the watcher's own copy of the new value. Watchers run on a
// goroutine of the dictionary's own, never on the goroutine that wrote,
// in the order the sub-objects first changed: a sub-object that changes
// again before its watchers were called is delivered once, with its
// latest value (counted in [WatcherStats].Coalesced), so what waits is
// bounded by the dictionary's size. [Dictionary.SyncWatchers] waits for
// the changes made before it. A watcher may call the dictionary. One
// that panics or calls runtime.Goexit is counted
// ([WatcherStats].Failed); the watchers registered after it do not see
// that change, and the next changes are delivered.
type Watcher func(v *Variable, data []byte)

// hookKey addresses a sub-object (sub ≥ 0) or every sub-object of an
// index (sub = -1).
type hookKey struct {
	index uint16
	sub   int
}

// Dictionary is an object dictionary with the current values of its
// sub-objects.
type Dictionary struct {
	mu       sync.RWMutex
	objects  map[uint16]*Object
	values   map[*Variable][]byte
	nodeID   canopen.NodeID
	reads    map[hookKey][]hook[ReadHook]
	writes   map[hookKey][]hook[WriteHook]
	watchers map[int]Watcher
	libW     map[int]bool // the watchers callback.Library marked
	nextW    int

	notes notifier // the application's watchers, on a goroutine of their own
}

func init() {
	odcode.Set(func(d any, index uint16, sub uint8, write bool) bool {
		x, ok := d.(*Dictionary)
		return !ok || x.runsApp(index, sub, write)
	})
}

// runsApp reports whether a remote access of the sub-object (a write
// when write is set) calls the application's code: a hook, or for a
// write a watcher, that callback.Library did not mark when it was
// registered. The application's watchers run on the dictionary's own
// goroutine (see [Watcher]), not on the writer's.
func (d *Dictionary) runsApp(index uint16, sub uint8, write bool) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if write {
		return appHook(d.writes, index, sub)
	}
	return appHook(d.reads, index, sub)
}

// appHook reports whether a hook of the sub-object is the application's.
func appHook[H any](m map[hookKey][]hook[H], index uint16, sub uint8) bool {
	for _, k := range [2]hookKey{{index, int(sub)}, {index, -1}} {
		for _, x := range m[k] {
			if !x.lib {
				return true
			}
		}
	}
	return false
}

// New returns an empty dictionary for a node; node-ID-relative defaults
// use the node-ID (which may be 0 when not known yet, see SetNodeID).
func New(node canopen.NodeID) *Dictionary {
	return &Dictionary{
		objects:  map[uint16]*Object{},
		values:   map[*Variable][]byte{},
		nodeID:   node,
		reads:    map[hookKey][]hook[ReadHook]{},
		writes:   map[hookKey][]hook[WriteHook]{},
		watchers: map[int]Watcher{},
		libW:     map[int]bool{},
	}
}

// NodeID returns the node-ID the defaults are evaluated for.
func (d *Dictionary) NodeID() canopen.NodeID {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.nodeID
}

// SetNodeID changes the node-ID node-ID-relative defaults use. It does not
// change current values: call [Dictionary.Reset] afterwards, as a reset
// communication does.
func (d *Dictionary) SetNodeID(node canopen.NodeID) {
	d.mu.Lock()
	d.nodeID = node
	d.mu.Unlock()
}

// Add adds an object and sets its values to their defaults. It checks the
// object: sub-objects sorted and unique, a VAR with exactly sub-index 0,
// known data types, defaults and limits of the right size, no NaN limit
// of a float type.
func (d *Dictionary) Add(o *Object) error {
	if err := check(o); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, dup := d.objects[o.Index]; dup {
		return fmt.Errorf("od: object 0x%04X already exists", o.Index)
	}
	d.objects[o.Index] = o
	for _, v := range o.Subs {
		d.values[v] = d.defaultLocked(v)
	}
	return nil
}

func check(o *Object) error {
	if o == nil {
		return fmt.Errorf("od: nil object")
	}
	if len(o.Subs) == 0 {
		return fmt.Errorf("od: object 0x%04X has no sub-objects", o.Index)
	}
	if o.Type == ObjectVar || o.Type == ObjectDomain {
		if len(o.Subs) != 1 || o.Subs[0].SubIndex != 0 {
			return fmt.Errorf("od: %s 0x%04X must have exactly sub-index 0", o.Type, o.Index)
		}
	}
	for i, v := range o.Subs {
		if v == nil {
			return fmt.Errorf("od: object 0x%04X: nil sub-object", o.Index)
		}
		if v.Index != o.Index {
			return fmt.Errorf("od: object 0x%04X: sub-object %s has another index", o.Index, v.Key())
		}
		if i > 0 && o.Subs[i-1].SubIndex >= v.SubIndex {
			return fmt.Errorf("od: object 0x%04X: sub-indices not ascending at %d", o.Index, v.SubIndex)
		}
		if !v.DataType.Known() || v.DataType >= canopen.PDOCommParam {
			return fmt.Errorf("od: %s: unsupported data type %s", v.Key(), v.DataType)
		}
		if v.Access == 0 || v.Access > AccessConst {
			return fmt.Errorf("od: %s: no access type", v.Key())
		}
		n := v.DataType.Size()
		for what, b := range map[string][]byte{"default": v.Default, "low limit": v.Low, "high limit": v.High} {
			if b != nil && n != 0 && len(b) != n {
				return fmt.Errorf("od: %s: %s has %d bytes, %s needs %d", v.Key(), what, len(b), v.DataType, n)
			}
		}
		if v.DataType.IsFloat() {
			for what, b := range map[string][]byte{"low limit": v.Low, "high limit": v.High} {
				if b != nil && isNaN(v.DataType, b) {
					return fmt.Errorf("od: %s: %s is NaN", v.Key(), what)
				}
			}
		}
		if v.NodeIDRelative && !v.DataType.IsInteger() {
			return fmt.Errorf("od: %s: a node-ID-relative default needs an integer type", v.Key())
		}
		if v.NodeIDRelative && !relativeFits(v, canopen.MaxNodeID) {
			return fmt.Errorf("od: %s: node-ID-relative default plus node-ID %d exceeds %s", v.Key(), canopen.MaxNodeID, v.DataType)
		}
	}
	return nil
}

// defaultLocked returns a copy of v's default for the current node-ID.
func (d *Dictionary) defaultLocked(v *Variable) []byte {
	n := v.DataType.Size()
	b := make([]byte, max(n, len(v.Default)))
	copy(b, v.Default)
	if n == 0 {
		return b[:len(v.Default)]
	}
	if v.NodeIDRelative && relativeFits(v, d.nodeID) {
		x := canopen.DecodeUint(b) + uint64(d.nodeID)
		for i := range b {
			b[i] = byte(x >> (8 * i) & 0xFF)
		}
	}
	return b
}

// relativeFits reports whether v's node-ID-relative default plus node
// stays within v's integer type. Add refuses defaults that do not fit
// every valid node-ID, so only a node-ID above 127 (LSS "unconfigured")
// can fail here; defaultLocked then keeps the default unchanged instead
// of wrapping.
func relativeFits(v *Variable, node canopen.NodeID) bool {
	bits := v.DataType.Size() * 8
	if bits == 0 || bits > 64 {
		return false
	}
	n := uint64(node)
	if v.DataType.IsSigned() {
		maxS := int64(math.MaxInt64) >> (64 - bits)
		return canopen.DecodeInt(v.Default) <= maxS-int64(node)
	}
	maxU := ^uint64(0) >> (64 - bits)
	return canopen.DecodeUint(v.Default) <= maxU-n
}

// DefaultValue returns v's default value evaluated for the dictionary's
// node-ID.
func (d *Dictionary) DefaultValue(v *Variable) []byte {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.defaultLocked(v)
}

// Remove deletes an object; hooks registered for it stay.
func (d *Dictionary) Remove(index uint16) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if o, ok := d.objects[index]; ok {
		for _, v := range o.Subs {
			delete(d.values, v)
		}
		delete(d.objects, index)
	}
}

// Object returns the object with the index, or nil.
func (d *Dictionary) Object(index uint16) *Object {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.objects[index]
}

// Objects returns every object in ascending index order.
func (d *Dictionary) Objects() []*Object {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]*Object, 0, len(d.objects))
	for _, o := range d.objects {
		out = append(out, o)
	}
	slices.SortFunc(out, func(a, b *Object) int { return int(a.Index) - int(b.Index) })
	return out
}

// Variable returns a sub-object. The error is [canopen.AbortNoObject] or
// [canopen.AbortNoSubIndex].
func (d *Dictionary) Variable(index uint16, sub uint8) (*Variable, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.variableLocked(index, sub)
}

func (d *Dictionary) variableLocked(index uint16, sub uint8) (*Variable, error) {
	o := d.objects[index]
	if o == nil {
		return nil, canopen.AbortNoObject
	}
	v := o.Sub(sub)
	if v == nil {
		return nil, canopen.AbortNoSubIndex
	}
	return v, nil
}

// Read is a remote read: it checks the access right, calls the read hooks
// and returns the value: a copy of the stored value, or, when read hooks
// are registered, the slice the last hook returned ([ReadHook]).
func (d *Dictionary) Read(index uint16, sub uint8) ([]byte, error) {
	d.mu.RLock()
	v, err := d.variableLocked(index, sub)
	if err != nil {
		d.mu.RUnlock()
		return nil, err
	}
	if !v.Access.Readable() {
		d.mu.RUnlock()
		return nil, canopen.AbortWriteOnly
	}
	data := bytes.Clone(d.values[v])
	hooks := hooksFor(d.reads, index, sub)
	d.mu.RUnlock()
	for _, h := range hooks {
		if data, err = h(v, data); err != nil {
			return nil, err
		}
	}
	return data, nil
}

// Write is a remote write: it checks the access right, the length and the
// limits, calls the write hooks, stores the value and notifies the
// watchers.
func (d *Dictionary) Write(index uint16, sub uint8, data []byte) error {
	d.mu.RLock()
	v, err := d.variableLocked(index, sub)
	if err != nil {
		d.mu.RUnlock()
		return err
	}
	hooks := hooksFor(d.writes, index, sub)
	d.mu.RUnlock()
	if !v.Access.Writable() {
		return canopen.AbortReadOnly
	}
	if err := Validate(v, data); err != nil {
		return err
	}
	for _, h := range hooks {
		if err := h(v, data); err != nil {
			return err
		}
	}
	if !d.commit(v, data, true) {
		// A service abandoned this access (it was closed, its bound
		// passed, or the transfer it belongs to ended): the late write
		// is not applied.
		return canopen.ErrClosed
	}
	return nil
}

// Validate checks data against v's data type, size and limits, and
// returns the abort code a write of it gets.
func Validate(v *Variable, data []byte) error {
	t := v.DataType
	if n := t.Size(); n != 0 {
		switch {
		case len(data) > n:
			return canopen.AbortLengthHigh
		case len(data) < n:
			return canopen.AbortLengthLow
		}
	} else if v.MaxSize > 0 && len(data) > v.MaxSize {
		return canopen.AbortLengthHigh
	}
	if t == canopen.Boolean && data[0] > 1 {
		return canopen.AbortInvalidValue
	}
	// A NaN is in no range: a limited float refuses it as an invalid
	// value (CiA 301 abort 0609 0030h), since it is neither too high
	// (0609 0031h) nor too low (0609 0032h).
	if t.IsFloat() && (v.Low != nil || v.High != nil) && isNaN(t, data) {
		return canopen.AbortInvalidValue
	}
	if v.Low != nil && compare(t, data, v.Low) < 0 {
		return canopen.AbortValueLow
	}
	if v.High != nil && compare(t, data, v.High) > 0 {
		return canopen.AbortValueHigh
	}
	return nil
}

// isNaN reports whether data, an encoded float of type t, is a NaN (any
// encoding: quiet, signalling, either sign).
func isNaN(t canopen.DataType, data []byte) bool {
	x, _ := canopen.Decode(t, data)
	switch f := x.(type) {
	case float32:
		return math.IsNaN(float64(f))
	case float64:
		return math.IsNaN(f)
	}
	return false
}

// compare orders two encoded numeric values of type t.
func compare(t canopen.DataType, a, b []byte) int {
	switch {
	case t.IsFloat():
		x, _ := canopen.Decode(t, a)
		y, _ := canopen.Decode(t, b)
		var fx, fy float64
		switch xv := x.(type) {
		case float32:
			fx, fy = float64(xv), float64(y.(float32))
		case float64:
			fx, fy = xv, y.(float64)
		}
		switch {
		case fx < fy:
			return -1
		case fx > fy:
			return 1
		}
		return 0
	case t.IsSigned():
		x, y := canopen.DecodeInt(a), canopen.DecodeInt(b)
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		}
		return 0
	case t.IsInteger():
		x, y := canopen.DecodeUint(a), canopen.DecodeUint(b)
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		}
		return 0
	}
	return 0
}

// Get is a local read: the current value without access check or hooks.
func (d *Dictionary) Get(index uint16, sub uint8) ([]byte, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	v, err := d.variableLocked(index, sub)
	if err != nil {
		return nil, err
	}
	return bytes.Clone(d.values[v]), nil
}

// Set is a local write: it checks the data type length (not the access
// right, limits or hooks), stores the value and notifies the watchers.
func (d *Dictionary) Set(index uint16, sub uint8, data []byte) error {
	v, err := d.Variable(index, sub)
	if err != nil {
		return err
	}
	if n := v.DataType.Size(); n != 0 && len(data) != n {
		return fmt.Errorf("%w: %s %s needs %d bytes, got %d", canopen.ErrDataType, v.Key(), v.DataType, n, len(data))
	}
	d.store(v, data)
	return nil
}

func (d *Dictionary) store(v *Variable, data []byte) { d.commit(v, data, false) }

// commit stores the value and notifies the watchers. A remote write of an
// abandoned call is refused (false): the check and the change are one step
// for whoever abandons the call.
func (d *Dictionary) commit(v *Variable, data []byte, remote bool) bool {
	data = bytes.Clone(data)
	if data == nil {
		data = []byte{}
	}
	d.mu.Lock()
	if remote {
		if !callback.BeginCommit() {
			d.mu.Unlock()
			return false
		}
		d.values[v] = data
		callback.EndCommit()
	} else {
		d.values[v] = data
	}
	ws := make([]Watcher, 0, len(d.watchers))
	app := false
	keys := make([]int, 0, len(d.watchers))
	for k := range d.watchers {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if d.libW[k] {
			ws = append(ws, d.watchers[k])
		} else {
			app = true
		}
	}
	if app {
		d.notes.changed(d, v, data)
	}
	d.mu.Unlock()
	for _, w := range ws {
		w(v, bytes.Clone(data))
	}
	return true
}

// GetValue returns the current value decoded ([canopen.Decode]).
func (d *Dictionary) GetValue(index uint16, sub uint8) (any, error) {
	v, err := d.Variable(index, sub)
	if err != nil {
		return nil, err
	}
	b, _ := d.Get(index, sub)
	return canopen.Decode(v.DataType, b)
}

// SetValue encodes a Go value with the sub-object's data type
// ([canopen.Encode]) and stores it locally.
func (d *Dictionary) SetValue(index uint16, sub uint8, x any) error {
	v, err := d.Variable(index, sub)
	if err != nil {
		return err
	}
	b, err := canopen.Encode(v.DataType, x)
	if err != nil {
		return fmt.Errorf("%s: %w", v.Key(), err)
	}
	return d.Set(index, sub, b)
}

// GetUint returns an unsigned (or BOOLEAN) value as uint64.
func (d *Dictionary) GetUint(index uint16, sub uint8) (uint64, error) {
	b, err := d.Get(index, sub)
	if err != nil {
		return 0, err
	}
	return canopen.DecodeUint(b), nil
}

// SetUint stores an unsigned value, range-checked against the data type.
func (d *Dictionary) SetUint(index uint16, sub uint8, x uint64) error {
	return d.SetValue(index, sub, x)
}

// Reset restores the defaults of every object with an index in [from,
// to], as an NMT reset does (communication: 0x1000..0x1FFF; application:
// 0x2000..0x9FFF). Watchers are notified of values that changed.
func (d *Dictionary) Reset(from, to uint16) {
	for _, o := range d.Objects() {
		if o.Index < from || o.Index > to {
			continue
		}
		for _, v := range o.Subs {
			def := d.DefaultValue(v)
			cur, _ := d.Get(v.Index, v.SubIndex)
			if !bytes.Equal(cur, def) {
				d.store(v, def)
			}
		}
	}
}

// OnRead registers a read hook for a sub-object, or for every sub-object
// of the index when sub is -1. Hooks run in registration order; the more
// specific (sub ≥ 0) hooks run first. The returned function removes the
// hook.
func (d *Dictionary) OnRead(index uint16, sub int, h ReadHook) (remove func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	k := hookKey{index, sub}
	id := d.nextW
	d.nextW++
	d.reads[k] = append(d.reads[k], hook[ReadHook]{id, h, callback.IsLibrary(h)})
	return func() { d.mu.Lock(); removeHook(d.reads, k, id); d.mu.Unlock() }
}

// OnWrite registers a write hook for a sub-object, or for every
// sub-object of the index when sub is -1. The returned function removes
// the hook.
func (d *Dictionary) OnWrite(index uint16, sub int, h WriteHook) (remove func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	k := hookKey{index, sub}
	id := d.nextW
	d.nextW++
	d.writes[k] = append(d.writes[k], hook[WriteHook]{id, h, callback.IsLibrary(h)})
	return func() { d.mu.Lock(); removeHook(d.writes, k, id); d.mu.Unlock() }
}

// HookCount returns the number of read hooks, write hooks and watchers
// registered on the dictionary. It is a diagnostic: services remove what
// they register when they are closed, so the count of a dictionary that
// nodes are repeatedly created on and closed stays stable.
func (d *Dictionary) HookCount() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	n := len(d.watchers)
	for _, hs := range d.reads {
		n += len(hs)
	}
	for _, hs := range d.writes {
		n += len(hs)
	}
	return n
}

type hook[H any] struct {
	id  int
	h   H
	lib bool // marked by callback.Library: the library's own
}

// removeHook removes the hook with the id under k, deleting k when no
// hook is left.
func removeHook[H any](m map[hookKey][]hook[H], k hookKey, id int) {
	out := m[k][:0:0]
	for _, x := range m[k] {
		if x.id != id {
			out = append(out, x)
		}
	}
	if len(out) == 0 {
		delete(m, k)
		return
	}
	m[k] = out
}

// hooksFor returns the hooks of a sub-object, the specific ones first.
func hooksFor[H any](m map[hookKey][]hook[H], index uint16, sub uint8) []H {
	var out []H
	for _, x := range m[hookKey{index, int(sub)}] {
		out = append(out, x.h)
	}
	for _, x := range m[hookKey{index, -1}] {
		out = append(out, x.h)
	}
	return out
}

// Watch registers a watcher for every value change; the returned function
// removes it.
func (d *Dictionary) Watch(w Watcher) (cancel func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	id := d.nextW
	d.nextW++
	d.watchers[id] = w
	if callback.IsLibrary(w) {
		d.libW[id] = true
	}
	return func() {
		d.mu.Lock()
		delete(d.watchers, id)
		delete(d.libW, id)
		d.mu.Unlock()
	}
}

// appWatchers returns the application's watchers, in registration order.
func (d *Dictionary) appWatchers() []Watcher {
	d.mu.RLock()
	defer d.mu.RUnlock()
	keys := make([]int, 0, len(d.watchers))
	for k := range d.watchers {
		if !d.libW[k] {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	ws := make([]Watcher, len(keys))
	for i, k := range keys {
		ws[i] = d.watchers[k]
	}
	return ws
}
