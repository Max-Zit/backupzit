package sysbackup

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// #218: the first partition of a Proxmox VE installation goes from sector 34 to
// 2047. sgdisk must make every partition exactly where it was.
func TestPartitionsAreMadeWhereTheyWere(t *testing.T) {
	const s = 512
	parts := map[int]repo.SystemPartition{
		1: {Number: 1, Start: 34 * s, Size: 2014 * s, Type: "21686148-6449-6e6f-744e-656564454649", UUID: "6037108c-06ba-482a-ba5a-5a986083a6ed"},
		2: {Number: 2, Start: 2048 * s, Size: 2097152 * s, Type: "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"},
		3: {Number: 3, Start: 2099200 * s, Size: 1000003 * s, Type: "e6d6d379-f507-44c2-a23c-238f2a3df928"},
		4: {Number: 4, Start: 3099205 * s, Size: 77 * s, Type: "0fc63daf-8483-4772-8e79-3d69d8477de4"},
	}
	j := &restoreJob{disk: &repo.SystemDisk{Table: "gpt", ID: "849c6ba4-1531-472d-bbb7-eb8cfaae68d7"}, parts: parts, sector: s, sizes: map[int]uint64{}}
	for n, p := range parts {
		j.sizes[n] = p.Size
	}
	if _, err := exec.LookPath("sgdisk"); err != nil {
		if !strings.Contains(strings.Join(j.gptArgs(), " "), "--clear --set-alignment=1 ") {
			t.Errorf("arguments: %v", j.gptArgs())
		}
		t.Skip("no sgdisk here")
	}
	img := filepath.Join(t.TempDir(), "disk")
	if err := os.WriteFile(img, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(img, 2<<30); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sgdisk", append(j.gptArgs(), img)...).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	out, err := exec.Command("sgdisk", "-p", img).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	have := map[string]string{}
	for _, l := range strings.Split(string(out), "\n") {
		if f := strings.Fields(l); len(f) > 3 {
			have[f[0]] = f[1] + "-" + f[2]
		}
	}
	for n, want := range map[string]string{"1": "34-2047", "2": "2048-2099199", "3": "2099200-3099202", "4": "3099205-3099281"} {
		if have[n] != want {
			t.Errorf("partition %s: %s, want %s", n, have[n], want)
		}
	}
}
