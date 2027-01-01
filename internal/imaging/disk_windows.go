//go:build windows

package imaging

import (
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Windows I/O control codes used for imaging.
const (
	ioctlDiskGetDriveGeometryEx            = 0x000700A0
	ioctlDiskGetDriveLayoutEx              = 0x00070050
	ioctlDiskSetDriveLayoutEx              = 0x0007C054
	ioctlDiskCreateDisk                    = 0x0007C058
	ioctlDiskUpdateProperties              = 0x00070140
	ioctlDiskGetLengthInfo                 = 0x0007405C
	ioctlDiskGetDiskAttributes             = 0x000700F0
	ioctlDiskSetDiskAttributes             = 0x0007C0F4
	ioctlVolumeGetVolumeDiskExtents        = 0x00560000
	ioctlStorageQueryProperty              = 0x002D1400
	fsctlGetVolumeBitmap                   = 0x0009006F
	fsctlGetNtfsVolumeData                 = 0x00090064
	fsctlLockVolume                        = 0x00090018
	fsctlDismountVolume                    = 0x00090020
	fsctlAllowExtendedDasdIO               = 0x00090083
	partitionStyleMBR                      = 0
	partitionStyleGPT                      = 1
	diskAttributeOffline            uint64 = 0x1
	diskAttributeReadOnly           uint64 = 0x2
)

func ioctl(h windows.Handle, code uint32, in []byte, outSize int) ([]byte, error) {
	for {
		out := make([]byte, outSize)
		var n uint32
		var inPtr *byte
		if len(in) > 0 {
			inPtr = &in[0]
		}
		var outPtr *byte
		if outSize > 0 {
			outPtr = &out[0]
		}
		err := windows.DeviceIoControl(h, code, inPtr, uint32(len(in)), outPtr, uint32(outSize), &n, nil) // #nosec G115 -- length of a small buffer for a Windows API call
		if err == windows.ERROR_INSUFFICIENT_BUFFER || err == windows.ERROR_MORE_DATA {
			if outSize >= 64<<20 {
				return nil, err
			}
			outSize *= 2
			continue
		}
		if err != nil {
			return nil, err
		}
		return out[:n], nil
	}
}

func openDevice(path string, write bool) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	access := uint32(windows.GENERIC_READ)
	if write {
		access |= windows.GENERIC_WRITE
	}
	return windows.CreateFile(p, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil,
		windows.OPEN_EXISTING, 0, 0)
}

func guidString(b []byte) string {
	g := windows.GUID{
		Data1: binary.LittleEndian.Uint32(b[0:4]),
		Data2: binary.LittleEndian.Uint16(b[4:6]),
		Data3: binary.LittleEndian.Uint16(b[6:8]),
	}
	copy(g.Data4[:], b[8:16])
	return strings.Trim(g.String(), "{}")
}

func guidBytes(s string) ([16]byte, error) {
	var out [16]byte
	g, err := windows.GUIDFromString("{" + strings.Trim(s, "{}") + "}")
	if err != nil {
		return out, err
	}
	binary.LittleEndian.PutUint32(out[0:4], g.Data1)
	binary.LittleEndian.PutUint16(out[4:6], g.Data2)
	binary.LittleEndian.PutUint16(out[6:8], g.Data3)
	copy(out[8:], g.Data4[:])
	return out, nil
}

// physicalDrivePath returns \\.\PhysicalDriveN.
func physicalDrivePath(n int) string { return fmt.Sprintf(`\\.\PhysicalDrive%d`, n) }

// ListDisks returns all physical disks with their partitions and volumes.
func ListDisks() ([]Disk, error) {
	disks, _, err := listDisks()
	return disks, err
}

// diskProblem is a disk Windows has but does not open, or not read.
type diskProblem struct {
	number int
	err    error
}

// listDisks is ListDisks that also names the disks that could not be opened.
func listDisks() ([]Disk, []diskProblem, error) {
	vols, err := listVolumes()
	if err != nil {
		return nil, nil, err
	}
	sysVol := runningSystemVolume()
	disks, left, err := readDisks(driveNumbers(), openDisk)
	if err != nil {
		return nil, nil, err
	}
	for k := range disks {
		d, n := &disks[k], disks[k].Number
		for i := range d.Partitions {
			p := &d.Partitions[i]
			for _, v := range vols {
				if v.disk == n && v.offset == p.Offset {
					p.VolumeGUIDPath = v.guidPath
					p.MountPoints = v.mounts
					p.FileSystem = v.fs
					p.Label = v.label
				}
				for _, e := range v.extents {
					if e.disk == n && e.offset > p.Offset && e.offset < p.Offset+p.Length {
						p.behind = append(p.behind, v.name())
					}
				}
			}
		}
		d.System = systemDisk(*d) || holdsVolume(*d, sysVol)
	}
	return disks, left, nil
}

// openError: a disk could not be opened (any other error comes from reading it).
type openError struct{ error }

func (e openError) Unwrap() error { return e.error }

func openDisk(n int) (Disk, error) {
	h, err := openDevice(physicalDrivePath(n), false)
	if err != nil {
		return Disk{}, openError{err}
	}
	defer func() { _ = windows.CloseHandle(h) }()
	return readDisk(h, n)
}

// readDisks reads the disks with these numbers.
func readDisks(numbers []int, read func(int) (Disk, error)) (disks []Disk, left []diskProblem, err error) {
	for _, n := range numbers {
		d, err := read(n)
		var open openError
		switch {
		case err == nil:
			disks = append(disks, d)
		case errors.Is(err, errNoMedia):
			// A drive without a medium (a card reader, the storage of a USB
			// printer) is no disk to back up and must not hide the others
			// (#193).
		case !errors.As(err, &open) && n >= 64:
			// Nobody looked at these before: one that cannot be read does not
			// stop the backup of the others.
			left = append(left, diskProblem{n, err})
		case !errors.As(err, &open):
			return nil, nil, fmt.Errorf("disk %d: %w", n, err)
		case errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) || noMedia(err):
		case errors.Is(err, windows.ERROR_ACCESS_DENIED):
			return nil, nil, fmt.Errorf("reading disks requires administrator rights: %w", open.error)
		default:
			left = append(left, diskProblem{n, open.error})
		}
	}
	return disks, left, nil
}

var physicalDriveRe = regexp.MustCompile(`^PhysicalDrive(\d{1,6})$`)

// driveNumbers are the numbers of the disks Windows has now. They are not always
// small: a disk plugged in again or a server with many LUNs gets higher ones.
func driveNumbers() []int {
	var out []int
	for n := 0; n < 64; n++ { // as ever, should the list below fail
		out = append(out, n)
	}
	for size := 1 << 16; size <= 1<<22; size *= 2 {
		buf := make([]uint16, size)
		k, err := windows.QueryDosDevice(nil, &buf[0], uint32(len(buf))) // #nosec G115 -- at most 4 Mi
		if errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
			continue
		}
		if err == nil {
			for _, name := range strings.Split(string(utf16.Decode(buf[:k])), "\x00") {
				if m := physicalDriveRe.FindStringSubmatch(name); m != nil {
					if n, _ := strconv.Atoi(m[1]); n >= 64 {
						out = append(out, n)
					}
				}
			}
		}
		break
	}
	slices.Sort(out)
	return out
}

func systemDisk(d Disk) bool {
	win := strings.ToUpper(strings.TrimRight(windowsDir(), `\`))
	for _, p := range d.Partitions {
		for _, m := range p.MountPoints {
			if len(win) >= 2 && strings.EqualFold(strings.TrimRight(m, `\`), win[:2]) {
				return true
			}
		}
	}
	return false
}

// runningSystemVolume returns the volume GUID path of the system partition
// the running Windows started from (its EFI or System Reserved partition,
// which may be on another disk than C:), or "" in Windows PE and when it
// is not known. Setup records it as \Device\HarddiskVolumeN.
func runningSystemVolume() string {
	if inWinPE() {
		return ""
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\Setup`, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	dev, _, err := k.GetStringValue("SystemPartition")
	_ = k.Close()
	if err != nil || dev == "" {
		return ""
	}
	vols, err := listVolumes()
	if err != nil {
		return ""
	}
	for _, v := range vols {
		// QueryDosDevice takes "Volume{…}", without \\?\ and the slash.
		name := strings.TrimSuffix(strings.TrimPrefix(v.guidPath, `\\?\`), `\`)
		n, _ := windows.UTF16PtrFromString(name)
		buf := make([]uint16, 512)
		if _, err := windows.QueryDosDevice(n, &buf[0], uint32(len(buf))); err == nil && strings.EqualFold(windows.UTF16ToString(buf), dev) { // #nosec G115 -- length of a small buffer for a Windows API call
			return v.guidPath
		}
	}
	return ""
}

// holdsVolume tells whether a partition of d is the volume guidPath.
func holdsVolume(d Disk, guidPath string) bool {
	if guidPath == "" {
		return false
	}
	for _, p := range d.Partitions {
		if strings.EqualFold(p.VolumeGUIDPath, guidPath) {
			return true
		}
	}
	return false
}

func windowsDir() string {
	dir, _ := windows.GetSystemWindowsDirectory()
	return dir
}

// errNoMedia: a removable drive has no medium, or reports a size of 0.
var errNoMedia = errors.New("no medium in the drive")

// noMedia tells whether the error of a disk call means that the drive has
// no medium.
func noMedia(err error) bool {
	return errors.Is(err, windows.ERROR_NOT_READY) || errors.Is(err, windows.ERROR_NO_MEDIA_IN_DRIVE) ||
		errors.Is(err, windows.ERROR_DEV_NOT_EXIST) || errors.Is(err, windows.ERROR_INVALID_FUNCTION)
}

func readDisk(h windows.Handle, n int) (Disk, error) {
	d := Disk{Number: n}
	// A removable drive (USB, SD, a card reader) without a medium is
	// skipped (#193); a fixed disk that does not answer stays an error, so
	// that a backup never leaves a real disk out silently.
	d.Model, d.Bus, d.Serial = storageInfo(h)
	removable := d.Bus == "usb" || d.Bus == "sd" || d.Bus == "removable"
	geo, err := ioctl(h, ioctlDiskGetDriveGeometryEx, nil, 256)
	if err != nil {
		if removable && noMedia(err) {
			return d, fmt.Errorf("geometry: %w (%w)", errNoMedia, err)
		}
		return d, fmt.Errorf("geometry: %w", err)
	}
	d.SectorSize = binary.LittleEndian.Uint32(geo[20:24])
	d.Size = binary.LittleEndian.Uint64(geo[24:32])
	if d.Size == 0 {
		if removable {
			return d, errNoMedia
		}
		return d, errors.New("the disk reports a size of 0")
	}

	lay, err := ioctl(h, ioctlDiskGetDriveLayoutEx, nil, 48+144*16)
	if err != nil {
		return d, fmt.Errorf("layout: %w", err)
	}
	style := binary.LittleEndian.Uint32(lay[0:4])
	count := int(binary.LittleEndian.Uint32(lay[4:8]))
	switch style {
	case partitionStyleMBR:
		d.Style = StyleMBR
		d.MBRSignature = binary.LittleEndian.Uint32(lay[8:12])
	case partitionStyleGPT:
		d.Style = StyleGPT
		d.GPTDiskID = guidString(lay[8:24])
	default:
		d.Style = StyleRaw
	}
	for i := 0; i < count; i++ {
		e := lay[48+i*144 : 48+(i+1)*144]
		p := Partition{
			Offset: binary.LittleEndian.Uint64(e[8:16]),
			Length: binary.LittleEndian.Uint64(e[16:24]),
			Number: int(binary.LittleEndian.Uint32(e[24:28])),
		}
		u := e[32:]
		switch d.Style {
		case StyleMBR:
			p.MBRType = u[0]
			p.Bootable = u[1] != 0
			if p.MBRType == 0 {
				continue // unused slot
			}
		case StyleGPT:
			p.GPTType = guidString(u[0:16])
			p.GPTID = guidString(u[16:32])
			p.GPTAttributes = binary.LittleEndian.Uint64(u[32:40])
			p.Name = syscall.UTF16ToString((*[36]uint16)(unsafe.Pointer(&u[40]))[:]) // #nosec G103 -- pointer passed to a Windows API call
		}
		if p.Length == 0 {
			continue
		}
		d.Partitions = append(d.Partitions, p)
	}
	sort.Slice(d.Partitions, func(i, j int) bool { return d.Partitions[i].Offset < d.Partitions[j].Offset })
	// An empty MBR may be a disk that was never initialized, which Windows
	// reports the same way; its first sector tells. When it cannot be read,
	// the disk stays MBR as before.
	if d.Style == StyleMBR && len(d.Partitions) == 0 {
		if sec, err := readSector0(h, d.SectorSize); err == nil && noPartitionTable(sec) {
			d.Style, d.MBRSignature = StyleRaw, 0
		}
	}
	return d, nil
}

// readSector0 reads the first sector of disk h (a whole sector, as raw disk
// devices require). The offset is given in an OVERLAPPED, which a handle
// opened without FILE_FLAG_OVERLAPPED reads synchronously, so it does not
// depend on the handle's file position.
func readSector0(h windows.Handle, sectorSize uint32) ([]byte, error) {
	b := make([]byte, max(sectorSize, 512))
	var n uint32
	if err := windows.ReadFile(h, b, &n, &windows.Overlapped{}); err != nil {
		return nil, err
	}
	if n < 512 {
		return nil, fmt.Errorf("read %d bytes of sector 0", n)
	}
	return b[:n], nil
}

// storageInfo returns "Vendor Product", the bus kind ("usb", "sd",
// "virtual-file", "removable" or "") and the serial number (empty when the
// device reports none) from IOCTL_STORAGE_QUERY_PROPERTY.
func storageInfo(h windows.Handle) (model, bus, serial string) {
	q := make([]byte, 12) // PropertyId=StorageDeviceProperty(0), QueryType=PropertyStandardQuery(0)
	out, err := ioctl(h, ioctlStorageQueryProperty, q, 1024)
	if err != nil || len(out) < 28 {
		return "", "", ""
	}
	// STORAGE_DEVICE_DESCRIPTOR: RemovableMedia at 10, BusType at 28.
	if len(out) >= 32 {
		switch binary.LittleEndian.Uint32(out[28:32]) {
		case 7: // BusTypeUsb
			bus = "usb"
		case 0xC, 0xD: // BusTypeSd, BusTypeMmc
			bus = "sd"
		case 0xF: // BusTypeFileBackedVirtual (a mounted VHD/VHDX or ISO)
			bus = "virtual-file"
		}
	}
	if bus == "" && out[10] != 0 {
		bus = "removable"
	}
	str := func(off uint32) string {
		if off == 0 || int(off) >= len(out) {
			return ""
		}
		end := int(off)
		for end < len(out) && out[end] != 0 {
			end++
		}
		return strings.TrimSpace(string(out[off:end]))
	}
	// SerialNumberOffset at 24.
	model = strings.TrimSpace(str(binary.LittleEndian.Uint32(out[12:16])) + " " + str(binary.LittleEndian.Uint32(out[16:20])))
	return model, bus, str(binary.LittleEndian.Uint32(out[24:28]))
}

type diskExtent struct {
	disk   int
	offset uint64
}

type volumeInfo struct {
	guidPath string // \\?\Volume{...}\
	// extents are the places of the volume; disk and offset are set only
	// for a volume in one piece.
	extents []diskExtent
	disk    int
	offset  uint64
	mounts  []string
	fs      string
	label   string
}

// name is how the volume is called in a message.
func (v volumeInfo) name() string {
	if len(v.mounts) > 0 {
		return strings.TrimRight(v.mounts[0], `\`)
	}
	return strings.TrimSuffix(v.guidPath, `\`)
}

func listVolumes() ([]volumeInfo, error) {
	buf := make([]uint16, windows.MAX_PATH)
	fh, err := windows.FindFirstVolume(&buf[0], uint32(len(buf))) // #nosec G115 -- length of a small buffer for a Windows API call
	if err != nil {
		return nil, fmt.Errorf("enumerate volumes: %w", err)
	}
	defer windows.FindVolumeClose(fh)
	var out []volumeInfo
	for {
		guidPath := windows.UTF16ToString(buf)
		if v, ok := describeVolume(guidPath); ok {
			out = append(out, v)
		}
		if err := windows.FindNextVolume(fh, &buf[0], uint32(len(buf))); err != nil { // #nosec G115 -- length of a small buffer for a Windows API call
			break
		}
	}
	return out, nil
}

func describeVolume(guidPath string) (volumeInfo, bool) {
	v := volumeInfo{guidPath: guidPath, disk: -1}
	h, err := openDevice(strings.TrimSuffix(guidPath, `\`), false)
	if err != nil {
		// Opening a volume for read needs admin; fall back to no access.
		p, _ := windows.UTF16PtrFromString(strings.TrimSuffix(guidPath, `\`))
		h, err = windows.CreateFile(p, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			return v, false
		}
	}
	ext, err := ioctl(h, ioctlVolumeGetVolumeDiskExtents, nil, 256)
	_ = windows.CloseHandle(h)
	if err != nil || len(ext) < 32 {
		return v, false
	}
	for e := ext[8:]; len(e) >= 24 && uint64(len(v.extents)) < uint64(binary.LittleEndian.Uint32(ext[0:4])); e = e[24:] {
		v.extents = append(v.extents, diskExtent{int(binary.LittleEndian.Uint32(e[0:4])), binary.LittleEndian.Uint64(e[8:16])})
	}
	// A volume in several pieces (spanned, striped, mirrored) is no single
	// partition: its pieces are read from the disks, without a snapshot.
	if len(v.extents) == 1 {
		v.disk, v.offset = v.extents[0].disk, v.extents[0].offset
	}

	names := make([]uint16, 1024)
	var n uint32
	gp, _ := windows.UTF16PtrFromString(guidPath)
	if windows.GetVolumePathNamesForVolumeName(gp, &names[0], uint32(len(names)), &n) == nil { // #nosec G115 -- length of a small buffer for a Windows API call
		start := 0
		for i := 0; i < int(n); i++ {
			if names[i] == 0 {
				if i > start {
					v.mounts = append(v.mounts, windows.UTF16ToString(names[start:i]))
				}
				start = i + 1
			}
		}
	}
	label := make([]uint16, windows.MAX_PATH+1)
	fs := make([]uint16, windows.MAX_PATH+1)
	if windows.GetVolumeInformation(gp, &label[0], uint32(len(label)), nil, nil, nil, &fs[0], uint32(len(fs))) == nil { // #nosec G115 -- length of a small buffer for a Windows API call
		v.label = windows.UTF16ToString(label)
		v.fs = windows.UTF16ToString(fs)
	}
	return v, true
}

// openTargetChecked opens disk n for writing and checks, on the opened device,
// that it is still the disk the restore was confirmed for (want; nil: not
// checked). The check runs after the open, so a disk that arrives under
// the same number in between is refused, not written.
func openTargetChecked(n int, want *DiskIdentity) (windows.Handle, error) {
	h, err := openDevice(physicalDrivePath(n), true)
	if err != nil {
		return 0, fmt.Errorf("open target disk: %w", err)
	}
	if want == nil {
		return h, nil
	}
	d, err := readDisk(h, n)
	if err == nil {
		err = want.Matches(d)
	}
	if err != nil {
		_ = windows.CloseHandle(h)
		return 0, err
	}
	return h, nil
}

// hasNumber tells whether disks has a disk with number n.
func hasNumber(disks []Disk, n int) bool {
	for _, d := range disks {
		if d.Number == n {
			return true
		}
	}
	return false
}
