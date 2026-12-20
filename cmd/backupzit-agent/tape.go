package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/max-zit/backupzit/internal/tape"
)

// cmdTape runs the manual tape commands (lab and testers): status,
// inventory, load, unload, label, scan and selftest. Linux only.
func cmdTape(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: backupzit-agent tape status|inventory|load|unload|label|scan|selftest [options]")
	}
	sub, rest := args[0], args[1:]
	fs := flag.NewFlagSet("tape "+sub, flag.ExitOnError)
	drive := fs.String("drive", "/dev/nst0", "tape drive, non-rewinding device")
	changer := fs.String("changer", "", "SCSI generic device of the medium changer (empty: standalone drive)")
	driveIndex := fs.Int("drive-index", -1, "the drive's number among the changer's drives (-1: by serial number, else 0)")
	slot := fs.Int("slot", 0, "slot number (1-based) for load")
	barcode := fs.String("barcode", "", "barcode (load, label)")
	pool := fs.String("pool", "", "pool name (label)")
	force := fs.Bool("force", false, "label or self-test a tape that holds data")
	blockSize := fs.Int("block-size", tape.DefaultBlockSize, "block size in bytes")
	asJSON := fs.Bool("json", false, "print JSON (inventory)")
	yes := fs.Bool("yes", false, "selftest: really overwrite the loaded tape")
	objects := fs.Int("objects", 4, "selftest: objects per session")
	objectMiB := fs.Int("object-mib", 8, "selftest: size of each object in MiB")
	_ = fs.Parse(rest)

	d, err := tape.OpenDrive(*drive)
	if err != nil {
		return err
	}
	defer d.Close()
	var c tape.Changer
	if *changer != "" {
		if c, err = tape.OpenChanger(*changer); err != nil {
			return err
		}
		defer c.Close()
	}
	lib := &tape.Library{Drive: d, Changer: c, DriveIndex: max(*driveIndex, 0), Known: map[string]tape.KnownTape{},
		Log: func(msg string, a ...any) { fmt.Println(append([]any{msg}, a...)...) }}
	serial := ""
	if s, ok := d.(tape.Serialer); ok {
		serial, _ = s.SerialNumber()
	}
	if c != nil && *driveIndex < 0 {
		if inv, err := c.Inventory(); err == nil {
			if i := tape.DriveIndexBySerial(inv, serial); i >= 0 {
				lib.DriveIndex = i
			}
		}
	}

	switch sub {
	case "status":
		st, err := d.Status()
		if err != nil {
			return err
		}
		fmt.Printf("Drive %s  serial %q\n", *drive, serial)
		fmt.Printf("  online %v  write-protected %v  BOT %v  EOD %v  early warning/EOM %v  door open %v\n",
			st.Online, st.WriteProtect, st.BOT, st.EOD, st.EOM, st.DoorOpen)
		fmt.Printf("  block size %d (0 = variable)  density %#x  file %d  block %d\n", st.BlockSize, st.Density, st.File, st.Block)
		return nil
	case "inventory":
		return tapeInventoryCmd(lib, serial, *asJSON)
	case "load":
		if c == nil {
			// No changer: a stand-alone drive loads the tape that sits in it.
			ld, ok := d.(tape.Loader)
			if !ok {
				return errors.New("this drive cannot load a tape by itself: insert the tape, or use --changer")
			}
			if err := ld.Load(); err != nil {
				return fmt.Errorf("load the tape in the drive: %w", err)
			}
			fmt.Println("Loaded the tape in the drive.")
			return nil
		}
		if *barcode != "" {
			return lib.LoadBarcode(ctx, *barcode)
		}
		inv, err := c.Inventory()
		if err != nil {
			return err
		}
		if *slot < 1 || *slot > len(inv.Slots) {
			return fmt.Errorf("--slot must be 1 to %d", len(inv.Slots))
		}
		if !inv.Slots[*slot-1].Full {
			return fmt.Errorf("slot %d is empty", *slot)
		}
		return lib.LoadBarcode(ctx, inv.Slots[*slot-1].Barcode)
	case "unload":
		if err := d.Unload(); err != nil && !errors.Is(err, tape.ErrNoTape) {
			return err
		}
		if c == nil {
			return nil
		}
		inv, err := c.Inventory()
		if err != nil {
			return err
		}
		if lib.DriveIndex >= len(inv.Drives) {
			return errors.New("no such drive in the changer")
		}
		de := inv.Drives[lib.DriveIndex]
		if !de.Full {
			return nil
		}
		for _, s := range inv.Slots {
			if !s.Full && (s.Addr == de.Source || de.Source < 0) {
				return c.Move(de.Addr, s.Addr)
			}
		}
		for _, s := range inv.Slots {
			if !s.Full {
				return c.Move(de.Addr, s.Addr)
			}
		}
		return errors.New("no empty slot")
	case "label":
		if c != nil && *barcode != "" {
			if err := lib.LoadBarcode(ctx, *barcode); err != nil {
				return err
			}
		}
		l, err := tape.LabelBlank(d, *pool, *barcode, *blockSize, *force)
		if err != nil {
			return err
		}
		fmt.Printf("Labelled: uuid %s pool %q barcode %q block size %d\n", l.UUID, l.Pool, l.Barcode, l.BlockSize)
		return nil
	case "scan":
		return tapeScanCmd(ctx, d)
	case "selftest":
		if !*yes {
			return errors.New("selftest overwrites the loaded tape: add --yes")
		}
		if !*force {
			lb, _, err := tape.ReadLabel(d)
			switch {
			case errors.Is(err, tape.ErrBlank):
			case lb != nil && lb.SetID == "":
			default:
				return errors.New("the loaded tape holds data or belongs to a tape set: add --force to overwrite it")
			}
		}
		rep, err := tape.SelfTest(ctx, d, tape.SelfTestOptions{BlockSize: *blockSize, Objects: *objects, ObjectSize: *objectMiB << 20,
			Log: func(msg string, a ...any) { fmt.Println(append([]any{msg}, a...)...) }})
		if err != nil {
			return fmt.Errorf("SELFTEST FAILED: %w", err)
		}
		fmt.Printf("SELFTEST OK: %d records, %d MiB written in %.1f s (%.1f MB/s), read back and verified in %.1f s; drive serial %q, density %#x\n",
			rep.Records, rep.Written>>20, rep.WriteSeconds, float64(rep.Written)/max(rep.WriteSeconds, 0.001)/1e6, rep.ReadSeconds, rep.Serial, rep.Density)
		return nil
	}
	return fmt.Errorf("unknown tape command %q", sub)
}

func tapeInventoryCmd(lib *tape.Library, serial string, asJSON bool) error {
	type out struct {
		DriveSerial string          `json:"drive_serial,omitempty"`
		DriveIndex  int             `json:"drive_index"`
		Inventory   *tape.Inventory `json:"changer,omitempty"`
		Media       []tape.Media    `json:"media"`
		Errors      []string        `json:"errors,omitempty"`
	}
	o := out{DriveSerial: serial, DriveIndex: lib.DriveIndex}
	if lib.Changer != nil {
		inv, err := lib.Changer.Inventory()
		if err != nil {
			return err
		}
		o.Inventory = inv
	}
	media, _, _, err := lib.Scan()
	if err != nil {
		o.Errors = append(o.Errors, err.Error())
	}
	o.Media = media
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(o)
	}
	fmt.Printf("Drive serial %q, changer drive number %d\n", serial, lib.DriveIndex)
	if inv := o.Inventory; inv != nil {
		fmt.Printf("Changer: %d slots, %d drives, %d import/export\n", len(inv.Slots), len(inv.Drives), len(inv.Portals))
		for i, e := range inv.Drives {
			fmt.Printf("  drive %d (element %d): full %v barcode %q id %q\n", i, e.Addr, e.Full, e.Barcode, e.Ident)
		}
		for i, e := range inv.Slots {
			if e.Full {
				fmt.Printf("  slot %d (element %d): %s\n", i+1, e.Addr, e.Barcode)
			} else {
				fmt.Printf("  slot %d (element %d): empty\n", i+1, e.Addr)
			}
		}
		for i, e := range inv.Portals {
			fmt.Printf("  import/export %d (element %d): full %v %s\n", i+1, e.Addr, e.Full, e.Barcode)
		}
	}
	for _, m := range media {
		if !m.InDrive {
			continue
		}
		switch {
		case m.Label != nil:
			fmt.Printf("Loaded tape %q: BackupZit label, uuid %s, pool %q, set %q, tape %d of the set, block size %d\n",
				m.Barcode, m.Label.UUID, m.Label.Pool, m.Label.SetID, m.Label.Seq, m.Label.BlockSize)
		case m.Blank:
			fmt.Printf("Loaded tape %q: blank\n", m.Barcode)
		case m.Foreign:
			fmt.Printf("Loaded tape %q: holds other data (no BackupZit label)\n", m.Barcode)
		default:
			fmt.Printf("Loaded tape %q: label not readable: %s\n", m.Barcode, m.LabelErr)
		}
	}
	if len(o.Errors) > 0 {
		fmt.Println("Errors:", strings.Join(o.Errors, "; "))
	}
	return nil
}

func tapeScanCmd(ctx context.Context, d tape.Drive) error {
	l, _, err := tape.ReadLabel(d)
	if err != nil {
		return err
	}
	fmt.Printf("Label: uuid %s pool %q set %q tape %d block size %d created %s\n", l.UUID, l.Pool, l.SetID, l.Seq, l.BlockSize, l.Created.Format("2006-01-02 15:04"))
	r := tape.NewReader(d, l)
	for file := 1; ; file++ {
		records, bytes := 0, int64(0)
		var head string
		trailer := false
		err := r.ScanFile(ctx, file, nil, func(rec *tape.ScannedRecord) error {
			switch rec.Header.Kind {
			case tape.KindSession:
				s := rec.Header.Session
				head = fmt.Sprintf("session %d of set %s, run %d, %s", s.Session, s.SetID, s.RunID, s.Time.Format("2006-01-02 15:04"))
				if s.Continues != nil {
					head += fmt.Sprintf(", continued from tape %d", s.Continues.Seq)
				}
			case tape.KindObject:
				records++
				bytes += rec.Entry.Length
			case tape.KindTrailer:
				trailer = true
			}
			return nil
		})
		if errors.Is(err, tape.ErrBlank) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("tape file %d: %w", file, err)
		}
		fmt.Printf("File %d: %s: %d records, %d MiB, trailer %v\n", file, head, records, bytes>>20, trailer)
	}
}
