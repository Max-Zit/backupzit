package tape

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// What a run waits for (Want.Reason): a blank or recyclable tape, or one
// particular tape of a set.
const (
	WantBlank = "blank"
	WantTape  = "tape"
)

// Want describes the tape a run needs when none suitable is at hand.
type Want struct {
	Reason  string
	SetID   string
	UUID    string
	Barcode string
	Seq     int
}

// KnownTape is what the last label read of a tape said (by barcode).
type KnownTape struct {
	UUID    string `json:"uuid,omitempty"`
	SetID   string `json:"set_id,omitempty"`
	Pool    string `json:"pool,omitempty"`
	Seq     int    `json:"seq,omitempty"`
	Blank   bool   `json:"blank,omitempty"`
	Foreign bool   `json:"foreign,omitempty"`
}

// Library makes tapes ready in a drive: through a changer (robot) when
// there is one, otherwise by asking an operator (Wait).
type Library struct {
	Drive Drive
	// Changer is nil for a standalone drive. DriveIndex is the drive's
	// position among the changer's data transfer elements.
	Changer    Changer
	DriveIndex int
	Pool       string
	// SetID is the set being written (a copy session): its own tapes are
	// never taken as blank ones, whatever else says they may be
	// overwritten.
	SetID string
	// Recyclable are the tapes that may be overwritten (api.Run
	// TapeRecyclable): "uuid:<label UUID>", "set:<set ID>" (the tapes whose
	// label names that set) and "barcode:<barcode>" (a tape without a
	// BackupZit label). A plain entry, from older consoles, is a label
	// UUID or the barcode of a tape without a label. A tape that carries a
	// BackupZit label is never matched by its barcode alone: the label it
	// has now must be the one the console let go.
	Recyclable []string
	// Wait asks for a tape and returns once an operator says it is there
	// (nil error), or with the reason it will not be.
	Wait func(ctx context.Context, w Want) error
	// Abandoned are sets this agent started but never finished a session
	// of (the run failed): their tapes count as blank.
	Abandoned map[string]bool
	// Known caches what labels said, by barcode (may be nil).
	Known map[string]KnownTape
	// ReadyTimeout bounds the wait for a drive to load a tape (0: 5 min).
	ReadyTimeout time.Duration
	Log          func(msg string, args ...any)
}

func (l *Library) logf(msg string, args ...any) {
	if l.Log != nil {
		l.Log(msg, args...)
	}
}

// recyclableLabel tells whether a tape whose label has uuid and setID may
// be overwritten.
func (l *Library) recyclableLabel(uuid, setID string) bool {
	if uuid == "" && setID == "" {
		return false
	}
	for _, r := range l.Recyclable {
		kind, v, ok := strings.Cut(r, ":")
		if !ok {
			kind, v = "uuid", r
		}
		switch {
		case v == "":
		case kind == "uuid" && v == uuid:
			return true
		case kind == "set" && v == setID:
			return true
		}
	}
	return false
}

// recyclableUnlabeled tells whether the tape with barcode, which has no
// BackupZit label (data of another program), may be overwritten.
func (l *Library) recyclableUnlabeled(barcode string) bool {
	if barcode == "" {
		return false
	}
	for _, r := range l.Recyclable {
		kind, v, ok := strings.Cut(r, ":")
		if !ok {
			kind, v = "barcode", r
		}
		if kind == "barcode" && v == barcode {
			return true
		}
	}
	return false
}

// ownSet tells whether a label of setID belongs to the set being written.
func (l *Library) ownSet(setID string) bool { return l.SetID != "" && setID == l.SetID }

func (l *Library) remember(barcode string, lb *Label, err error) {
	if barcode == "" || l.Known == nil {
		return
	}
	switch {
	case lb != nil:
		l.Known[barcode] = KnownTape{UUID: lb.UUID, SetID: lb.SetID, Pool: lb.Pool, Seq: lb.Seq}
	case errors.Is(err, ErrBlank):
		l.Known[barcode] = KnownTape{Blank: true}
	case errors.Is(err, ErrNotLabel):
		l.Known[barcode] = KnownTape{Foreign: true}
	}
}

// usableBlank tells whether the tape whose label read gave lb, err may be
// written as a new tape of a set: blank, labelled for this pool (or no
// pool) without a set, or listed as recyclable.
func (l *Library) usableBlank(barcode string, lb *Label, err error) bool {
	switch {
	case errors.Is(err, ErrBlank):
		return true
	case lb != nil:
		if l.ownSet(lb.SetID) {
			return false // a tape this set wrote (review H2)
		}
		if l.recyclableLabel(lb.UUID, lb.SetID) {
			return true
		}
		if lb.SetID != "" && l.Abandoned[lb.SetID] {
			return true
		}
		return lb.SetID == "" && (lb.Pool == "" || lb.Pool == l.Pool)
	case errors.Is(err, ErrNotLabel):
		return l.recyclableUnlabeled(barcode)
	}
	return false
}

func (l *Library) wait(ctx context.Context, w Want) error {
	if l.Wait == nil {
		if w.Reason == WantBlank {
			return errors.New("no blank or recyclable tape is available")
		}
		return fmt.Errorf("tape %d of set %s (barcode %q) is not available", w.Seq, w.SetID, w.Barcode)
	}
	return l.Wait(ctx, w)
}

// waitReady waits until the drive reports a loaded tape.
func (l *Library) waitReady(ctx context.Context) error {
	limit := l.ReadyTimeout
	if limit <= 0 {
		limit = 5 * time.Minute
	}
	end := time.Now().Add(limit)
	for {
		var st Status
		var err error
		if r, ok := l.Drive.(Reopener); ok {
			// A drive that is still loading may refuse the open (busy).
			err = r.Reopen()
		}
		if err == nil {
			st, err = l.Drive.Status()
		}
		if err == nil && st.Online {
			return nil
		}
		if time.Now().After(end) {
			if err == nil {
				err = ErrNoTape
			}
			return fmt.Errorf("the drive did not get ready: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func (l *Library) online() bool {
	st, err := l.Drive.Status()
	return err == nil && st.Online
}

func (l *Library) driveElem(inv *Inventory) (Element, error) {
	if l.DriveIndex < 0 || l.DriveIndex >= len(inv.Drives) {
		return Element{}, fmt.Errorf("the changer has no drive number %d (it has %d)", l.DriveIndex, len(inv.Drives))
	}
	return inv.Drives[l.DriveIndex], nil
}

// unload takes the tape out of the drive: ejected, and with a changer
// moved back to its slot (or the first empty one).
func (l *Library) unload(inv *Inventory) error {
	if err := l.Drive.Unload(); err != nil && !errors.Is(err, ErrNoTape) {
		return fmt.Errorf("unload: %w", err)
	}
	if l.Changer == nil {
		return nil
	}
	de, err := l.driveElem(inv)
	if err != nil || !de.Full {
		return err
	}
	dst := -1
	for _, s := range inv.Slots {
		if s.Addr == de.Source && !s.Full {
			dst = s.Addr
		}
	}
	if dst < 0 {
		for _, s := range inv.Slots {
			if !s.Full {
				dst = s.Addr
				break
			}
		}
	}
	if dst < 0 {
		return errors.New("no empty slot to put the drive's tape back")
	}
	l.logf("tape: moving the drive's tape back", "barcode", de.Barcode, "to", dst)
	return l.Changer.Move(de.Addr, dst)
}

// load moves the tape at element addr into the drive.
func (l *Library) load(ctx context.Context, inv *Inventory, addr int, barcode string) error {
	de, err := l.driveElem(inv)
	if err != nil {
		return err
	}
	if de.Full {
		if err := l.unload(inv); err != nil {
			return err
		}
	}
	l.logf("tape: loading", "barcode", barcode, "from", addr)
	if err := l.Changer.Move(addr, de.Addr); err != nil {
		return fmt.Errorf("load tape %s: %w", barcode, err)
	}
	return l.waitReady(ctx)
}

// LoadBarcode makes the tape with barcode ready in the drive (from a slot
// or a portal of the changer), unless it is there already.
func (l *Library) LoadBarcode(ctx context.Context, barcode string) error {
	if l.Changer == nil {
		return errors.New("a standalone drive cannot load a tape by barcode")
	}
	inv, err := l.Changer.Inventory()
	if err != nil {
		return fmt.Errorf("changer inventory: %w", err)
	}
	de, err := l.driveElem(inv)
	if err != nil {
		return err
	}
	if de.Full && de.Barcode == barcode {
		return l.waitReady(ctx)
	}
	for _, s := range append(append([]Element{}, inv.Slots...), inv.Portals...) {
		if s.Full && s.Barcode == barcode {
			return l.load(ctx, inv, s.Addr, barcode)
		}
	}
	return fmt.Errorf("no tape with barcode %s in the library", barcode)
}

func isCleaning(barcode string) bool { return strings.HasPrefix(strings.ToUpper(barcode), "CLN") }

// LoadBlank makes a tape ready that may be written as a new tape of a set
// and returns its barcode ("" when not known). The tape is remembered as
// one of the set being written (SetID): it is labelled for it next.
func (l *Library) LoadBlank(ctx context.Context) (string, error) {
	bc, err := l.loadBlank(ctx)
	if err == nil && bc != "" && l.Known != nil && l.SetID != "" {
		l.Known[bc] = KnownTape{SetID: l.SetID, Pool: l.Pool}
	}
	return bc, err
}

// NextTape makes the next tape of a set ready while writing (spanning,
// a NextTapeFunc): the full tape is unloaded first (with a changer put back
// in its slot), so it is never looked at as a blank one, then a blank or
// recyclable one is loaded.
func (l *Library) NextTape(ctx context.Context, _ int) (Drive, string, error) {
	if err := l.UnloadDrive(); err != nil {
		return nil, "", fmt.Errorf("unload the full tape: %w", err)
	}
	bc, err := l.LoadBlank(ctx)
	return l.Drive, bc, err
}

// UnloadDrive takes the tape out of the drive: ejected, and with a changer
// put back in a slot.
func (l *Library) UnloadDrive() error {
	if l.Changer == nil {
		if err := l.Drive.Unload(); err != nil && !errors.Is(err, ErrNoTape) {
			return fmt.Errorf("unload: %w", err)
		}
		return nil
	}
	inv, err := l.Changer.Inventory()
	if err != nil {
		return fmt.Errorf("changer inventory: %w", err)
	}
	return l.unload(inv)
}

func (l *Library) loadBlank(ctx context.Context) (string, error) {
	for round := 0; ; round++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if l.Changer == nil {
			if l.online() && !l.writeProtected() {
				lb, _, err := ReadLabel(l.Drive)
				if l.usableBlank("", lb, err) {
					bc := ""
					if lb != nil {
						bc = lb.Barcode
					}
					return bc, nil
				}
				if err != nil && !errors.Is(err, ErrBlank) && !errors.Is(err, ErrNotLabel) && lb == nil {
					l.logf("tape: label of the loaded tape not readable", "err", err)
				}
				l.logf("tape: the loaded tape is in use, ejecting it")
				if err := l.Drive.Unload(); err != nil && !errors.Is(err, ErrNoTape) {
					return "", err
				}
			}
		} else {
			bc, ok, err := l.blankFromChanger(ctx)
			if err != nil || ok {
				return bc, err
			}
		}
		if err := l.wait(ctx, Want{Reason: WantBlank}); err != nil {
			return "", err
		}
	}
}

func (l *Library) blankFromChanger(ctx context.Context) (string, bool, error) {
	inv, err := l.Changer.Inventory()
	if err != nil {
		return "", false, fmt.Errorf("changer inventory: %w", err)
	}
	de, err := l.driveElem(inv)
	if err != nil {
		return "", false, err
	}
	if de.Full && l.online() && !l.writeProtected() {
		lb, _, err := ReadLabel(l.Drive)
		l.remember(de.Barcode, lb, err)
		if l.usableBlank(de.Barcode, lb, err) {
			return de.Barcode, true, nil
		}
	}
	// Recyclable ones first, then blank ones known, then unknown ones;
	// tapes known to belong to a set and cleaning tapes are left alone.
	var first, second, third []Element
	for _, s := range inv.Slots {
		if !s.Full || isCleaning(s.Barcode) {
			continue
		}
		k, known := l.Known[s.Barcode]
		switch {
		case known && l.ownSet(k.SetID):
			// written by this set
		case known && (l.recyclableLabel(k.UUID, k.SetID) || k.Foreign && l.recyclableUnlabeled(s.Barcode)):
			first = append(first, s)
		case known && k.Blank:
			second = append(second, s)
		case known && s.Barcode != "" && (k.SetID != "" && !l.Abandoned[k.SetID] || k.Foreign || (k.UUID != "" && k.Pool != "" && k.Pool != l.Pool)):
			// in use
		default:
			third = append(third, s)
		}
	}
	for _, s := range append(append(first, second...), third...) {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		inv, err := l.Changer.Inventory()
		if err != nil {
			return "", false, err
		}
		if err := l.load(ctx, inv, s.Addr, s.Barcode); err != nil {
			if IncompatibleMedium(err) {
				// A generation the drive cannot use (an LTO-7 tape in an LTO-5
				// drive): the library refused it, try the next one.
				l.logf("tape: skipped, the drive cannot use it", "barcode", s.Barcode, "err", err)
				continue
			}
			return "", false, err
		}
		if st, serr := l.Drive.Status(); serr == nil && st.WriteProtect {
			// Write-protected, or media this drive can read but not write
			// (e.g. LTO-5 in an LTO-7 drive): try the next one.
			l.logf("tape: skipped, the drive cannot write to it", "barcode", s.Barcode)
			continue
		}
		lb, _, err := ReadLabel(l.Drive)
		l.remember(s.Barcode, lb, err)
		if l.usableBlank(s.Barcode, lb, err) {
			return s.Barcode, true, nil
		}
		l.logf("tape: skipped, not blank or recyclable", "barcode", s.Barcode, "reason", skipReason(lb, err))
	}
	return "", false, nil
}

// LoadTape makes tape w.Seq of set w.SetID ready and returns its verified
// label. key is the set's LabelKey.
func (l *Library) LoadTape(ctx context.Context, w Want, key []byte) (*Label, error) {
	w.Reason = WantTape
	check := func(barcode string) (*Label, bool, error) {
		lb, block, err := ReadLabel(l.Drive)
		l.remember(barcode, lb, err)
		if err != nil {
			return nil, false, nil
		}
		v, err := VerifyLabel(block, key)
		if err != nil {
			if errors.Is(err, ErrLabelMAC) && lb.SetID == w.SetID {
				return nil, false, fmt.Errorf("tape %s claims to be tape %d of set %s but its label does not verify: %w", barcode, lb.Seq, lb.SetID, err)
			}
			return nil, false, nil
		}
		ok := v.SetID == w.SetID && v.Seq == w.Seq && (w.UUID == "" || v.UUID == w.UUID)
		return v, ok, nil
	}
	loadTried := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if l.Changer == nil {
			if !loadTried && !l.online() {
				// A stand-alone drive with an ejected tape in it: load it
				// once (never again after this run ejected a wrong tape).
				loadTried = true
				if ld, ok := l.Drive.(Loader); ok {
					if err := ld.Load(); err == nil {
						l.logf("tape: loaded the tape in the drive")
					}
				}
			}
			loadTried = true
			if l.online() {
				lb, ok, err := check("")
				if err != nil || ok {
					return lb, err
				}
				l.logf("tape: the loaded tape is not the one needed, ejecting it", "want_seq", w.Seq)
				if err := l.Drive.Unload(); err != nil && !errors.Is(err, ErrNoTape) {
					return nil, err
				}
			}
		} else {
			inv, err := l.Changer.Inventory()
			if err != nil {
				return nil, fmt.Errorf("changer inventory: %w", err)
			}
			de, err := l.driveElem(inv)
			if err != nil {
				return nil, err
			}
			if de.Full && l.online() && (w.Barcode == "" || de.Barcode == w.Barcode || de.Barcode == "") {
				lb, ok, err := check(de.Barcode)
				if err != nil || ok {
					return lb, err
				}
			}
			if w.Barcode != "" {
				for _, s := range append(append([]Element{}, inv.Slots...), inv.Portals...) {
					if !s.Full || s.Barcode != w.Barcode {
						continue
					}
					if err := l.load(ctx, inv, s.Addr, s.Barcode); err != nil {
						return nil, err
					}
					lb, ok, err := check(s.Barcode)
					if err != nil || ok {
						return lb, err
					}
					return nil, fmt.Errorf("the tape with barcode %s is not tape %d of set %s", s.Barcode, w.Seq, w.SetID)
				}
			}
		}
		if err := l.wait(ctx, w); err != nil {
			return nil, err
		}
	}
}

// Media is one tape an inventory found.
type Media struct {
	Barcode string
	Slot    int // 1-based slot number, 0 in the drive or a portal
	InDrive bool
	Portal  bool
	Label   *Label
	// Blank: no data; Foreign: data, but no BackupZit label.
	Blank   bool
	Foreign bool
	// LabelErr: the loaded tape's label could not be read.
	LabelErr string
}

// Scan lists the tapes of the library (or the standalone drive) and reads
// the label of the tape in the drive. For tapes in slots the labels are
// what Known remembers.
func (l *Library) Scan() (media []Media, slots int, driveLoaded bool, err error) {
	readDrive := func(barcode string) Media {
		m := Media{Barcode: barcode, InDrive: true}
		lb, _, err := ReadLabel(l.Drive)
		l.remember(barcode, lb, err)
		switch {
		case lb != nil:
			m.Label = lb
			if m.Barcode == "" {
				m.Barcode = lb.Barcode
			}
		case errors.Is(err, ErrBlank):
			m.Blank = true
		case errors.Is(err, ErrNotLabel):
			m.Foreign = true
		case err != nil:
			m.LabelErr = err.Error()
		}
		return m
	}
	if l.Changer == nil {
		if l.online() {
			return []Media{readDrive("")}, 0, true, nil
		}
		return nil, 0, false, nil
	}
	inv, err := l.Changer.Inventory()
	if err != nil {
		return nil, 0, false, fmt.Errorf("changer inventory: %w", err)
	}
	for i, s := range inv.Slots {
		if !s.Full {
			continue
		}
		m := Media{Barcode: s.Barcode, Slot: i + 1}
		if k, ok := l.Known[s.Barcode]; ok && s.Barcode != "" {
			m.Blank, m.Foreign = k.Blank, k.Foreign
			if k.UUID != "" {
				m.Label = &Label{UUID: k.UUID, SetID: k.SetID, Pool: k.Pool, Seq: k.Seq, Barcode: s.Barcode}
			}
		}
		media = append(media, m)
	}
	for _, p := range inv.Portals {
		if p.Full {
			media = append(media, Media{Barcode: p.Barcode, Portal: true})
		}
	}
	if de, err := l.driveElem(inv); err == nil && de.Full {
		driveLoaded = true
		if l.online() {
			media = append(media, readDrive(de.Barcode))
		} else {
			media = append(media, Media{Barcode: de.Barcode, InDrive: true})
		}
	}
	return media, len(inv.Slots), driveLoaded, nil
}

// LabelBlank writes a label without a set (pool and barcode only) on the
// loaded tape. Unless force is set, a tape that holds a BackupZit label of
// a set or other data is refused.
func LabelBlank(d Drive, pool, barcode string, blockSize int, force bool) (*Label, error) {
	if blockSize == 0 {
		blockSize = DefaultBlockSize
	}
	if !force {
		lb, _, err := ReadLabel(d)
		switch {
		case errors.Is(err, ErrBlank):
		case lb != nil && lb.SetID == "":
		case lb != nil:
			return nil, fmt.Errorf("the tape is tape %d of set %s: not labelled again (use force to overwrite it)", lb.Seq, lb.SetID)
		case errors.Is(err, ErrNotLabel):
			return nil, errors.New("the tape holds other data: not labelled (use force to overwrite it)")
		case err != nil:
			return nil, err
		}
	}
	if err := d.SetBlockSize(0); err != nil {
		return nil, err
	}
	if err := d.Rewind(); err != nil {
		return nil, err
	}
	l := &Label{Format: FormatVersion, UUID: NewUUID(), Barcode: barcode, Pool: pool, BlockSize: blockSize, Created: time.Now().UTC()}
	b, err := EncodeLabel(l, nil)
	if err != nil {
		return nil, err
	}
	if err := d.WriteBlock(b); err != nil && !errors.Is(err, ErrEarlyWarning) {
		return nil, fmt.Errorf("write label: %w", err)
	}
	if err := d.WriteFilemarks(1); err != nil && !errors.Is(err, ErrEarlyWarning) {
		return nil, fmt.Errorf("write label filemark: %w", err)
	}
	return l, nil
}

// skipReason says in a few words why a tape was not taken as a blank one.
func skipReason(lb *Label, err error) string {
	switch {
	case lb != nil && lb.SetID != "":
		return "belongs to tape set " + lb.SetID
	case lb != nil && lb.Pool != "":
		return "labelled for pool " + lb.Pool
	case errors.Is(err, ErrNotLabel):
		return "holds data of another program"
	case err != nil:
		return err.Error()
	case lb != nil:
		return "labelled"
	}
	return "unknown"
}

// writeProtected reports a loaded tape the drive cannot write to.
func (l *Library) writeProtected() bool {
	st, err := l.Drive.Status()
	return err == nil && st.WriteProtect
}
