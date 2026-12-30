package sysbackup

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

// physicalVolume is a physical volume as the metadata of its volume group
// (vgcfgbackup) describes it.
type physicalVolume struct {
	id   string
	need uint64 // bytes up to the end of its last extent (0: not known)
}

// lvmSection is a section of LVM's text format: its values as they are written
// (a string with its quotes) and the sections in it, in order.
type lvmSection struct {
	name     string
	values   map[string]string
	sections []*lvmSection
}

func (s *lvmSection) section(name string) *lvmSection {
	for _, c := range s.sections {
		if c.name == name {
			return c
		}
	}
	return nil
}

// lvmParser reads what vgcfgbackup writes. LVM itself takes more than that (a
// section on one line, a path as a name, a section given twice); whatever this
// parser does not know is an error and never skipped: LVM would act on it.
type lvmParser struct {
	s   string
	pos int
}

var lvmNumber = regexp.MustCompile(`^[+-]?[0-9]+(\.[0-9]+)?$`)

const maxLVMDepth = 16 // sections in sections; LVM uses 5

func (p *lvmParser) errorf(format string, args ...any) error {
	return fmt.Errorf("line %d: %s", 1+strings.Count(p.s[:p.pos], "\n"), fmt.Sprintf(format, args...))
}

// next skips spaces and comments and returns the next character (0 at the end).
func (p *lvmParser) next() byte {
	for p.pos < len(p.s) {
		switch c := p.s[p.pos]; c {
		case ' ', '\t', '\n', '\r', '\v', '\f':
			p.pos++
		case '#':
			i := strings.IndexByte(p.s[p.pos:], '\n')
			if i < 0 {
				i = len(p.s) - p.pos
			}
			p.pos += i
		default:
			return c
		}
	}
	return 0
}

// word reads a name or number: the characters LVM allows in names.
func (p *lvmParser) word() string {
	start := p.pos
	for p.pos < len(p.s) {
		c := p.s[p.pos]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && !strings.ContainsRune("+-_.", rune(c)) {
			break
		}
		p.pos++
	}
	return p.s[start:p.pos]
}

// value reads a number, a string or a list of them.
func (p *lvmParser) value(list bool) (string, error) {
	switch c := p.next(); {
	case c == '"':
		start := p.pos
		for p.pos++; p.pos < len(p.s); p.pos++ {
			switch p.s[p.pos] {
			case '\\':
				p.pos++
			case '"':
				p.pos++
				return p.s[start:p.pos], nil
			}
		}
		p.pos = start
		return "", p.errorf("a string without an end")
	case c == '[' && list:
		start := p.pos
		p.pos++
		if p.next() == ']' {
			p.pos++
			return p.s[start:p.pos], nil
		}
		for {
			if _, err := p.value(false); err != nil {
				return "", err
			}
			switch p.next() {
			case ',':
				p.pos++
			case ']':
				p.pos++
				return p.s[start:p.pos], nil
			default:
				return "", p.errorf("a list that is not understood")
			}
		}
	default:
		w := p.word()
		if !lvmNumber.MatchString(w) {
			return "", p.errorf("a value that is not understood")
		}
		return w, nil
	}
}

// fill reads the values and sections up to the end of s.
func (p *lvmParser) fill(s *lvmSection, depth int) error {
	for {
		switch c := p.next(); {
		case c == 0 && p.pos == len(p.s) && depth == 0:
			return nil
		case c == '}' && depth > 0:
			p.pos++
			return nil
		}
		name := p.word()
		if name == "" {
			return p.errorf("text that is not understood")
		}
		if _, ok := s.values[name]; ok || s.section(name) != nil {
			return p.errorf("%s is given twice", name)
		}
		switch p.next() {
		case '=':
			p.pos++
			v, err := p.value(true)
			if err != nil {
				return err
			}
			s.values[name] = v
		case '{':
			p.pos++
			if depth == maxLVMDepth {
				return p.errorf("too many sections in each other")
			}
			c := &lvmSection{name: name, values: map[string]string{}}
			if err := p.fill(c, depth+1); err != nil {
				return err
			}
			s.sections = append(s.sections, c)
		default:
			return p.errorf("%s has no value", name)
		}
	}
}

// physicalVolumes reads the physical volumes from the metadata of the volume
// group vg. Metadata that is not fully understood is an error.
func physicalVolumes(vg repo.SystemVG) ([]physicalVolume, error) {
	root := &lvmSection{values: map[string]string{}}
	if strings.ContainsRune(vg.Config, 0) {
		return nil, errors.New("it is not text")
	}
	if err := (&lvmParser{s: vg.Config}).fill(root, 0); err != nil {
		return nil, err
	}
	if len(root.sections) != 1 || root.sections[0].name != vg.Name {
		return nil, fmt.Errorf("it does not describe the volume group %s alone", vg.Name)
	}
	group := root.sections[0]
	list := group.section("physical_volumes")
	if list == nil || len(list.sections) == 0 || len(list.values) > 0 {
		return nil, errors.New("it has no list of physical volumes")
	}
	num := func(s *lvmSection, key string) uint64 { n, _ := strconv.ParseUint(s.values[key], 10, 64); return n }
	extent := num(group, "extent_size")
	var out []physicalVolume
	for _, s := range list.sections {
		id := strings.Trim(s.values["id"], `"`)
		if s.values["id"] != `"`+id+`"` || id == "" || strings.ContainsAny(id, `\"`) {
			return nil, fmt.Errorf("the physical volume %s has no valid id", s.name)
		}
		if slices.ContainsFunc(out, func(o physicalVolume) bool { return o.id == id }) {
			return nil, fmt.Errorf("the physical volume %s is listed twice", id)
		}
		p := physicalVolume{id: id}
		// Sizes are in sectors of 512 bytes. Limits keep a changed backup from
		// overflowing.
		start, count := num(s, "pe_start"), num(s, "pe_count")
		if extent > 0 && extent < 1<<32 && count < 1<<32 && start < 1<<32 && count < 1<<54/extent {
			p.need = (start + count*extent) * 512
		}
		out = append(out, p)
	}
	return out, nil
}

// missingVolumes tells how many physical volumes of a volume group are on none
// of the partitions. Such a group cannot be created again.
func missingVolumes(vg repo.SystemVG, parts []repo.SystemPartition) (int, error) {
	pvs, err := physicalVolumes(vg)
	n := 0
	for _, pv := range pvs {
		if !slices.ContainsFunc(parts, func(p repo.SystemPartition) bool { return p.Content == "lvm" && p.PVUUID == pv.id }) {
			n++
		}
	}
	return n, err
}

// lvmOnly is the configuration that lets an LVM command see these devices and
// nothing else: the metadata of a volume group comes from the backup, and LVM
// writes to every physical volume it names. It replaces the filters of this
// machine, its devices file (which LVM would use instead of a filter) and the
// cache daemon of LVM before 2.03 (which knows all disks).
func lvmOnly(devices []string) string {
	var b strings.Builder
	for _, d := range devices {
		b.WriteString(`"a|^`)
		for _, c := range []byte(d) {
			if c != '/' && c != '-' && c != '_' && (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
				c = '.' // any character
			}
			b.WriteByte(c)
		}
		b.WriteString(`$|",`)
	}
	filter := "[" + b.String() + `"r|.*|"]`
	return "devices { filter=" + filter + " global_filter=" + filter + " use_devicesfile=0 } global { use_lvmetad=0 }"
}

// uniqueFS drops file systems named twice: a volume that lies on two partitions
// is listed below each of them, and backups before 0.85 recorded both.
func uniqueFS(list []repo.SystemFS) []repo.SystemFS {
	var out []repo.SystemFS
	for _, fs := range list {
		if !slices.ContainsFunc(out, func(o repo.SystemFS) bool { return o.Device == fs.Device }) {
			out = append(out, fs)
		}
	}
	return out
}
