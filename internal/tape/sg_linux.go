//go:build linux

package tape

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// SCSI generic (include/scsi/sg.h).
const (
	sgIO          = 0x2285
	sgDxferNone   = -1
	sgDxferToDev  = -2
	sgDxferFromDv = -3
	sgInfoOKMask  = 0x1
	maxSense      = 64
)

// sgIOHdr is struct sg_io_hdr (64-bit layout; Go aligns the fields as C).
type sgIOHdr struct {
	interfaceID    int32
	dxferDirection int32
	cmdLen         uint8
	mxSbLen        uint8
	iovecCount     uint16
	dxferLen       uint32
	dxferp         *byte
	cmdp           *byte
	sbp            *byte
	timeout        uint32
	flags          uint32
	packID         int32
	usrPtr         uintptr
	status         uint8
	maskedStatus   uint8
	msgStatus      uint8
	sbLenWr        uint8
	hostStatus     uint16
	driverStatus   uint16
	resid          int32
	duration       uint32
	info           uint32
}

type sgChanger struct {
	fd   int
	path string
	ea   elementAssignment
}

// OpenChanger opens a SCSI medium changer by its SCSI generic device
// (/dev/sgN or a /dev/tape/by-id link to one) and reads its element
// address assignment.
func OpenChanger(path string) (Changer, error) {
	real, err := changerSG(path)
	if err != nil {
		return nil, err
	}
	fd, err := unix.Open(real, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", real, err)
	}
	c := &sgChanger{fd: fd, path: real}
	inq := make([]byte, 96)
	n, err := c.do(cdbInquiry(0, false, len(inq)), sgDxferFromDv, inq, 30*time.Second)
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("inquiry: %w", err)
	}
	if n < 1 || inq[0]&0x1f != 0x08 {
		_ = c.Close()
		return nil, ErrNotChanger
	}
	ms := make([]byte, 255)
	n, err = c.do(cdbModeSenseEAA(len(ms)), sgDxferFromDv, ms, 60*time.Second)
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("mode sense: %w", err)
	}
	if c.ea, err = parseModeSenseEAA(ms[:n]); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// do sends one command and returns how many bytes came back.
func (c *sgChanger) do(cdb []byte, dir int32, data []byte, timeout time.Duration) (int, error) {
	if len(cdb) == 0 || len(cdb) > 16 || len(data) > maxElementReply {
		return 0, errors.New("sg: bad command")
	}
	sense := make([]byte, maxSense)
	h := sgIOHdr{
		interfaceID:    'S',
		dxferDirection: dir,
		cmdLen:         uint8(len(cdb)), // #nosec G115 -- at most 16
		mxSbLen:        maxSense,
		dxferLen:       uint32(len(data)), // #nosec G115 -- at most maxElementReply
		cmdp:           &cdb[0],
		sbp:            &sense[0],
		timeout:        uint32(timeout / time.Millisecond), // #nosec G115 -- minutes at most
	}
	if len(data) > 0 {
		h.dxferp = &data[0]
	} else {
		h.dxferDirection = sgDxferNone
	}
	var pin runtime.Pinner
	pin.Pin(&cdb[0])
	pin.Pin(&sense[0])
	if len(data) > 0 {
		pin.Pin(&data[0])
	}
	_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(c.fd), sgIO, uintptr(unsafe.Pointer(&h))) // #nosec G103 -- SG_IO header; the buffers it points to are pinned
	pin.Unpin()
	if e != 0 {
		return 0, e
	}
	n := len(data) - int(h.resid)
	if n < 0 || n > len(data) {
		n = 0
	}
	if h.hostStatus != 0 {
		return 0, fmt.Errorf("sg: host status %#x", h.hostStatus)
	}
	if h.status != 0 || h.info&sgInfoOKMask != 0 {
		se := parseSense(sense[:min(int(h.sbLenWr), len(sense))])
		if se.key == 0x01 { // recovered error
			return n, nil
		}
		if h.status == 0 && se.key == 0 {
			return n, fmt.Errorf("sg: driver status %#x", h.driverStatus)
		}
		return n, se
	}
	return n, nil
}

func (c *sgChanger) readElements(t ElementType, start, count int, dvcid bool) ([]Element, error) {
	if count <= 0 {
		return nil, nil
	}
	alloc := min(16+count*256, maxElementReply)
	buf := make([]byte, alloc)
	n, err := c.do(cdbReadElementStatus(t, start, count, alloc, true, dvcid), sgDxferFromDv, buf, 5*time.Minute)
	if err != nil {
		return nil, err
	}
	return parseElementStatus(buf[:n])
}

func (c *sgChanger) Inventory() (*Inventory, error) {
	ea := c.ea
	var all []Element
	for _, g := range []struct {
		t            ElementType
		start, count int
	}{{ElemSlot, ea.slot, ea.slots}, {ElemPortal, ea.portal, ea.portals}, {ElemDrive, ea.drive, ea.drives}} {
		els, err := c.readElements(g.t, g.start, g.count, g.t == ElemDrive)
		var se senseError
		if err != nil && g.t == ElemDrive && errors.As(err, &se) && se.key == 0x05 {
			// No device identifiers on this library: without them.
			els, err = c.readElements(g.t, g.start, g.count, false)
		}
		if err != nil {
			return nil, fmt.Errorf("read element status: %w", err)
		}
		all = append(all, els...)
	}
	return inventoryFrom(ea, all), nil
}

func (c *sgChanger) Move(src, dst int) error {
	if src < 0 || src > 0xffff || dst < 0 || dst > 0xffff {
		return errors.New("changer: element address out of range")
	}
	_, err := c.do(cdbMoveMedium(c.ea.transport, src, dst), sgDxferNone, nil, 10*time.Minute)
	if err != nil {
		return fmt.Errorf("move medium %d to %d: %w", src, dst, err)
	}
	return nil
}

func (c *sgChanger) Close() error { return unix.Close(c.fd) }

// changerSG resolves a changer path to its SCSI generic device: /dev/sgN,
// a /dev/tape/by-id or by-path link, or the changer driver's /dev/schN
// (#124), whose SCSI generic device the kernel lists in sysfs. The agent
// talks to every changer through the SCSI generic device.
func changerSG(path string) (string, error) {
	real, err := charDevice(path, changerRef, changerDev)
	if err != nil {
		return "", fmt.Errorf("tape changer: %w (use the SCSI generic device, e.g. /dev/sg3, or /dev/sch0)", err)
	}
	if !schPath.MatchString(real) {
		return real, nil
	}
	ents, err := os.ReadDir(filepath.Join("/sys/class/scsi_changer", filepath.Base(real), "device", "scsi_generic"))
	if err != nil || len(ents) != 1 || !sgPath.MatchString("/dev/"+ents[0].Name()) {
		return "", fmt.Errorf("tape changer: no SCSI generic device for %s (load the sg module, or use the /dev/sgN of the changer)", real)
	}
	sg, err := charDevice("/dev/"+ents[0].Name(), nil, sgPath)
	if err != nil {
		return "", fmt.Errorf("tape changer: %w", err)
	}
	return sg, nil
}

// DeviceKey names the device behind a drive or changer path, so two
// names of one device (a /dev/tape/by-id link, /dev/sch0 and its /dev/sgN)
// are the same drive for the agent's lock.
func DeviceKey(path string) string {
	if sg, err := changerSG(path); err == nil {
		return sg
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}
