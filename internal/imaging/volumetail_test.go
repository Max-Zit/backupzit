package imaging

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

// shortVolume fails a read that goes over its end as a whole, as Windows
// does on a volume device.
type shortVolume []byte

var errParameter = errors.New("The parameter is incorrect.") //nolint:staticcheck // the text of Windows

func (s shortVolume) ReadAt(b []byte, off int64) (int, error) {
	if off+int64(len(b)) > int64(len(s)) {
		return 0, errParameter
	}
	return copy(b, s[off:]), nil
}

func TestVolumeThenDisk(t *testing.T) {
	disk := bytes.Repeat([]byte("disk"), 2500) // the partition: 10000 bytes
	vol := bytes.Repeat([]byte("VOLU"), 1500)  // the volume: 6000 bytes
	want := append(append([]byte{}, vol...), disk[len(vol):]...)
	src := &volumeThenDisk{vol: shortVolume(vol), volLen: int64(len(vol)), disk: bytes.NewReader(disk)}
	for _, size := range []int{1, 512, 1000, 4096, 6000, 10000} {
		var got []byte
		for off := 0; off < len(want); off += size {
			b := make([]byte, min(size, len(want)-off))
			n, err := src.ReadAt(b, int64(off))
			if n != len(b) || err != nil && !errors.Is(err, io.EOF) {
				t.Fatalf("size %d at %d: %d, %v", size, off, n, err)
			}
			got = append(got, b...)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("size %d: wrong bytes", size)
		}
	}
	// An error of the volume itself is not hidden by the disk behind it.
	src.volLen = 7000
	if _, err := src.ReadAt(make([]byte, 2000), 5500); !errors.Is(err, errParameter) {
		t.Fatalf("error of the volume: %v", err)
	}
}
