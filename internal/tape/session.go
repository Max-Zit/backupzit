package tape

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// SessionOptions start a copy session on a tape set.
type SessionOptions struct {
	// Root is the tape folder of the agent (DefaultRoot() when empty).
	Root string
	// SetID is the open set to append to; "" starts a new set (a full).
	// FullEvery > 0 starts a new set once the open one has that many
	// sessions.
	SetID     string
	FullEvery int
	Pool      string
	BlockSize int
	// Password is the key of the set's repository (the copy job's); "" on
	// a target without encryption. The labels of such a set have a checksum
	// anyone can compute, as its data are readable by anyone (#124).
	Password  string
	ConsoleID string
	RunID     int64
	Library   *Library
	// Drive is the drive device of the target (SetState.Drive).
	Drive string
	// Buffer is where the data wait to go to tape in larger chunks (#124).
	Buffer BufferOptions
	// Media is what the agent remembers of tapes (saved by the caller).
	Media *MediaState
}

// Session is a copy session in progress.
type Session struct {
	Backend *WriteBackend
	State   *SetState
	// New: the session starts a new set (a full); Note says why a new set
	// was started although a set ID was given.
	New    bool
	Number int
	Note   string
	// DriveCompression: the data are not encrypted and the drive compresses
	// them, so compressing in software is not needed (#124).
	DriveCompression bool
	// MirrorDir is the set's mirror (a repository folder).
	MirrorDir string
	root      string
	media     *MediaState
	key       []byte
}

// StartSession makes the tape ready (new set: a blank one; open set: its
// last tape, or a blank one when that is full) and returns the storage to
// copy into. Run repo.Init (new set) or repo.Open on Session.Backend.
func StartSession(ctx context.Context, o SessionOptions) (*Session, error) {
	if o.Root == "" {
		o.Root = DefaultRoot()
	}
	if o.BlockSize == 0 {
		o.BlockSize = DefaultBlockSize
	}
	if !ValidBlockSize(o.BlockSize) {
		return nil, fmt.Errorf("unsupported tape block size %d", o.BlockSize)
	}
	if o.Library == nil {
		return nil, errors.New("no tape drive")
	}
	if o.Media == nil {
		o.Media = &MediaState{Known: map[string]KnownTape{}}
	}
	s := &Session{root: o.Root, media: o.Media}
	if o.SetID != "" {
		st, err := LoadSetState(o.Root, o.SetID)
		switch {
		case errors.Is(err, os.ErrNotExist):
			s.Note = fmt.Sprintf("this agent has no mirror of tape set %s: a new tape set was started", o.SetID)
		case err != nil:
			return nil, fmt.Errorf("tape set %s: %w", o.SetID, err)
		case o.FullEvery > 0 && st.Sessions >= o.FullEvery:
			s.Note = fmt.Sprintf("tape set %s has %d sessions: a new tape set was started", o.SetID, st.Sessions)
		case st.BlockSize != o.BlockSize:
			s.Note = fmt.Sprintf("tape set %s has blocks of %d bytes, the target now %d: a new tape set was started", o.SetID, st.BlockSize, o.BlockSize)
		default:
			s.State = st
		}
	}
	if s.State == nil {
		s.New = true
		s.State = &SetState{SetID: NewUUID(), Pool: o.Pool, BlockSize: o.BlockSize, Created: time.Now().UTC(), Drive: o.Drive}
	}
	st := s.State
	if st.Drive == "" {
		st.Drive = o.Drive // sets written before the drive was kept
	}
	s.Number = st.Sessions + 1
	s.key = LabelKey(o.Password, st.SetID)
	dir, err := setDir(o.Root, st.SetID)
	if err != nil {
		return nil, err
	}
	s.MirrorDir = filepath.Join(dir, "repo")
	if err := os.MkdirAll(s.MirrorDir, 0o700); err != nil {
		return nil, err
	}
	lib := o.Library
	// The set's own tapes are never blank ones for it, even when an older
	// label of theirs is listed as recyclable (review H2).
	lib.SetID = st.SetID
	cfg := WriterConfig{BlockSize: o.BlockSize, Pool: st.Pool, SetID: st.SetID, ConsoleID: o.ConsoleID, Key: s.key,
		Session: s.Number, RunID: o.RunID, Full: s.New, NextTape: lib.NextTape}
	var w *Writer
	if n := len(st.Tapes); n > 0 && !st.Tapes[n-1].Full {
		last := st.Tapes[n-1]
		lb, err := lib.LoadTape(ctx, Want{SetID: st.SetID, Seq: last.Seq, UUID: last.UUID, Barcode: last.Barcode}, s.key)
		if err != nil {
			return nil, err
		}
		cfg.NextFile = last.NextFile
		s.DriveCompression = driveCompression(lib.Drive, o.Password)
		w, err = AppendWriter(ctx, cfg, lib.Drive, lb)
		if err != nil {
			return nil, err
		}
	} else {
		bc, err := lib.LoadBlank(ctx)
		if err != nil {
			return nil, err
		}
		s.DriveCompression = driveCompression(lib.Drive, o.Password)
		w, err = NewTapeWriter(ctx, cfg, lib.Drive, bc, n+1)
		if err != nil {
			return nil, err
		}
	}
	onTape := map[string]int64{}
	cats, err := LoadCatalogs(o.Root, st.SetID)
	if err != nil {
		w.Abort()
		return nil, err
	}
	for _, c := range cats {
		for _, e := range c.Entries {
			if isPack(e.Name) {
				onTape[e.Name] = e.Size
			}
		}
	}
	s.Backend, err = NewWriteBackend(s.MirrorDir, st.SetID, w, onTape)
	if err != nil {
		w.Abort()
		return nil, err
	}
	s.Backend.buffer = o.Buffer
	return s, nil
}

// driveCompression turns on the compression of the drive for data that are
// not encrypted (encrypted data do not get smaller) and tells whether the
// drive compresses. A drive that cannot is left as it is.
func driveCompression(d Drive, password string) bool {
	c, ok := d.(Compressor)
	return password == "" && ok && c.SetCompression(true) == nil
}

// Commit ends the session: the mirror objects and the trailer go to tape,
// the catalog and the set's state are saved.
func (s *Session) Commit(ctx context.Context) (*Catalog, error) {
	cat, tapes, err := s.Backend.Finish(ctx)
	if err != nil {
		s.Abort(ctx)
		return nil, err
	}
	s.State.mergeTapes(tapes)
	s.State.Sessions = s.Number
	if err := saveCatalog(s.root, cat); err != nil {
		return nil, fmt.Errorf("save the session catalog: %w", err)
	}
	if err := s.State.Save(s.root); err != nil {
		return nil, fmt.Errorf("save the tape set state: %w", err)
	}
	s.remember(tapes)
	return cat, nil
}

// Abort ends a failed session. The tapes it wrote stay in the set's state;
// a new set that never finished a session is abandoned (its tapes count as
// blank for this agent).
func (s *Session) Abort(ctx context.Context) {
	tapes := s.Backend.Abort(ctx)
	if s.New && s.State.Sessions == 0 {
		s.media.Abandoned = append(s.media.Abandoned, s.State.SetID)
		if dir, err := setDir(s.root, s.State.SetID); err == nil {
			_ = os.RemoveAll(dir)
		}
		return
	}
	s.State.mergeTapes(tapes)
	_ = s.State.Save(s.root)
	s.remember(tapes)
}

func (s *Session) remember(tapes []TapeInfo) {
	for _, t := range tapes {
		if t.Barcode != "" && s.media.Known != nil {
			s.media.Known[t.Barcode] = KnownTape{UUID: t.UUID, SetID: s.State.SetID, Pool: s.State.Pool, Seq: t.Seq}
		}
	}
}

// Key returns the set's label key.
func (s *Session) Key() []byte { return s.key }

// OpenSet opens the mirror of a set for a restore: its state, catalogs
// and the mirror folder.
func OpenSet(root, setID string) (*SetState, []*Catalog, string, error) {
	if root == "" {
		root = DefaultRoot()
	}
	st, err := LoadSetState(root, setID)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, "", fmt.Errorf("this agent has no mirror of tape set %s (restore it on the agent that wrote the set)", setID)
	}
	if err != nil {
		return nil, nil, "", err
	}
	cats, err := LoadCatalogs(root, setID)
	if err != nil {
		return nil, nil, "", err
	}
	dir, _ := setDir(root, setID)
	return st, cats, filepath.Join(dir, "repo"), nil
}

// StagingDir returns the staging folder of a restore run.
func StagingDir(root, setID string, runID int64) (string, error) {
	if root == "" {
		root = DefaultRoot()
	}
	dir, err := setDir(root, setID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, fmt.Sprintf("staging-%d", runID)), nil
}
