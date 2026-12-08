package sysbackup

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

type lsblkDev struct {
	Name        string     `json:"name"`
	Path        string     `json:"path"`
	Type        string     `json:"type"`
	Size        uint64     `json:"size"`
	FSType      string     `json:"fstype"`
	FSVer       string     `json:"fsver"`
	UUID        string     `json:"uuid"`
	PartUUID    string     `json:"partuuid"`
	Label       string     `json:"label"`
	PartLabel   string     `json:"partlabel"`
	PartType    string     `json:"parttype"`
	PartFlags   string     `json:"partflags"`
	PTType      string     `json:"pttype"`
	PTUUID      string     `json:"ptuuid"`
	MountPoints []*string  `json:"mountpoints"`
	MountPoint  *string    `json:"mountpoint"` // util-linux < 2.37 (#123)
	LogSec      uint32     `json:"log-sec"`
	Model       string     `json:"model"`
	FSUsed      uint64     `json:"fsused"`
	Children    []lsblkDev `json:"children"`
}

// lsblkNum is a number in lsblk's JSON output. util-linux 2.37 (RHEL,
// Rocky and Alma 9, Ubuntu 22.04) writes some of them as strings
// ("fsused": "4789460992"), newer versions as numbers; a column without a
// value is null. Anything else is an error: a size read wrongly would
// size the file systems of a restore wrongly.
type lsblkNum uint64

func (n *lsblkNum) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if bytes.Equal(b, []byte("null")) {
		*n = 0
		return nil
	}
	s := string(b)
	if len(b) >= 2 && b[0] == '"' {
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		if s == "" {
			*n = 0
			return nil
		}
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return fmt.Errorf("not a whole number: %.40q", s)
	}
	*n = lsblkNum(v)
	return nil
}

func (d *lsblkDev) UnmarshalJSON(b []byte) error {
	type plain lsblkDev // without this method
	var aux struct {
		plain
		// Shallower fields win over the embedded ones of the same name.
		Size   lsblkNum `json:"size"`
		LogSec lsblkNum `json:"log-sec"`
		FSUsed lsblkNum `json:"fsused"`
	}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	if aux.LogSec > 1<<20 {
		return fmt.Errorf("lsblk: implausible sector size %d of %s", aux.LogSec, aux.Name)
	}
	*d = lsblkDev(aux.plain)
	d.Size, d.LogSec, d.FSUsed = uint64(aux.Size), uint32(aux.LogSec), uint64(aux.FSUsed) // #nosec G115 -- LogSec checked above
	return nil
}

// parseLsblk decodes the output of lsblk -J.
func parseLsblk(out []byte) ([]lsblkDev, error) {
	var tree struct {
		BlockDevices []lsblkDev `json:"blockdevices"`
	}
	if err := json.Unmarshal(out, &tree); err != nil {
		return nil, fmt.Errorf("parse lsblk: %w", err)
	}
	return tree.BlockDevices, nil
}
func (d lsblkDev) mounts() []string {
	var out []string
	points := d.MountPoints
	if len(points) == 0 && d.MountPoint != nil { // util-linux < 2.37 has one mount point per device (#123)
		points = []*string{d.MountPoint}
	}
	for _, m := range points {
		if m != nil && *m != "" {
			out = append(out, *m)
		}
	}
	return out
}

// cLocale returns env with the C locale: the tools whose output is parsed
// (lsblk --help, tune2fs, xfs_info) translate their texts, and services
// inherit LANG from /etc/locale.conf (0.72 review R1-3: a German lsblk
// hid its column list).
func cLocale(env []string) []string {
	out := make([]string, 0, len(env)+2)
	for _, e := range env {
		if strings.HasPrefix(e, "LC_ALL=") || strings.HasPrefix(e, "LANG=") || strings.HasPrefix(e, "LANGUAGE=") {
			continue
		}
		out = append(out, e)
	}
	return append(out, "LC_ALL=C", "LANG=C")
}

// lsblkWanted are the columns a system backup reads. util-linux 2.37 added
// MOUNTPOINTS and 2.36 FSVER; an older lsblk refuses the whole list when one
// column is unknown (#123: Ubuntu 20.04 has 2.34, Debian 11 2.36).
var lsblkWanted = []string{"NAME", "PATH", "TYPE", "SIZE", "FSTYPE", "FSVER", "UUID", "PARTUUID", "LABEL", "PARTLABEL",
	"PARTTYPE", "PARTFLAGS", "PTTYPE", "PTUUID", "MOUNTPOINTS", "LOG-SEC", "MODEL", "FSUSED"}

// lsblkColumns picks the wanted columns this lsblk supports, from the
// column list of its --help: MOUNTPOINT stands in for MOUNTPOINTS, and a
// column it lacks is left out (FSVER then comes from blkid). Without a
// readable list all wanted columns are asked for.
func lsblkColumns(help []byte) []string {
	have := map[string]bool{}
	in := false
	for _, line := range strings.Split(string(help), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "Available") && strings.Contains(line, "columns") {
			in = true
			continue
		}
		if !in {
			continue
		}
		f := strings.Fields(line)
		if len(f) == 0 {
			if len(have) > 0 {
				break
			}
			continue
		}
		if f[0] == strings.ToUpper(f[0]) {
			have[f[0]] = true
		}
	}
	if !have["NAME"] || !have["SIZE"] {
		return lsblkWanted
	}
	var cols []string
	for _, c := range lsblkWanted {
		switch {
		case have[c]:
			cols = append(cols, c)
		case c == "MOUNTPOINTS" && have["MOUNTPOINT"]:
			cols = append(cols, "MOUNTPOINT")
		}
	}
	return cols
}
