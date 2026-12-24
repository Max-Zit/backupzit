package tape

import (
	"errors"
	"fmt"
	"io"
	"sync"
)

// FakeTape is a tape cartridge for FakeDrive: blocks and filemarks in
// memory, with a capacity and an early warning zone so that tests can fill
// it.
type FakeTape struct {
	mu      sync.Mutex
	Barcode string
	// Capacity is how many bytes of blocks fit; EarlyWarning how many
	// bytes before that writes report ErrEarlyWarning (0: no zone).
	Capacity     int64
	EarlyWarning int64
	WriteProtect bool
	entries      []fakeEntry
}

type fakeEntry struct {
	data []byte // nil: a filemark
}

// NewFakeTape returns an empty tape of capacity bytes with an early warning
// zone of ew bytes.
func NewFakeTape(barcode string, capacity, ew int64) *FakeTape {
	return &FakeTape{Barcode: barcode, Capacity: capacity, EarlyWarning: ew}
}

func (t *FakeTape) usedUpTo(pos int) int64 {
	var n int64
	for _, e := range t.entries[:pos] {
		n += int64(len(e.data))
	}
	return n
}

// Used is how many bytes of blocks the tape holds.
func (t *FakeTape) Used() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.usedUpTo(len(t.entries))
}

// Blocks returns how many data blocks the tape holds.
func (t *FakeTape) Blocks() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, e := range t.entries {
		if e.data != nil {
			n++
		}
	}
	return n
}

// CorruptBlock flips a byte in the i-th data block (0-based, filemarks not
// counted), to test that a reader finds damage.
func (t *FakeTape) CorruptBlock(i int, at int) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k := range t.entries {
		if t.entries[k].data == nil {
			continue
		}
		if i == 0 {
			d := append([]byte(nil), t.entries[k].data...)
			d[at%len(d)] ^= 0xff
			t.entries[k].data = d
			return nil
		}
		i--
	}
	return errors.New("no such block")
}

// FakeDrive is a drive for tests: it works on the FakeTape loaded in it.
type FakeDrive struct {
	mu        sync.Mutex
	tape      *FakeTape
	pos       int
	blockSize int
	closed    bool
	// Ejected is set by Unload until a changer takes the tape out or
	// Insert loads another one.
	ejected bool
	// NoCompression: the drive has no compression; Compression is its
	// setting.
	NoCompression bool
	Compression   bool
}

// SetCompression implements Compressor.
func (d *FakeDrive) SetCompression(on bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.NoCompression {
		return errors.New("tape: the drive has no compression")
	}
	d.Compression = on
	return nil
}

// NewFakeDrive returns a drive with tape loaded (nil: empty).
func NewFakeDrive(t *FakeTape) *FakeDrive { return &FakeDrive{tape: t} }

// Insert loads a tape (the operator inserts a cartridge).
func (d *FakeDrive) Insert(t *FakeTape) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.tape, d.pos, d.ejected = t, 0, false
}

// Remove takes the tape out of the drive and returns it.
func (d *FakeDrive) Remove() *FakeTape {
	d.mu.Lock()
	defer d.mu.Unlock()
	t := d.tape
	d.tape, d.pos, d.ejected = nil, 0, false
	return t
}

// Tape returns the loaded tape (nil: none, or ejected).
func (d *FakeDrive) Tape() *FakeTape {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ejected {
		return nil
	}
	return d.tape
}

func (d *FakeDrive) ready() error {
	if d.closed {
		return errors.New("fake drive closed")
	}
	if d.tape == nil || d.ejected {
		return ErrNoTape
	}
	return nil
}

func (d *FakeDrive) Status() (Status, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return Status{}, errors.New("fake drive closed")
	}
	if d.tape == nil || d.ejected {
		return Status{File: -1, Block: -1}, nil
	}
	t := d.tape
	t.mu.Lock()
	defer t.mu.Unlock()
	st := Status{Online: true, BOT: d.pos == 0, EOD: d.pos == len(t.entries), WriteProtect: t.WriteProtect, BlockSize: d.blockSize, Density: 0x58}
	st.EOM = t.usedUpTo(d.pos) >= t.Capacity-t.EarlyWarning
	var file, block int64
	for _, e := range t.entries[:d.pos] {
		if e.data == nil {
			file++
			block = 0
		} else {
			block++
		}
	}
	st.File, st.Block = file, block
	return st, nil
}

func (d *FakeDrive) Rewind() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.ready(); err != nil {
		return err
	}
	d.pos = 0
	return nil
}

func (d *FakeDrive) Unload() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.ready(); err != nil {
		return err
	}
	d.pos, d.ejected = 0, true
	return nil
}

func (d *FakeDrive) SeekEOD() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.ready(); err != nil {
		return err
	}
	d.tape.mu.Lock()
	d.pos = len(d.tape.entries)
	d.tape.mu.Unlock()
	return nil
}

func (d *FakeDrive) SpaceFiles(n int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.ready(); err != nil {
		return err
	}
	t := d.tape
	t.mu.Lock()
	defer t.mu.Unlock()
	for ; n > 0; n-- {
		for {
			if d.pos >= len(t.entries) {
				return ErrBlank
			}
			mark := t.entries[d.pos].data == nil
			d.pos++
			if mark {
				break
			}
		}
	}
	for ; n < 0; n++ {
		// Backward over a filemark: positioned before it.
		for {
			if d.pos == 0 {
				return errors.New("fake drive: beginning of tape")
			}
			d.pos--
			if t.entries[d.pos].data == nil {
				break
			}
		}
	}
	return nil
}

func (d *FakeDrive) SpaceBlocks(n int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.ready(); err != nil {
		return err
	}
	t := d.tape
	t.mu.Lock()
	defer t.mu.Unlock()
	for ; n > 0; n-- {
		if d.pos >= len(t.entries) {
			return ErrBlank
		}
		if t.entries[d.pos].data == nil {
			d.pos++
			return ErrFilemark
		}
		d.pos++
	}
	for ; n < 0; n++ {
		if d.pos == 0 || t.entries[d.pos-1].data == nil {
			return ErrFilemark
		}
		d.pos--
	}
	return nil
}

func (d *FakeDrive) Tell() (int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.ready(); err != nil {
		return 0, err
	}
	return int64(d.pos), nil
}

func (d *FakeDrive) SeekBlock(n int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.ready(); err != nil {
		return err
	}
	d.tape.mu.Lock()
	defer d.tape.mu.Unlock()
	if n < 0 || n > int64(len(d.tape.entries)) {
		return ErrBlank
	}
	d.pos = int(n)
	return nil
}

// write appends e at the position; everything after it is gone (as on a
// real tape).
func (d *FakeDrive) write(e fakeEntry) error {
	if err := d.ready(); err != nil {
		return err
	}
	t := d.tape
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.WriteProtect {
		return ErrWriteProtected
	}
	used := t.usedUpTo(d.pos)
	if used+int64(len(e.data)) > t.Capacity {
		return ErrEndOfMedium
	}
	t.entries = append(t.entries[:d.pos:d.pos], e)
	d.pos++
	if e.data != nil && used+int64(len(e.data)) > t.Capacity-t.EarlyWarning {
		return ErrEarlyWarning
	}
	return nil
}

func (d *FakeDrive) WriteFilemarks(n int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for range n {
		if err := d.write(fakeEntry{}); err != nil {
			return err
		}
	}
	return nil
}

func (d *FakeDrive) ReadBlock(p []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.ready(); err != nil {
		return 0, err
	}
	t := d.tape
	t.mu.Lock()
	defer t.mu.Unlock()
	if d.pos >= len(t.entries) {
		return 0, ErrBlank
	}
	e := t.entries[d.pos]
	d.pos++
	if e.data == nil {
		return 0, io.EOF
	}
	if len(p) < len(e.data) {
		return 0, ErrBlockTooLarge
	}
	return copy(p, e.data), nil
}

func (d *FakeDrive) WriteBlock(p []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.blockSize > 0 && len(p)%d.blockSize != 0 {
		return fmt.Errorf("fake drive: write of %d bytes in fixed blocks of %d", len(p), d.blockSize)
	}
	return d.write(fakeEntry{data: append([]byte(nil), p...)})
}

func (d *FakeDrive) Erase() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.ready(); err != nil {
		return err
	}
	d.tape.mu.Lock()
	defer d.tape.mu.Unlock()
	if d.tape.WriteProtect {
		return ErrWriteProtected
	}
	d.tape.entries = d.tape.entries[:d.pos]
	return nil
}

func (d *FakeDrive) SetBlockSize(n int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.blockSize = n
	return nil
}

func (d *FakeDrive) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	return nil
}

// Reopen makes a closed fake drive usable again (an agent opens the device
// for every run; tests keep one FakeDrive).
func (d *FakeDrive) Reopen() *FakeDrive {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = false
	return d
}

// FakeChanger is a tape library for tests: slots, portals and drives.
type FakeChanger struct {
	mu      sync.Mutex
	Slots   []*FakeTape
	Portals []*FakeTape
	Drives  []*FakeDrive
	// source remembers the slot address a drive's tape came from.
	source map[int]int
	Moves  int
}

// Element addresses of FakeChanger.
const (
	fakeTransport = 1
	fakeSlotBase  = 1000
	fakeDriveBase = 500
	fakePortBase  = 10
)

// NewFakeChanger returns a library with the given slots (nil: empty slot)
// and drives.
func NewFakeChanger(slots []*FakeTape, drives ...*FakeDrive) *FakeChanger {
	return &FakeChanger{Slots: slots, Drives: drives, source: map[int]int{}}
}

func (c *FakeChanger) Inventory() (*Inventory, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	inv := &Inventory{Transport: fakeTransport}
	for i, t := range c.Slots {
		e := Element{Type: ElemSlot, Addr: fakeSlotBase + i, Source: -1}
		if t != nil {
			e.Full, e.Barcode = true, t.Barcode
		}
		inv.Slots = append(inv.Slots, e)
	}
	for i, t := range c.Portals {
		e := Element{Type: ElemPortal, Addr: fakePortBase + i, Source: -1}
		if t != nil {
			e.Full, e.Barcode = true, t.Barcode
		}
		inv.Portals = append(inv.Portals, e)
	}
	for i, d := range c.Drives {
		e := Element{Type: ElemDrive, Addr: fakeDriveBase + i, Source: -1}
		d.mu.Lock()
		if d.tape != nil {
			e.Full, e.Barcode = true, d.tape.Barcode
			if s, ok := c.source[i]; ok {
				e.Source = s
			}
		}
		d.mu.Unlock()
		inv.Drives = append(inv.Drives, e)
	}
	return inv, nil
}

func (c *FakeChanger) take(addr int) (*FakeTape, error) {
	switch {
	case addr >= fakeSlotBase && addr-fakeSlotBase < len(c.Slots):
		t := c.Slots[addr-fakeSlotBase]
		c.Slots[addr-fakeSlotBase] = nil
		return t, nil
	case addr >= fakeDriveBase && addr-fakeDriveBase < len(c.Drives):
		d := c.Drives[addr-fakeDriveBase]
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.tape != nil && !d.ejected {
			// As a real library: it refuses unless the drive ejected it.
			return nil, errors.New("fake changer: the drive has not ejected its tape")
		}
		t := d.tape
		d.tape, d.pos, d.ejected = nil, 0, false
		return t, nil
	case addr >= fakePortBase && addr-fakePortBase < len(c.Portals):
		t := c.Portals[addr-fakePortBase]
		c.Portals[addr-fakePortBase] = nil
		return t, nil
	}
	return nil, fmt.Errorf("fake changer: no element %d", addr)
}

func (c *FakeChanger) full(addr int) (bool, error) {
	switch {
	case addr >= fakeSlotBase && addr-fakeSlotBase < len(c.Slots):
		return c.Slots[addr-fakeSlotBase] != nil, nil
	case addr >= fakeDriveBase && addr-fakeDriveBase < len(c.Drives):
		d := c.Drives[addr-fakeDriveBase]
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.tape != nil, nil
	case addr >= fakePortBase && addr-fakePortBase < len(c.Portals):
		return c.Portals[addr-fakePortBase] != nil, nil
	}
	return false, fmt.Errorf("fake changer: no element %d", addr)
}

func (c *FakeChanger) Move(src, dst int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	sf, err := c.full(src)
	if err != nil {
		return err
	}
	df, err := c.full(dst)
	if err != nil {
		return err
	}
	if !sf || df {
		return fmt.Errorf("fake changer: cannot move %d to %d (source empty or destination full)", src, dst)
	}
	if src >= fakeDriveBase && src-fakeDriveBase < len(c.Drives) {
		d := c.Drives[src-fakeDriveBase]
		d.mu.Lock()
		ej := d.ejected
		d.mu.Unlock()
		if !ej {
			return errors.New("fake changer: the drive has not ejected its tape")
		}
	}
	t, err := c.take(src)
	if err != nil {
		return err
	}
	c.Moves++
	switch {
	case dst >= fakeSlotBase && dst-fakeSlotBase < len(c.Slots):
		c.Slots[dst-fakeSlotBase] = t
	case dst >= fakeDriveBase && dst-fakeDriveBase < len(c.Drives):
		i := dst - fakeDriveBase
		c.Drives[i].Insert(t)
		c.source[i] = src
	default:
		c.Portals[dst-fakePortBase] = t
	}
	return nil
}

func (c *FakeChanger) Close() error { return nil }
