package imaging

import (
	"bytes"
	"errors"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

type memDisk []byte

func (m memDisk) WriteAt(b []byte, off int64) (int, error) { return copy(m[off:], b), nil }

func ldmImage(style string, size uint64) *repo.DiskImage {
	img := &repo.DiskImage{Style: style, Size: size, SectorSize: 512}
	p := repo.PartitionImage{Number: 1, Offset: 63 * 512, Length: size - 2<<20, Included: true, FileSystem: "NTFS"}
	if style == StyleGPT {
		p.GPTType = gptTypeLDMData
		p.Offset = 1 << 20
	} else {
		p.MBRType = mbrTypeLDM
	}
	img.Partitions = []repo.PartitionImage{p}
	return img
}

// The partitions of a dynamic disk stay where they are: its own description
// names their places (#210).
func TestDynamicDiskKeepsItsLayout(t *testing.T) {
	const size = 64 << 20
	for _, style := range []string{StyleGPT, StyleMBR} {
		img := ldmImage(style, size)
		l, err := SuggestLayout(img, 4*size, nil, LayoutOptions{})
		if err != nil {
			t.Fatalf("%s: %v", style, err)
		}
		if l.Moved(img) {
			t.Errorf("%s: the suggested layout moves partitions: %+v", style, l.Partitions)
		}
		other := StyleMBR
		if style == StyleMBR {
			other = StyleGPT
		}
		if _, err := SuggestLayout(img, 4*size, nil, LayoutOptions{Style: other}); !errors.Is(err, errDynamicLayout) {
			t.Errorf("%s: conversion: %v", style, err)
		}
		l.Partitions[0].Length += 1 << 20
		if _, err := restorePlan(img, RestoreOptions{Layout: l}); !errors.Is(err, errDynamicLayout) {
			t.Errorf("%s: a grown partition was accepted: %v", style, err)
		}
	}
}

// The description of a dynamic MBR disk goes back to its place, also on a
// larger disk, and nothing outside it is touched.
func TestRestoreLDM(t *testing.T) {
	const size = 8 << 20
	img := ldmImage(StyleMBR, size)
	img.HeadTail = ldmTailSize
	head := append(bytes.Repeat([]byte{'h'}, 1<<20), bytes.Repeat([]byte{'t'}, ldmTailSize)...)
	for _, target := range []int{size, size + 3<<20} {
		d := memDisk(make([]byte, target))
		if err := restoreLDM(d, img, head, uint64(target)); err != nil {
			t.Fatal(err)
		}
		want := make([]byte, target)
		copy(want[512:63*512], head[512:63*512])
		copy(want[size-ldmTailSize:size], head[1<<20:])
		if !bytes.Equal(d, want) {
			t.Errorf("target of %d bytes: wrong places written", target)
		}
	}
	// A smaller disk is refused before anything is written.
	for _, style := range []string{StyleGPT, StyleMBR} {
		img := ldmImage(style, size)
		if _, err := SuggestLayout(img, size-1<<20, nil, LayoutOptions{}); !errors.Is(err, ErrTargetTooSmall) {
			t.Errorf("%s: smaller disk: %v", style, err)
		}
	}
	d := memDisk(make([]byte, size))
	// An older image has no description: nothing to do.
	img.HeadTail = 0
	if err := restoreLDM(d, img, head[:1<<20], size); err != nil || !bytes.Equal(d, make([]byte, size)) {
		t.Errorf("image without it: %v", err)
	}
}

// A partition of a dynamic disk is not restored alone, nor any partition onto
// a dynamic disk (0.84, A5).
func TestPartitionRestoreRefusesDynamicDisks(t *testing.T) {
	const mib = 1 << 20
	part := func(gpt string) repo.PartitionImage {
		return repo.PartitionImage{Number: 1, Offset: mib, Length: 100 * mib, GPTType: gpt, Included: true}
	}
	target := func(gpt string) *Disk {
		return &Disk{Number: 1, Style: StyleGPT, SectorSize: 512, Size: 1000 * mib, Partitions: []Partition{{Number: 1, Offset: mib, Length: 200 * mib, GPTType: gpt}}}
	}
	const basic = "EBD0A0A2-B9E5-4433-87C0-68B6B72699C7"
	for _, c := range []struct {
		src, dst string
		ok       bool
	}{{gptTypeLDMData, basic, false}, {basic, gptTypeLDMData, false}, {basic, basic, true}} {
		img := &repo.DiskImage{Style: StyleGPT, SectorSize: 512, Size: 1000 * mib, Partitions: []repo.PartitionImage{part(c.src)}}
		_, err := planPartitionRestore(img, target(c.dst), PartitionRestoreOptions{Partition: 1, Replace: 1})
		if (err == nil) != c.ok {
			t.Errorf("%s to %s: %v", c.src, c.dst, err)
		}
	}
}
