// Package tape writes BackupZit repository objects to plain tape (LTO) in
// its own format and reads them back.
//
// A tape holds a label as tape file 0 and then sessions, one tape file each
// (ended by a filemark). A session is a session header record, the records
// of the objects written (the repository's own files byte for byte, already
// encrypted by the repository) and a trailer record with the session's
// catalog. Every record starts on a block boundary; every block written is
// exactly the block size of the tape (the last block of a record is padded
// with zeros). A record that does not fit on a tape continues on the next
// tape of the set (spanning): see Writer.
//
// Everything read from a tape or a device is treated as untrusted: sizes,
// counts and names are checked and bounded before they are used.
//
// Real devices (st and SCSI generic) are supported on Linux only
// (OpenDrive, OpenChanger); FakeDrive and FakeChanger model them in memory
// for tests on every OS.
package tape

import (
	"errors"
	"strings"
)

// Errors of the device layer.
var (
	// ErrEarlyWarning: the block was written, but the tape reached its
	// early warning zone; the writer closes the tape and goes on with the
	// next one.
	ErrEarlyWarning = errors.New("tape: early warning, the end of the tape is near")
	// ErrEndOfMedium: the block was NOT written, the tape is full.
	ErrEndOfMedium = errors.New("tape: end of the tape reached")
	// ErrBlank: nothing is recorded at this position (a blank tape, or the
	// end of the recorded data).
	ErrBlank = errors.New("tape: blank tape or end of the recorded data")
	// ErrBlockTooLarge: the block on the tape is larger than the buffer.
	ErrBlockTooLarge = errors.New("tape: block on the tape is larger than the read buffer")
	// ErrBufferTooLarge: the driver could not use a read buffer this large;
	// read again with a smaller one.
	ErrBufferTooLarge = errors.New("tape: read buffer too large for the driver")
	// ErrUnreadable: the drive cannot read the tape (damaged, or encrypted
	// by another program); never taken for a blank tape.
	ErrUnreadable = errors.New("tape: the tape cannot be read")
	// ErrFilemark: a filemark was met while spacing over blocks.
	ErrFilemark = errors.New("tape: filemark met while spacing over blocks")
	// ErrNoTape: no tape is loaded in the drive.
	ErrNoTape = errors.New("tape: no tape in the drive")
	// ErrWriteProtected: the tape is write-protected.
	ErrWriteProtected = errors.New("tape: the tape is write-protected")
	// ErrNeedsLinux: tape devices are supported by the Linux agent only.
	ErrNeedsLinux = errors.New("tape needs a Linux agent: tape drives and changers are supported on Linux only")
)

// Status is what a drive reports about itself and its tape.
type Status struct {
	Online       bool // a tape is loaded and ready
	BOT          bool // at the beginning of the tape
	EOM          bool // in the early warning zone or at the physical end
	EOD          bool // at the end of the recorded data
	WriteProtect bool
	DoorOpen     bool
	// BlockSize is the drive's block size, 0 for variable blocks.
	BlockSize int
	// Density is the density code of the tape (the LTO generation shows
	// in it: 0x58 LTO-5, 0x5a LTO-6, 0x5c LTO-7, ...), 0 if unknown.
	Density int
	// File and Block are the position as the driver knows it (file number
	// and block in that file); -1 when unknown.
	File  int64
	Block int64
}

// Drive is a tape drive opened on its non-rewinding device.
//
// ReadBlock reads one block into p and returns its length; at a filemark
// it returns 0 and io.EOF and the position is after the filemark; at the
// end of the recorded data it returns ErrBlank. WriteBlock writes p as one
// block; ErrEarlyWarning means it was written, ErrEndOfMedium that it was
// not.
type Drive interface {
	Status() (Status, error)
	Rewind() error
	// Unload rewinds and ejects the tape.
	Unload() error
	// SeekEOD goes to the end of the recorded data (to append).
	SeekEOD() error
	// SpaceFiles skips n filemarks forward (n > 0) or backward (n < 0).
	SpaceFiles(n int) error
	// SpaceBlocks skips n blocks forward (n > 0) or backward (n < 0).
	SpaceBlocks(n int) error
	// Tell returns the logical block address, SeekBlock goes to one.
	Tell() (int64, error)
	SeekBlock(n int64) error
	WriteFilemarks(n int) error
	ReadBlock(p []byte) (int, error)
	WriteBlock(p []byte) error
	// Erase quickly erases the tape from the current position (a short
	// erase: writes the end of data).
	Erase() error
	// SetBlockSize sets fixed blocks of n bytes, 0 for variable blocks.
	SetBlockSize(n int) error
	Close() error
}

// Loader is a drive that can load a tape sitting in it (ejected, or just
// inserted) without a changer: many stand-alone drives can.
type Loader interface {
	Load() error
}

// Compressor is a drive with its own data compression (every LTO drive).
// The setting stays in the drive until it is changed or the drive restarts.
type Compressor interface {
	SetCompression(on bool) error
}

// ElementType is the SCSI element type code of a changer element.
type ElementType int

// Element types (SCSI SMC).
const (
	ElemTransport ElementType = 1 // the robot arm
	ElemSlot      ElementType = 2 // storage slot
	ElemPortal    ElementType = 3 // import/export (mail) slot
	ElemDrive     ElementType = 4 // data transfer element
)

// Element is one place in a tape library.
type Element struct {
	Type ElementType
	Addr int
	Full bool
	// Barcode is the primary volume tag of the tape in it (if the library
	// has a barcode reader and the tape a label).
	Barcode string
	// Source is the element the tape came from (-1: not known).
	Source int
	Except bool // the library reports a problem with the element
	// Ident is the device identifier a drive element reports (its serial
	// number, often with vendor and product), when the library tells it.
	Ident string
}

// Serialer is implemented by drives that can tell their serial number.
// Reopener is implemented by drives that must be opened again to see a tape
// that was loaded after the device was opened (the Linux st driver).
type Reopener interface {
	Reopen() error
}

type Serialer interface {
	SerialNumber() (string, error)
}

// DriveIndexBySerial returns the position among inv.Drives of the drive
// whose device identifier holds serial, or -1.
func DriveIndexBySerial(inv *Inventory, serial string) int {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return -1
	}
	for i, d := range inv.Drives {
		if d.Ident != "" && strings.Contains(d.Ident, serial) {
			return i
		}
	}
	return -1
}

// Inventory is the content of a tape library.
type Inventory struct {
	Transport int // address of the first robot arm
	Slots     []Element
	Drives    []Element
	Portals   []Element
}

// Changer is a SCSI medium changer (tape library robot).
type Changer interface {
	Inventory() (*Inventory, error)
	// Move moves a tape from element src to element dst (addresses).
	Move(src, dst int) error
	Close() error
}
