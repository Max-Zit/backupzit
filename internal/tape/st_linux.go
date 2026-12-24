//go:build linux

package tape

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Linux st driver ioctls (include/uapi/linux/mtio.h).
const (
	mtiocTOP = 0x40086d01 // _IOW('m', 1, struct mtop)
	mtiocGET = 0x80306d02 // _IOR('m', 2, struct mtget)
	mtiocPOS = 0x80086d03 // _IOR('m', 3, struct mtpos)

	mtFSF     = 1
	mtBSF     = 2
	mtFSR     = 3
	mtBSR     = 4
	mtWEOF    = 5
	mtREW     = 6
	mtOFFL    = 7
	mtEOM     = 12
	mtERASE   = 13
	mtSETBLK  = 20
	mtSEEK    = 22
	mtLOAD    = 30
	mtCOMPR   = 32 // MTCOMPRESSION
	gmtEOF    = 0x80000000
	gmtBOT    = 0x40000000
	gmtEOT    = 0x20000000
	gmtEOD    = 0x08000000
	gmtWRPROT = 0x04000000
	gmtONLINE = 0x01000000
	gmtDROPEN = 0x00040000
)

type mtop struct {
	op    int16
	_     int16
	count int32
}

type mtget struct {
	typ    int64
	resid  int64
	dsreg  int64
	gstat  int64
	erreg  int64
	fileno int32
	blkno  int32
}

type mtpos struct {
	blkno int64
}

var (
	nstPath    = regexp.MustCompile(`^/dev/nst[0-9]{1,4}$`)
	nstLink    = regexp.MustCompile(`^/dev/tape/by-(id|path)/[A-Za-z0-9._:+-]{1,200}-nst$`)
	sgPath     = regexp.MustCompile(`^/dev/sg[0-9]{1,4}$`)
	schPath    = regexp.MustCompile(`^/dev/sch[0-9]{1,4}$`)
	changerDev = regexp.MustCompile(`^/dev/(sg|sch)[0-9]{1,4}$`)
	changerRef = regexp.MustCompile(`^/dev/tape/by-(id|path)/[A-Za-z0-9._:+-]{1,200}$`)
)

// charDevice resolves path and checks that it is a character device whose
// resolved name matches want: the agent opens only tape and SCSI generic
// devices, never a file a console user names.
func charDevice(path string, links, want *regexp.Regexp) (string, error) {
	if !want.MatchString(path) && (links == nil || !links.MatchString(path)) {
		return "", fmt.Errorf("%q is not a supported device path", path)
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	if !want.MatchString(real) {
		return "", fmt.Errorf("%q resolves to %q, not a supported device", path, real)
	}
	fi, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if fi.Mode()&os.ModeCharDevice == 0 {
		return "", fmt.Errorf("%s is not a character device", real)
	}
	return real, nil
}

type stDrive struct {
	fd   int
	path string
}

// OpenDrive opens a tape drive by its non-rewinding device (/dev/nstN or a
// /dev/tape/by-id/...-nst link).
func OpenDrive(path string) (Drive, error) {
	real, err := charDevice(path, nstLink, nstPath)
	if err != nil {
		return nil, fmt.Errorf("tape drive: %w (use the non-rewinding device, e.g. /dev/nst0)", err)
	}
	fd, err := unix.Open(real, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.EROFS) || errors.Is(err, unix.EACCES) {
		fd, err = unix.Open(real, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	}
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", real, err)
	}
	// O_NONBLOCK lets the open succeed without a tape; I/O blocks again.
	if err := unix.SetNonblock(fd, false); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return &stDrive{fd: fd, path: real}, nil
}

func (d *stDrive) ioctl(req uintptr, arg unsafe.Pointer) error {
	_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(d.fd), req, uintptr(arg))
	if e != 0 {
		return e
	}
	return nil
}

func (d *stDrive) get() (mtget, error) {
	var g mtget
	err := d.ioctl(mtiocGET, unsafe.Pointer(&g)) // #nosec G103 -- ioctl argument: a local struct of the kernel layout
	return g, err
}

// op runs one MTIOCTOP operation; an EIO is turned into ErrBlank,
// ErrFilemark or ErrEndOfMedium when the status says why.
func (d *stDrive) op(op int16, count int) error {
	if count < -maxSpace || count > maxSpace {
		return errors.New("tape: count out of range")
	}
	m := mtop{op: op, count: int32(count)}       // #nosec G115 -- bounded above
	err := d.ioctl(mtiocTOP, unsafe.Pointer(&m)) // #nosec G103 -- ioctl argument: a local struct of the kernel layout
	if err == nil {
		return nil
	}
	if errors.Is(err, unix.EIO) || errors.Is(err, unix.ENOSPC) {
		if g, gerr := d.get(); gerr == nil {
			switch {
			case g.gstat&gmtEOD != 0:
				return ErrBlank
			case g.gstat&gmtEOF != 0 && (op == mtFSR || op == mtBSR):
				return ErrFilemark
			case g.gstat&gmtEOT != 0 && (op == mtWEOF || op == mtFSF || op == mtFSR):
				if op == mtWEOF {
					return ErrEndOfMedium
				}
				return ErrBlank
			}
		}
	}
	if errors.Is(err, unix.ENOMEDIUM) {
		return ErrNoTape
	}
	if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EROFS) {
		return ErrWriteProtected
	}
	return err
}

func (d *stDrive) Status() (Status, error) {
	g, err := d.get()
	if err != nil {
		return Status{File: -1, Block: -1}, err
	}
	gs := uint64(g.gstat) // #nosec G115 -- a bit field
	ds := uint64(g.dsreg) // #nosec G115 -- a bit field
	return Status{
		Online:       gs&gmtONLINE != 0,
		BOT:          gs&gmtBOT != 0,
		EOM:          gs&gmtEOT != 0,
		EOD:          gs&gmtEOD != 0,
		WriteProtect: gs&gmtWRPROT != 0,
		DoorOpen:     gs&gmtDROPEN != 0,
		BlockSize:    int(ds & 0xffffff),
		Density:      int(ds >> 24 & 0xff),
		File:         int64(g.fileno),
		Block:        int64(g.blkno),
	}, nil
}

func (d *stDrive) Rewind() error { return d.op(mtREW, 1) }
func (d *stDrive) Unload() error { return d.op(mtOFFL, 1) }

// Load loads a tape that sits in the drive (ejected, or just inserted) on
// drives that can do that themselves, without a changer.
func (d *stDrive) Load() error    { return d.op(mtLOAD, 1) }
func (d *stDrive) SeekEOD() error { return d.op(mtEOM, 1) }
func (d *stDrive) Erase() error   { return d.op(mtERASE, 0) } // 0: short erase

// SetCompression turns the drive's data compression on or off; EINVAL: the
// drive has none.
func (d *stDrive) SetCompression(on bool) error {
	n := 0
	if on {
		n = 1
	}
	return d.op(mtCOMPR, n)
}

func (d *stDrive) SpaceFiles(n int) error {
	switch {
	case n > 0:
		return d.op(mtFSF, n)
	case n < 0:
		return d.op(mtBSF, -n)
	}
	return nil
}

func (d *stDrive) SpaceBlocks(n int) error {
	switch {
	case n > 0:
		return d.op(mtFSR, n)
	case n < 0:
		return d.op(mtBSR, -n)
	}
	return nil
}

func (d *stDrive) Tell() (int64, error) {
	var p mtpos
	if err := d.ioctl(mtiocPOS, unsafe.Pointer(&p)); err != nil { // #nosec G103 -- ioctl argument: a local struct of the kernel layout
		return 0, err
	}
	return p.blkno, nil
}

func (d *stDrive) SeekBlock(n int64) error {
	if n < 0 || n > maxSpace {
		return errors.New("tape: block address out of range")
	}
	return d.op(mtSEEK, int(n))
}

func (d *stDrive) WriteFilemarks(n int) error {
	if n <= 0 {
		return nil
	}
	return d.op(mtWEOF, n)
}

func (d *stDrive) SetBlockSize(n int) error {
	if n < 0 || n > MaxBlockSize {
		return errors.New("tape: block size out of range")
	}
	return d.op(mtSETBLK, n)
}

// ReadBlock reads one block. The st driver returns 0 bytes at a filemark
// and at the end of the data; the status tells them apart.
func (d *stDrive) ReadBlock(p []byte) (int, error) {
	n, err := unix.Read(d.fd, p)
	switch {
	case err == nil && n > 0:
		return n, nil
	case err == nil:
		if g, gerr := d.get(); gerr == nil && g.gstat&gmtEOD != 0 {
			return 0, ErrBlank
		}
		return 0, io.EOF
	case errors.Is(err, unix.ENOMEM):
		return 0, ErrBlockTooLarge
	case errors.Is(err, unix.EBUSY) || errors.Is(err, unix.EINVAL):
		// The driver could not map a buffer this large.
		return 0, ErrBufferTooLarge
	case errors.Is(err, unix.ENOMEDIUM):
		return 0, ErrNoTape
	case errors.Is(err, unix.EIO):
		if g, gerr := d.get(); gerr == nil {
			switch {
			case g.gstat&gmtEOD != 0:
				return 0, ErrBlank
			case g.fileno == 0 && g.blkno <= 0:
				// An error on the first block: st does not tell a blank tape
				// (BLANK CHECK) from one it cannot read; ask the drive.
				blank, berr := d.blankByDrive()
				_ = d.op(mtREW, 1)
				if berr == nil && blank {
					return 0, ErrBlank
				}
				return 0, fmt.Errorf("%w: %v", ErrUnreadable, err)
			}
		}
	}
	return 0, err
}

// WriteBlock writes one block. Past the early warning the st driver fails
// one write with ENOSPC (nothing written) and lets the next one through:
// the write is tried once more, and if it passes the tape is reported in
// its early warning zone.
func (d *stDrive) WriteBlock(p []byte) error {
	n, err := unix.Write(d.fd, p)
	if err == nil && n == len(p) {
		return nil
	}
	if errors.Is(err, unix.ENOSPC) {
		n, err = unix.Write(d.fd, p)
		if err == nil && n == len(p) {
			return ErrEarlyWarning
		}
		if err == nil || errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EIO) {
			return ErrEndOfMedium
		}
	}
	switch {
	case err == nil:
		return fmt.Errorf("tape: short write of %d of %d bytes", n, len(p))
	case errors.Is(err, unix.EACCES), errors.Is(err, unix.EROFS):
		return ErrWriteProtected
	case errors.Is(err, unix.ENOMEDIUM):
		return ErrNoTape
	}
	return err
}

func (d *stDrive) Close() error {
	if d.fd < 0 {
		return nil
	}
	err := unix.Close(d.fd)
	d.fd = -1
	return err
}

// SerialNumber reads the drive's unit serial number (VPD page 0x80) as the
// kernel exposes it in sysfs.
func (d *stDrive) SerialNumber() (string, error) {
	base := filepath.Base(d.path)
	b, err := os.ReadFile(filepath.Join("/sys/class/scsi_tape", base, "device", "vpd_pg80")) // #nosec G304 -- base is /dev/nstN, checked when opened
	if err != nil {
		return "", err
	}
	return parseVPDSerial(b)
}

// Reopen closes and opens the device again. The st driver checks for a
// new tape only when the device is opened, so after a changer loaded a
// tape an older file descriptor keeps reporting an empty drive.
func (d *stDrive) Reopen() error {
	// st allows one open at a time: close first, then open again.
	if d.fd >= 0 {
		_ = unix.Close(d.fd)
		d.fd = -1
	}
	fd, err := unix.Open(d.path, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.EROFS) || errors.Is(err, unix.EACCES) {
		fd, err = unix.Open(d.path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	}
	if err != nil {
		return fmt.Errorf("open %s: %w", d.path, err)
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		_ = unix.Close(fd)
		return err
	}
	d.fd = fd
	return nil
}

// blankByDrive asks the drive itself whether the tape is blank: a READ of
// one byte (SILI) through the drive's SCSI generic device at the start of
// the tape. Only the sense key BLANK CHECK means blank; a tape the drive
// cannot read (damaged, encrypted by another program) is not. The st
// driver reports both as EIO without telling them apart. The caller
// rewinds afterwards (st's position is unknown after this read).
func (d *stDrive) blankByDrive() (bool, error) {
	base := filepath.Base(d.path)
	ents, err := os.ReadDir(filepath.Join("/sys/class/scsi_tape", base, "device", "scsi_generic"))
	if err != nil || len(ents) != 1 || !sgPath.MatchString("/dev/"+ents[0].Name()) {
		return false, fmt.Errorf("no SCSI generic device for %s (load the sg module)", d.path)
	}
	fd, err := unix.Open("/dev/"+ents[0].Name(), unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	sg := &sgChanger{fd: fd}
	defer sg.Close()
	if err := d.op(mtREW, 1); err != nil {
		return false, err
	}
	buf := make([]byte, 1)
	for try := 0; try < 3; try++ {
		_, err = sg.do([]byte{0x08, 0x02, 0x00, 0x00, 0x01, 0x00}, sgDxferFromDv, buf, 2*time.Minute)
		var se senseError
		if !errors.As(err, &se) {
			return false, err // nil: a block was read, the tape holds data
		}
		switch se.key {
		case 0x08: // BLANK CHECK
			return true, nil
		case 0x06: // UNIT ATTENTION (tape just loaded): ask again
			continue
		case 0x00: // NO SENSE with ILI: a block longer than one byte
			return false, nil
		}
		return false, err
	}
	return false, err
}
