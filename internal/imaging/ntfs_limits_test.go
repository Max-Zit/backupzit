package imaging

import (
	"bytes"
	"compress/bzip2"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	ntfs "www.velocidex.com/golang/go-ntfs/parser"
)

// 0.85 D3 and D4: how much a listing reads and keeps has a bound, the folders
// of real volumes are far below it and listed completely, and damaged data
// gives an error instead of a panic.

// ntfsDisk is an NTFS volume made for a test: zeros except for its parts.
// Record n of its $MFT is at mftCluster*cluster + n*1024.
type ntfsDisk struct {
	cluster int64
	parts   map[int64][]byte                 // by byte offset
	record  func(n int64) []byte             // records not in parts, may be nil
	index   func(block int64) []byte         // blocks of an index at indexCluster, may be nil
	fail    func(off int64, n int) (e error) // called before a read, may be nil
}

const (
	ntfsMFT     = 4       // cluster of the $MFT
	ntfsRecords = 1 << 21 // its records, 2 GiB
	ntfsIndex   = 1 << 21 // cluster where index begins
	ntfsVolume  = 1 << 23 // clusters of the volume
)

var nle = binary.LittleEndian

func (d *ntfsDisk) ReadAt(b []byte, off int64) (int, error) {
	if d.fail != nil {
		if err := d.fail(off, len(b)); err != nil {
			return 0, err
		}
	}
	clear(b)
	put := func(at int64, p []byte) {
		if at < off+int64(len(b)) && at+int64(len(p)) > off {
			copy(b[max(at-off, 0):], p[max(off-at, 0):])
		}
	}
	made := func(start, size, count int64, f func(int64) []byte) {
		if f == nil {
			return
		}
		for i := max(off-start, 0) / size; i < count && start+i*size < off+int64(len(b)); i++ {
			put(start+i*size, f(i))
		}
	}
	made(ntfsMFT*d.cluster, 1024, ntfsRecords, d.record)
	made(ntfsIndex*d.cluster, 4096, 1<<20, d.index)
	for at, p := range d.parts {
		put(at, p)
	}
	return len(b), nil
}

func newNTFSDisk(cluster int64) *ntfsDisk {
	boot := make([]byte, 512)
	copy(boot[3:], "NTFS    ")
	nle.PutUint16(boot[11:], 512)
	boot[13] = byte(cluster / 512) // 128 for clusters of 64 KiB
	nle.PutUint64(boot[0x28:], uint64(ntfsVolume*cluster/512-1))
	nle.PutUint64(boot[0x30:], ntfsMFT)
	boot[0x40] = 0xF6 // records of 1024 bytes
	boot[510], boot[511] = 0x55, 0xAA
	d := &ntfsDisk{cluster: cluster, parts: map[int64][]byte{0: boot}}
	d.setRecord(0, 1, ntfsNonResident(0x80, "", 1, 0, ntfsRecords*1024/cluster, ntfsRecords*1024, ntfsRun(ntfsRecords*1024/cluster, ntfsMFT)))
	return d
}

func (d *ntfsDisk) setRecord(n int64, flags uint16, attrs ...[]byte) {
	d.parts[ntfsMFT*d.cluster+n*1024] = ntfsRecord(n, flags, attrs...)
}

func ntfsRecord(n int64, flags uint16, attrs ...[]byte) []byte {
	r := make([]byte, 1024)
	copy(r, "FILE")
	nle.PutUint16(r[4:], 48)
	nle.PutUint16(r[16:], 1)
	nle.PutUint16(r[20:], 56)
	nle.PutUint16(r[22:], flags)
	nle.PutUint32(r[28:], 1024)
	nle.PutUint32(r[44:], uint32(n))
	at := 56
	for _, a := range attrs {
		if at+len(a)+8 > len(r) {
			panic("the attributes do not fit into the record")
		}
		at += copy(r[at:], a)
	}
	nle.PutUint32(r[at:], 0xffffffff)
	nle.PutUint32(r[at+4:], 0x11) // Windows leaves anything here
	nle.PutUint32(r[24:], uint32(at+8))
	return r
}

func ntfsUTF16(s string) []byte {
	var b []byte
	for _, c := range utf16.Encode([]rune(s)) {
		b = nle.AppendUint16(b, c)
	}
	return b
}

func ntfsAttr(typ uint32, name string, id uint16, header int) []byte {
	b := make([]byte, header)
	nle.PutUint32(b, typ)
	if header == 64 {
		b[8] = 1
	}
	b[9] = byte(len(utf16.Encode([]rune(name))))
	nle.PutUint16(b[10:], uint16(header))
	nle.PutUint16(b[14:], id)
	return append(b, ntfsUTF16(name)...)
}

func ntfsPad(b []byte) []byte { return append(b, make([]byte, (8-len(b)%8)%8)...) }

func ntfsResident(typ uint32, name string, id uint16, data []byte) []byte {
	b := ntfsPad(ntfsAttr(typ, name, id, 24))
	nle.PutUint32(b[16:], uint32(len(data)))
	nle.PutUint16(b[20:], uint16(len(b)))
	b = ntfsPad(append(b, data...))
	nle.PutUint32(b[4:], uint32(len(b)))
	return b
}

func ntfsNonResident(typ uint32, name string, id uint16, vcn, clusters, size int64, runs ...[]byte) []byte {
	b := ntfsPad(ntfsAttr(typ, name, id, 64))
	nle.PutUint64(b[16:], uint64(vcn))
	nle.PutUint64(b[24:], uint64(vcn+clusters-1))
	nle.PutUint16(b[32:], uint16(len(b)))
	for _, at := range []int{40, 48, 56} {
		nle.PutUint64(b[at:], uint64(size))
	}
	for _, r := range runs {
		b = append(b, r...)
	}
	b = ntfsPad(append(b, 0))
	nle.PutUint32(b[4:], uint32(len(b)))
	return b
}

// ntfsRun is count clusters at offset clusters after the run before.
func ntfsRun(count, offset int64) []byte {
	b := append([]byte{0x44}, nle.AppendUint32(nil, uint32(count))...)
	return append(b, nle.AppendUint32(nil, uint32(int32(offset)))...)
}

func ntfsFileName(parent uint64, kind byte, name string) []byte {
	b := make([]byte, 66)
	nle.PutUint64(b, parent)
	b[64], b[65] = byte(len(utf16.Encode([]rune(name)))), kind
	return append(b, ntfsUTF16(name)...)
}

func ntfsEntry(ref, parent uint64, name string) []byte {
	fn := ntfsFileName(parent, 1, name)
	b := make([]byte, 16)
	nle.PutUint64(b, ref)
	nle.PutUint16(b[10:], uint16(len(fn)))
	b = ntfsPad(append(b, fn...))
	nle.PutUint16(b[8:], uint16(len(b)))
	return b
}

// ntfsNode is an index node: header, entries and the end entry.
func ntfsNode(first int, entries ...[]byte) []byte {
	b := make([]byte, first)
	b = append(b, bytes.Join(entries, nil)...)
	end := make([]byte, 16)
	end[8], end[12] = 16, 2
	b = append(b, end...)
	nle.PutUint32(b, uint32(first))
	nle.PutUint32(b[4:], uint32(len(b)))
	nle.PutUint32(b[8:], uint32(len(b)))
	return b
}

func ntfsIndexBlock(entries ...[]byte) []byte {
	b := make([]byte, 4096)
	copy(b, "INDX")
	if copy(b[24:], ntfsNode(40, entries...)) == len(b)-24 {
		panic("the entries do not fit into the block")
	}
	return b
}

func ntfsIndexRoot(entries ...[]byte) []byte {
	b := make([]byte, 16)
	nle.PutUint32(b, 0x30)
	nle.PutUint32(b[8:], 4096)
	return ntfsResident(0x90, "$I30", 2, append(b, ntfsNode(16, entries...)...))
}

var ntfsInfo = ntfsResident(0x10, "", 0, make([]byte, 48))

// ntfsFile is the record of a file with one name.
func ntfsFile(n int64, name string, more ...[]byte) []byte {
	return ntfsRecord(n, 1, append([][]byte{ntfsInfo, ntfsResident(0x30, "", 3, ntfsFileName(rootRecord, 1, name)), ntfsResident(0x80, "", 4, []byte(name))}, more...)...)
}

// bounded fails the test when f does not end soon or allocates much.
func bounded(t *testing.T, what string, f func()) {
	t.Helper()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatalf("%s: does not end", what)
	}
	runtime.ReadMemStats(&after)
	if n := after.TotalAlloc - before.TotalAlloc; n > 64<<20 {
		t.Errorf("%s: %d MiB allocated", what, n>>20)
	}
}

func openNTFSDisk(t *testing.T, d *ntfsDisk) *Volume {
	t.Helper()
	v, err := OpenNTFS(d)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestNTFSCraftedFolders(t *testing.T) {
	small := make([]byte, 4096)
	copy(small, "INDX")
	nle.PutUint32(small[24:], 40)
	nle.PutUint32(small[28:], 4072)
	for i := 64; i < len(small); i += 2 {
		small[i] = 2 // entries of two bytes
	}
	for _, c := range []struct {
		name, want string
		set        func(d *ntfsDisk)
	}{
		{"$INDEX_ROOT outside the record", "non-resident $INDEX_ROOT", func(d *ntfsDisk) {
			d.setRecord(rootRecord, 3, ntfsNonResident(0x90, "$I30", 2, 0, 1<<18, 1<<30, ntfsRun(1<<18, ntfsIndex)))
		}},
		{"small entries", "index entry of 2 bytes", func(d *ntfsDisk) {
			d.index = func(int64) []byte { return small }
			d.setRecord(rootRecord, 3, ntfsIndexRoot(), ntfsNonResident(0xA0, "$I30", 5, 0, 1<<17, 512<<20, ntfsRun(1<<17, ntfsIndex)))
		}},
		{"small entries in the root", "index entry of 0 bytes", func(d *ntfsDisk) {
			d.setRecord(rootRecord, 3, ntfsIndexRoot(make([]byte, 100)))
		}},
		{"large attribute list", "attribute list of 262176 bytes", func(d *ntfsDisk) {
			d.setRecord(rootRecord, 3, ntfsNonResident(0x20, "", 5, 0, 65, 256<<10+32, ntfsRun(65, ntfsIndex)), ntfsIndexRoot())
		}},
		{"index without its second part", "no clusters from 1 on", func(d *ntfsDisk) {
			d.setRecord(rootRecord, 3, ntfsIndexRoot(), ntfsNonResident(0xA0, "$I30", 5, 0, 1, 3*4096, ntfsRun(1, ntfsIndex)), ntfsNonResident(0xA0, "$I30", 6, 2, 1, 0, ntfsRun(1, ntfsIndex)))
		}},
		{"index shorter than its size", "ends after 4096 of 8192 bytes", func(d *ntfsDisk) {
			d.index = func(int64) []byte { return ntfsIndexBlock() }
			d.setRecord(rootRecord, 3, ntfsIndexRoot(), ntfsNonResident(0xA0, "$I30", 5, 0, 1, 2*4096, ntfsRun(1, ntfsIndex)))
		}},
	} {
		d := newNTFSDisk(4096)
		c.set(d)
		v := openNTFSDisk(t, d)
		bounded(t, c.name, func() {
			if es, err := v.List(`\`); err == nil || len(es) > 0 || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: %d entries, %v", c.name, len(es), err)
			}
			if _, err := v.open(`\x\y`); err == nil || !strings.Contains(err.Error()+fmt.Sprint(v.ctx.EndWork()), c.want) {
				t.Errorf("%s: open: %v", c.name, err)
			}
		})
	}
}

// ntfsList is an attribute list with n entries that name attribute 4 (data) of
// record ref.
func ntfsList(n int, ref uint64) []byte {
	var b []byte
	for range n {
		e := make([]byte, 32)
		nle.PutUint32(e, 0x80)
		nle.PutUint16(e[4:], 32)
		nle.PutUint64(e[16:], ref)
		nle.PutUint16(e[24:], 4)
		b = append(b, e...)
	}
	return b
}

// An attribute list of the largest real size is read. Many files that share
// it end the listing, which also ends with its context.
func TestNTFSAttributeLists(t *testing.T) {
	list := ntfsNonResident(0x20, "", 5, 0, 64, 256<<10, ntfsRun(64, 1<<20))
	name := func(n int64) string { return fmt.Sprintf("f%07d", n) }
	disk := func(files int64) *ntfsDisk {
		d := newNTFSDisk(4096)
		d.parts[4096<<20] = ntfsList(8192, 30)
		d.record = func(n int64) []byte { return ntfsFile(n, name(n), list) }
		blocks := (files + 29) / 30
		d.index = func(block int64) []byte {
			var es [][]byte
			for n := block * 30; n < min((block+1)*30, files); n++ {
				es = append(es, ntfsEntry(uint64(100+n), rootRecord, name(100+n)))
			}
			return ntfsIndexBlock(es...)
		}
		d.setRecord(rootRecord, 3, ntfsIndexRoot(), ntfsNonResident(0xA0, "$I30", 5, 0, blocks, blocks*4096, ntfsRun(blocks, ntfsIndex)))
		return d
	}
	if es, err := openNTFSDisk(t, disk(3)).List(`\`); err != nil || len(es) != 3 {
		t.Errorf("three files: %d entries, %v", len(es), err)
	}
	v := openNTFSDisk(t, disk(200000))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := v.ListContext(ctx, `\`); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 10*time.Second {
		t.Errorf("ended by its context: %v after %s", err, time.Since(start))
	}
	if testing.Short() || os.Getenv("BACKUPZIT_TEST_SLOW") == "" {
		return
	}
	start = time.Now()
	if _, err := v.List(`\`); err == nil || !strings.Contains(err.Error(), "too many attributes") {
		t.Errorf("200000 files: %v", err)
	}
	t.Logf("ended after %s", time.Since(start))
}

// The work of a listing has a bound for the whole folder.
func TestNTFSFolderWork(t *testing.T) {
	defer func(n int64) { maxFolderWork = n }(maxFolderWork)
	d := newNTFSDisk(4096)
	d.parts[4096<<20] = ntfsList(8192, 30)
	d.record = func(n int64) []byte {
		return ntfsFile(n, "f", ntfsNonResident(0x20, "", 5, 0, 64, 256<<10, ntfsRun(64, 1<<20)))
	}
	d.setRecord(rootRecord, 3, ntfsIndexRoot(ntfsEntry(100, rootRecord, "f"), ntfsEntry(101, rootRecord, "f2")))
	v := openNTFSDisk(t, d)
	if es, err := v.List(`\`); err != nil || len(es) != 1 {
		t.Errorf("%d entries, %v", len(es), err)
	}
	maxFolderWork = 8192
	if es, err := v.List(`\`); err == nil || len(es) > 0 || !strings.Contains(err.Error(), "too many attributes") {
		t.Errorf("%d entries, %v", len(es), err)
	}
}

func TestNTFSFolderEntries(t *testing.T) {
	defer func(n int) { maxFolderEntries = n }(maxFolderEntries)
	maxFolderEntries = 9
	for _, names := range []int{3, 4} {
		d := newNTFSDisk(4096)
		d.record = func(n int64) []byte {
			name := fmt.Sprintf("f%d", n)
			return ntfsFile(n, name, ntfsResident(0x80, "s1", 5, nil), ntfsResident(0x80, "s2", 6, nil))
		}
		var es [][]byte
		for n := range names {
			es = append(es, ntfsEntry(uint64(100+n), rootRecord, fmt.Sprintf("f%d", 100+n)))
		}
		d.setRecord(rootRecord, 3, ntfsIndexRoot(es...))
		got, err := openNTFSDisk(t, d).List(`\`)
		if names == 3 && (err != nil || len(got) != 9) {
			t.Errorf("%d entries, %v", len(got), err)
		}
		if names == 4 && (err == nil || len(got) > 0 || !strings.Contains(err.Error(), "more than 9 entries")) {
			t.Errorf("%d entries, %v", len(got), err)
		}
	}
}

// Large folders are listed completely: with clusters of 512 bytes to 64 KiB,
// and with an index in many fragments, which are named by several attributes
// in an attribute list.
func TestNTFSLargeFolders(t *testing.T) {
	name := func(n int64) string { return fmt.Sprintf("file %07d with a longer name.txt", n) }
	for _, cluster := range []int64{512, 4096, 65536} {
		files := int64(20000)
		if cluster == 4096 && os.Getenv("BACKUPZIT_TEST_SLOW") != "" {
			files = 1000000
		}
		const per = 20
		blocks := (files + per - 1) / per
		clusters := (blocks*4096 + cluster - 1) / cluster
		index := func(block int64) []byte {
			if block >= blocks {
				b := make([]byte, 4096) // never used: anything
				for i := range b {
					b[i] = byte(i)
				}
				return b
			}
			var es [][]byte
			for n := block * per; n < min((block+1)*per, files); n++ {
				es = append(es, ntfsEntry(uint64(100+n), rootRecord, name(100+n)))
			}
			return ntfsIndexBlock(es...)
		}
		for _, parts := range []int64{1, 40} {
			d := newNTFSDisk(cluster)
			d.record = func(n int64) []byte { return ntfsFile(n, name(n)) }
			d.index = index
			size := clusters * cluster / 4096 * 4096
			var attrs [][]byte
			if parts == 1 {
				attrs = [][]byte{ntfsNonResident(0xA0, "$I30", 5, 0, clusters, size, ntfsRun(clusters, ntfsIndex))}
			} else {
				// Part i is in record 40+i, the list in the folder itself;
				// they are listed from the last to the first.
				var list []byte
				each := (clusters + parts - 1) / parts
				for i := parts - 1; i >= 0; i-- {
					vcn, s := i*each, int64(0)
					if vcn >= clusters {
						continue
					}
					if i == 0 {
						s = size // only the first part has it
					}
					n := min(each, clusters-vcn)
					d.setRecord(40+i, 1, ntfsNonResident(0xA0, "$I30", 7, vcn, n, s, ntfsRun(n, ntfsIndex+vcn)))
					e := make([]byte, 40)
					nle.PutUint32(e, 0xA0)
					nle.PutUint16(e[4:], 40)
					e[6], e[7] = 4, 26
					nle.PutUint64(e[8:], uint64(vcn))
					nle.PutUint64(e[16:], uint64(40+i))
					nle.PutUint16(e[24:], 7)
					copy(e[26:], ntfsUTF16("$I30"))
					list = append(list, e...)
				}
				d.parts[cluster<<20] = list
				n := (int64(len(list)) + cluster - 1) / cluster
				attrs = [][]byte{ntfsNonResident(0x20, "", 5, 0, n, int64(len(list)), ntfsRun(n, 1<<20))}
			}
			d.setRecord(rootRecord, 3, append([][]byte{ntfsIndexRoot()}, attrs...)...)
			es, err := openNTFSDisk(t, d).List(`\`)
			if err != nil || int64(len(es)) != files {
				t.Errorf("clusters of %d, index in %d parts: %d entries, %v", cluster, parts, len(es), err)
				continue
			}
			for i, e := range es {
				if e.Name != name(100+int64(i)) || e.ID != uint64(100+i) {
					t.Fatalf("entry %d: %+v", i, e)
				}
			}
		}
	}
}

// Other indexes ($Extend\$Quota and others) hold no names and are no error.
func TestNTFSOtherIndex(t *testing.T) {
	d := newNTFSDisk(4096)
	other := ntfsResident(0x90, "$Q", 2, append(make([]byte, 16), ntfsNode(16, bytes.Repeat([]byte{40, 0, 40, 0}, 20))...))
	d.setRecord(rootRecord, 3, other)
	if es, err := openNTFSDisk(t, d).List(`\`); err != nil || len(es) != 0 {
		t.Errorf("%d entries, %v", len(es), err)
	}
}

// A compressed cluster whose last chunk says it goes on for one byte more
// than there is, and one that ends inside a pointer.
func TestLZNT1End(t *testing.T) {
	good := []byte{0x05, 0xB0, 0x02, 'a', 0x00, 0x00, 'b', 'c'} // a, three times that, b, c
	if out, err := ntfs.LZNT1Decompress(good); err != nil || string(out) != "aaaabc" {
		t.Errorf("a good chunk: %q %v", out, err)
	}
	for n := range good {
		if n < 2 {
			continue
		}
		if out, err := ntfs.LZNT1Decompress(good[:n]); err == nil {
			t.Errorf("cut to %d bytes: %q", n, out)
		}
	}
	full := make([]byte, 4096)
	nle.PutUint16(full, 0xB000|4094)
	if _, err := ntfs.LZNT1Decompress(full); err == nil {
		t.Error("a chunk one byte longer than the cluster was accepted")
	}
	for tag := range 256 { // a pointer in every place before the end
		in := append([]byte{0, 0, byte(tag)}, bytes.Repeat([]byte{0}, 9)...)
		nle.PutUint16(in, 0xB000|uint16(len(in)-3))
		_, _ = ntfs.LZNT1Decompress(in)
	}
}

// A damaged compressed file is an error of that file: the restore goes on.
func TestNTFSDamagedCompressedFile(t *testing.T) {
	d := newNTFSDisk(4096)
	data := make([]byte, 4096)
	nle.PutUint16(data, 0xB000|4094)
	d.parts[4096<<20] = data
	packed := ntfsNonResident(0x80, "", 4, 0, 16, 65536, ntfsRun(1, 1<<20), []byte{0x01, 15})
	nle.PutUint16(packed[12:], 1) // compressed
	nle.PutUint16(packed[34:], 4) // in units of 16 clusters
	d.parts[ntfsMFT*4096+100*1024] = ntfsRecord(100, 1, ntfsInfo, ntfsResident(0x30, "", 3, ntfsFileName(rootRecord, 1, "bad")), packed)
	d.parts[ntfsMFT*4096+101*1024] = ntfsFile(101, "good")
	d.setRecord(rootRecord, 3, ntfsIndexRoot(ntfsEntry(100, rootRecord, "bad"), ntfsEntry(101, rootRecord, "good")))
	v := openNTFSDisk(t, d)
	r, _, err := v.ReadFile(`\bad`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r); err == nil {
		t.Error("the damaged file was read")
	}
	dir := t.TempDir()
	st, err := v.Extract(context.Background(), []string{`\`}, func(p string) string { return dir + strings.ReplaceAll(p, `\`, "/") }, nil)
	if err != nil || st.Files != 1 || len(st.Errors) != 1 || !strings.Contains(st.Errors[0], "bad") {
		t.Errorf("restore: %+v %v", st, err)
	}
	if b, err := os.ReadFile(dir + "/good"); err != nil || string(b) != "good" {
		t.Errorf("good: %q %v", b, err)
	}
}

// Whatever goes wrong inside the reader is an error of the call, and the next
// call works again.
func TestNTFSVolumeGuard(t *testing.T) {
	f, err := os.Open("testdata/links-streams.ntfs.bz2")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := io.ReadAll(bzip2.NewReader(f))
	if err != nil {
		t.Fatal(err)
	}
	broken := false
	src := panicReader{bytes.NewReader(img), &broken}
	v, err := OpenNTFS(src)
	if err != nil {
		t.Fatal(err)
	}
	r, _, err := v.ReadFile(`\ads.txt`)
	if err != nil {
		t.Fatal(err)
	}
	v.ctx.Purge()
	broken = true
	for name, call := range map[string]func() error{
		"open":     func() error { _, err := OpenNTFS(src); return err },
		"measure":  func() error { _, err := MeasureNTFS(src); return err },
		"list":     func() error { _, err := v.List(`\`); return err },
		"stat":     func() error { _, err := v.Stat(`\ads.txt`); return err },
		"realpath": func() error { _, err := v.RealPath(`\ads.txt`); return err },
		"readfile": func() error { _, _, err := v.ReadFile(`\ads.txt`); return err },
		"read": func() error {
			_, err := lockedReaderAt{v, panicReader{nil, &broken}}.ReadAt(make([]byte, 1), 0)
			return err
		},
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "damaged or unsupported") {
			t.Errorf("%s: %v", name, err)
		}
	}
	broken = false
	if es, err := v.List(`\`); err != nil || len(es) == 0 {
		t.Errorf("list afterwards: %d entries, %v", len(es), err)
	}
	if b, err := io.ReadAll(r); err != nil || string(b) != "main stream" {
		t.Errorf("read afterwards: %q %v", b, err)
	}
}

type panicReader struct {
	r      io.ReaderAt
	broken *bool
}

func (p panicReader) ReadAt(b []byte, off int64) (int, error) {
	if *p.broken {
		panic("broken")
	}
	return p.r.ReadAt(b, off)
}

// A storage that fails in the middle of an index is not a shorter folder.
func TestNTFSIndexReadError(t *testing.T) {
	d := newNTFSDisk(4096)
	d.record = func(n int64) []byte { return ntfsFile(n, "f") }
	d.index = func(int64) []byte { return ntfsIndexBlock(ntfsEntry(100, rootRecord, "f")) }
	d.setRecord(rootRecord, 3, ntfsIndexRoot(), ntfsNonResident(0xA0, "$I30", 5, 0, 1024, 4<<20, ntfsRun(1024, ntfsIndex)))
	v := openNTFSDisk(t, d)
	d.fail = func(off int64, _ int) error {
		if off >= ntfsIndex*4096+2<<20 {
			return errors.New("no connection")
		}
		return nil
	}
	if es, err := v.List(`\`); err == nil || len(es) > 0 || !strings.Contains(err.Error(), "no connection") {
		t.Errorf("%d entries, %v", len(es), err)
	}
	d.fail = nil
	if es, err := v.List(`\`); err != nil || len(es) != 1 {
		t.Errorf("%d entries, %v", len(es), err)
	}
}
