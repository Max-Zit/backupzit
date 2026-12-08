package backend

import (
	"context"
	"time"
)

// ModTimer is implemented by storage that says when an object was last
// written, by its own clock: a share, a disk, an SFTP server. Object stores
// (S3, Azure) do not need it: they refuse requests from a computer whose
// clock is more than about 15 minutes off (ErrClockSkew).
type ModTimer interface {
	ModTime(ctx context.Context, name string) (time.Time, error)
}

// ModTime returns when the storage last saw name written, and false when the
// backend cannot tell or the question failed (the caller then relies on
// what the object says about itself).
func ModTime(ctx context.Context, be Backend, name string) (time.Time, bool) {
	for b := be; b != nil; {
		if m, ok := b.(ModTimer); ok {
			t, err := m.ModTime(ctx, name)
			return t, err == nil && !t.IsZero()
		}
		w, ok := b.(interface{ Unwrap() Backend })
		if !ok {
			break
		}
		b = w.Unwrap()
	}
	return time.Time{}, false
}

func (l *Local) ModTime(_ context.Context, name string) (time.Time, error) {
	_, fi, err := l.object(name)
	if err != nil {
		return time.Time{}, err
	}
	return fi.ModTime(), nil
}

func (s *SMB) ModTime(_ context.Context, name string) (time.Time, error) {
	fi, err := s.share.Stat(s.p(name))
	if err != nil {
		return time.Time{}, smbNotFound(name, err)
	}
	return fi.ModTime(), nil
}

func (s *SFTP) ModTime(_ context.Context, name string) (time.Time, error) {
	fi, err := s.client.Stat(s.p(name))
	if err != nil {
		return time.Time{}, wrapNotFound(name, err)
	}
	return fi.ModTime(), nil
}
