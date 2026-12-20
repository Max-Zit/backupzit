package tape

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

// SCSI medium changer commands (SPC/SMC), built and parsed here; sent over
// SG_IO on Linux (sg_linux.go). Everything a device answers is checked
// against the length it really transferred and against fixed bounds.

const (
	scsiInquiry           = 0x12
	scsiModeSense6        = 0x1a
	scsiReadElementStatus = 0xb8
	scsiMoveMedium        = 0xa5

	// maxElements bounds the elements of one type a changer may report.
	maxElements = 10000
	// maxElementReply bounds one READ ELEMENT STATUS answer.
	maxElementReply = 1 << 20
)

// ErrNotChanger: the SCSI device is not a medium changer.
var ErrNotChanger = errors.New("the device is not a SCSI medium changer")

func cdbInquiry(page byte, evpd bool, alloc int) []byte {
	c := []byte{scsiInquiry, 0, page, byte(alloc >> 8), byte(alloc), 0} // #nosec G115 -- CDB byte fields (alloc is at most 255 here)
	if evpd {
		c[1] = 1
	}
	return c
}

func cdbModeSenseEAA(alloc int) []byte {
	// DBD set, page 0x1d (element address assignment).
	return []byte{scsiModeSense6, 0x08, 0x1d, 0, byte(alloc), 0} // #nosec G115 -- CDB byte field
}

func cdbReadElementStatus(t ElementType, start, count, alloc int, voltag, dvcid bool) []byte {
	c := make([]byte, 12)
	c[0] = scsiReadElementStatus
	c[1] = byte(t) & 0x0f // #nosec G115 -- CDB byte fields
	if voltag {
		c[1] |= 0x10
	}
	binary.BigEndian.PutUint16(c[2:], uint16(start)) // #nosec G115 -- element addresses are 16-bit
	binary.BigEndian.PutUint16(c[4:], uint16(count)) // #nosec G115 -- at most maxElements
	if dvcid {
		c[6] = 0x01
	}
	c[7], c[8], c[9] = byte(alloc>>16), byte(alloc>>8), byte(alloc) // #nosec G115 -- CDB byte fields (alloc at most maxElementReply)
	return c
}

func cdbMoveMedium(transport, src, dst int) []byte {
	c := make([]byte, 12)
	c[0] = scsiMoveMedium
	binary.BigEndian.PutUint16(c[2:], uint16(transport)) // #nosec G115 -- element addresses are 16-bit
	binary.BigEndian.PutUint16(c[4:], uint16(src))       // #nosec G115 -- element addresses are 16-bit
	binary.BigEndian.PutUint16(c[6:], uint16(dst))       // #nosec G115 -- element addresses are 16-bit
	return c
}

// elementAssignment is the changer's element address assignment page.
type elementAssignment struct {
	transport, transports int
	slot, slots           int
	portal, portals       int
	drive, drives         int
}

// parseModeSenseEAA parses a MODE SENSE(6) answer with page 0x1d.
func parseModeSenseEAA(b []byte) (elementAssignment, error) {
	var ea elementAssignment
	if len(b) < 4 {
		return ea, errors.New("changer: short mode sense answer")
	}
	off := 4 + int(b[3]) // header and block descriptors
	if off+18 > len(b) || b[off]&0x3f != 0x1d || b[off+1] < 0x12 {
		return ea, errors.New("changer: no element address assignment page")
	}
	p := b[off:]
	u := func(i int) int { return int(binary.BigEndian.Uint16(p[i:])) }
	ea = elementAssignment{transport: u(2), transports: u(4), slot: u(6), slots: u(8),
		portal: u(10), portals: u(12), drive: u(14), drives: u(16)}
	if ea.slots > maxElements || ea.drives > maxElements || ea.portals > maxElements || ea.transports > maxElements {
		return ea, errors.New("changer: implausible element counts")
	}
	return ea, nil
}

// parseElementStatus parses a READ ELEMENT STATUS answer (n bytes valid).
func parseElementStatus(b []byte) ([]Element, error) {
	if len(b) < 8 {
		return nil, errors.New("changer: short element status answer")
	}
	total := int(b[5])<<16 | int(b[6])<<8 | int(b[7])
	end := min(8+total, len(b))
	var out []Element
	off := 8
	for off+8 <= end {
		ph := b[off : off+8]
		t := ElementType(ph[0] & 0x0f)
		pvol, avol := ph[1]&0x80 != 0, ph[1]&0x40 != 0
		dlen := int(binary.BigEndian.Uint16(ph[2:4]))
		pbytes := int(ph[5])<<16 | int(ph[6])<<8 | int(ph[7])
		off += 8
		if dlen < 12 || dlen > 1024 {
			return nil, fmt.Errorf("changer: bad element descriptor length %d", dlen)
		}
		pend := min(off+pbytes, end)
		for ; off+dlen <= pend; off += dlen {
			if len(out) >= maxElements*4 {
				return nil, errors.New("changer: too many elements")
			}
			d := b[off : off+dlen]
			e := Element{Type: t, Addr: int(binary.BigEndian.Uint16(d[0:2])), Full: d[2]&0x01 != 0, Except: d[2]&0x04 != 0, Source: -1}
			if d[9]&0x80 != 0 {
				e.Source = int(binary.BigEndian.Uint16(d[10:12]))
			}
			p := 12
			if pvol {
				if p+36 <= dlen && e.Full {
					e.Barcode = printable(d[p : p+32])
					if !ValidBarcode(e.Barcode) {
						e.Barcode = ""
					}
				}
				p += 36
			}
			if avol {
				p += 36
			}
			// The device identifier (DVCID) of a drive: code set, type,
			// reserved, length, identifier.
			if t == ElemDrive && p+4 <= dlen {
				n := int(d[p+3])
				if n > 0 && p+4+n <= dlen {
					e.Ident = printable(d[p+4 : p+4+n])
				}
			}
			out = append(out, e)
		}
		off = max(off, pend)
	}
	return out, nil
}

// parseVPDSerial returns the serial number of a VPD page 0x80.
func parseVPDSerial(b []byte) (string, error) {
	if len(b) < 4 || b[1] != 0x80 {
		return "", errors.New("not a unit serial number page")
	}
	n := int(b[2])<<8 | int(b[3])
	if n > len(b)-4 {
		n = len(b) - 4
	}
	return printable(b[4 : 4+n]), nil
}

// printable keeps printable ASCII and trims spaces.
func printable(b []byte) string {
	var sb strings.Builder
	for _, c := range b {
		if c >= 0x20 && c <= 0x7e {
			sb.WriteByte(c)
		}
	}
	return strings.TrimSpace(sb.String())
}

// senseError describes a CHECK CONDITION from its sense data.
type senseError struct {
	key, asc, ascq byte
}

func (e senseError) Error() string {
	return fmt.Sprintf("SCSI error: sense key %#x, ASC %#x, ASCQ %#x%s", e.key, e.asc, e.ascq, senseHint(e))
}

func senseHint(e senseError) string {
	switch {
	case e.asc == 0x30:
		return " (incompatible medium: the drive cannot use this tape, e.g. a newer LTO generation)"
	case e.key == 0x05:
		return " (illegal request)"
	case e.key == 0x02:
		return " (not ready)"
	case e.key == 0x06:
		return " (unit attention, e.g. the library door was opened)"
	case e.asc == 0x3b && (e.ascq == 0x0d || e.ascq == 0x0e):
		return " (destination full or source empty)"
	}
	return ""
}

// parseSense reads fixed or descriptor format sense data.
func parseSense(s []byte) senseError {
	if len(s) < 1 {
		return senseError{}
	}
	switch s[0] & 0x7f {
	case 0x70, 0x71:
		var e senseError
		if len(s) > 2 {
			e.key = s[2] & 0x0f
		}
		if len(s) > 13 {
			e.asc, e.ascq = s[12], s[13]
		}
		return e
	case 0x72, 0x73:
		var e senseError
		if len(s) > 3 {
			e.key, e.asc, e.ascq = s[1]&0x0f, s[2], s[3]
		}
		return e
	}
	return senseError{}
}

// inventoryFrom sorts parsed elements into an inventory.
func inventoryFrom(ea elementAssignment, elems []Element) *Inventory {
	inv := &Inventory{Transport: ea.transport}
	for _, e := range elems {
		switch e.Type {
		case ElemSlot:
			inv.Slots = append(inv.Slots, e)
		case ElemDrive:
			inv.Drives = append(inv.Drives, e)
		case ElemPortal:
			inv.Portals = append(inv.Portals, e)
		}
	}
	return inv
}

// IncompatibleMedium tells whether err is a library refusing to load a
// tape the drive cannot use (ASC 0x30, e.g. an LTO-7 tape in an LTO-5
// drive): the tape stays in its slot and another one may be tried.
func IncompatibleMedium(err error) bool {
	var se senseError
	return errors.As(err, &se) && se.asc == 0x30
}
