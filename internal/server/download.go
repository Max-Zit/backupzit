package server

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/imaging"
)

// Downloads from backups (files, disk images, VM disks) share these rules:
//   - the Restore permission is needed, the same as for restoring on an agent;
//   - every download is in the audit log with the paths that left the backup;
//   - names inside a ZIP are relative and cleaned, whatever the backup holds,
//     so a crafted name cannot write outside the folder it is unpacked to;
//   - an error after the first byte aborts the response, so a cut download
//     fails in the browser instead of looking complete.

// setAttachment sets the headers of a download. The name is encoded as in
// RFC 6266/2231, so Japanese, Cyrillic or German names arrive intact.
func setAttachment(w http.ResponseWriter, name, contentType string, size int64) {
	cd := mime.FormatMediaType("attachment", map[string]string{"filename": name})
	if cd == "" {
		cd = "attachment; filename=download"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", cd)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
}

// zipEntryName turns a path below the browsed folder into a safe ZIP entry
// name: forward slashes, no leading slash, no "." or ".." parts, no
// control characters, and no ':' in any part: a Linux folder named "C:"
// would make "C:/Windows/…" an absolute path when the ZIP is unpacked on
// Windows (T1 pentest), and "a.txt:x" would write an NTFS alternate data
// stream of a.txt (0.78 S5). Each ':' becomes '_'.
func zipEntryName(rel string) string {
	rel = strings.ReplaceAll(rel, `\`, "/")
	var parts []string
	for _, s := range strings.Split(rel, "/") {
		s = strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f {
				return -1
			}
			if r == ':' {
				return '_'
			}
			return r
		}, s)
		switch s {
		case "", ".", "..":
			continue
		}
		parts = append(parts, s)
	}
	if len(parts) == 0 {
		return "file"
	}
	return strings.Join(parts, "/")
}

// auditPaths lists the downloaded paths for the audit log: the first 20
// (each cut to 200 characters), then how many more.
func auditPaths(sel []string) string {
	const maxPaths, maxLen = 20, 200
	var b strings.Builder
	for i, p := range sel {
		if i == maxPaths {
			fmt.Fprintf(&b, " +%d more", len(sel)-maxPaths)
			break
		}
		if i > 0 {
			b.WriteString(", ")
		}
		if r := []rune(p); len(r) > maxLen {
			p = string(r[:maxLen]) + "…"
		}
		b.WriteString(strconv.Quote(p))
	}
	return b.String()
}

// confirmDownload makes the user confirm with the password or the current
// two-factor code (single sign-on users: a sign-in less than 10 minutes
// ago) before files of a disk image, a VM disk, a system backup or the
// containers of a VM backup are downloaded: a stolen session alone must
// not carry decrypted system files (registry hives, NTDS.dit, /etc/shadow)
// of any machine out of the backups, just as it cannot show a recovery
// key (0.72 review, step-up asymmetry; 0.73 review M1). Downloads from
// file backups stay without it: restore operators fetch single files all
// day. A confirmation is remembered for the session for downloadGrace, so
// several downloads in a row need one code (0.73 review L1): inside that
// window nothing is checked, so a code already used in this 30-second step
// is no failed sign-in. The window covers downloads only, no other
// confirmation. The REST API has no downloads. An empty field is not
// counted as a failed sign-in, a wrong one is (confirmAdmin).
func (s *Server) confirmDownload(r *http.Request) error {
	if s.downloadConfirmed(r) {
		return nil
	}
	if err := s.confirmAdmin(r); err != nil {
		return err
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		if _, err := s.store.db.Exec(r.Context(), `UPDATE sessions SET download_ok_until=now() + make_interval(secs => $2) WHERE token_hash=$1`,
			hashToken(c.Value), downloadGrace.Seconds()); err != nil {
			s.log.Warn("remember download confirmation", "err", err)
		}
	}
	return nil
}

// downloadGrace is how long a confirmed download lets further downloads
// of the same session go without a new confirmation.
const downloadGrace = 5 * time.Minute

// downloadConfirmed reports whether the request's session confirmed a
// download less than downloadGrace ago.
func (s *Server) downloadConfirmed(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	var ok bool
	err = s.store.db.QueryRow(r.Context(), `SELECT COALESCE(download_ok_until > now(), false) FROM sessions WHERE token_hash=$1`,
		hashToken(c.Value)).Scan(&ok)
	return err == nil && ok
}

// fileDownloadStepUp reports whether files downloaded from the file
// browser of a run need confirmDownload: a system backup holds a whole
// machine, a VM backup's containers their whole root file systems (0.73
// review M1), and so do copies of them (#167). Files of ordinary file
// backups do not. A copy nobody knows the source of any more may be one of a
// system backup and counts as that.
func (s *Server) fileDownloadStepUp(ctx context.Context, run Run) bool {
	return run.Kind == api.KindSystemBackup || containerFiles(run) || s.store.copyOfSystem(ctx, run) || s.store.copyUnclear(ctx, run)
}

// confirmSystemFiles makes the user confirm before files of run are
// downloaded or restored into a folder, when it holds a whole machine: files
// restored into the folder of an ordinary files job could be downloaded from
// its next backup.
func (s *Server) confirmSystemFiles(r *http.Request, run Run) error {
	if !s.fileDownloadStepUp(r.Context(), run) {
		return nil
	}
	return s.confirmDownload(r)
}

// abortDownload ends a response whose body has started: the connection is
// closed without finishing it, so the browser reports a failed download.
func (s *Server) abortDownload(what string, err error) {
	s.log.Warn("download aborted", "what", what, "err", err)
	panic(http.ErrAbortHandler)
}

// handleImageDownload sends ticked files and folders of a disk image
// partition (NTFS) to the browser: one file as is, several as a ZIP.
func (s *Server) handleImageDownload(w http.ResponseWriter, r *http.Request, _ string) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	part, _ := strconv.Atoi(r.FormValue("part"))
	dir := imaging.CleanPath(r.FormValue("path"))
	back := fmt.Sprintf("/runs/%d/browse?", id) + url.Values{"part": {strconv.Itoa(part)}, "path": {dir}}.Encode()
	run, err := s.store.GetRun(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		s.serverError(w, err)
		return
	}
	sel := r.Form["sel"]
	if len(sel) == 0 {
		redirectErr(w, r, back, errors.New("tick the files and folders to download"))
		return
	}
	if slices.ContainsFunc(sel, fsutil.IsAgentConfigVolumePath) {
		redirectErr(w, r, back, errAgentConfig)
		return
	}
	if err := s.confirmDownload(r); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	v, _, err := s.imageVolume(r.Context(), run, part)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	// Find every ticked entry before anything is sent: a read error must
	// show as a message, not as a broken download. By the names the volume
	// lists: a short (8.3) name must not get past the agent configuration
	// check (X2).
	entries := make([]imaging.Entry, 0, len(sel))
	// The console's secrets: administrators only, like the file browser
	// (0.75 review S2); a ZIP of a folder leaves them out.
	// The system PostgreSQL only in a volume of the console's host (F1).
	consoleConfigOK, consoleSet := mayGetConsoleConfig(r), consoleOnlySecrets
	if !consoleConfigOK {
		consoleSet = volumeConsoleSecrets(v)
	}
	for _, sp := range sel {
		rp, err := v.RealPath(sp)
		if err != nil {
			redirectErr(w, r, back, err)
			return
		}
		if fsutil.IsAgentConfigVolumePath(rp) {
			redirectErr(w, r, back, errAgentConfig)
			return
		}
		if !consoleConfigOK && consoleSet.isVolumePath(rp) {
			redirectErr(w, r, back, errConsoleConfig)
			return
		}
		e, err := v.Stat(rp)
		if err != nil {
			redirectErr(w, r, back, err)
			return
		}
		entries = append(entries, e)
	}
	s.audit(r, "restore.download", "%d paths from image backup #%d (partition %d): %s", len(sel), run.ID, part, auditPaths(sel))
	if len(entries) == 1 && !entries[0].IsDir {
		rd, size, err := v.ReadFile(entries[0].Path)
		if err != nil {
			redirectErr(w, r, back, err)
			return
		}
		setAttachment(w, entries[0].Name, "application/octet-stream", size)
		if _, err := io.Copy(w, rd); err != nil {
			s.abortDownload("image file", err)
		}
		return
	}
	setAttachment(w, fmt.Sprintf("image%d-%s.zip", run.ID, time.Now().Format("20060102-1504")), "application/zip", -1)
	zw := zip.NewWriter(w)
	// Bounded like the restore walks (P6): a damaged or crafted NTFS can nest
	// folders without end or contain a folder in itself.
	seen := imaging.Visited{}
	var missing []string
	var add func(e imaging.Entry, depth int) error
	add = func(e imaging.Entry, depth int) error {
		if err := r.Context().Err(); err != nil {
			return err
		}
		if depth > imaging.MaxDepth {
			return fmt.Errorf("%s: more than %d folders deep (damaged file system?)", e.Path, imaging.MaxDepth)
		}
		rel := zipEntryName(strings.TrimPrefix(e.Path, dir))
		if e.IsDir {
			if !seen.Enter(e.ID) {
				return nil
			}
			children, err := v.List(e.Path)
			if err != nil {
				return err
			}
			if len(children) == 0 {
				_, _ = zw.CreateHeader(&zip.FileHeader{Name: rel + "/", Modified: e.ModTime})
			}
			for _, ch := range children {
				if err := add(ch, depth+1); err != nil {
					return err
				}
			}
			return nil
		}
		if fsutil.IsAgentConfigVolumePath(e.Path) {
			return nil // left out of a folder (X2)
		}
		if !consoleConfigOK && consoleSet.isVolumePath(e.Path) {
			return nil // administrators only
		}
		rd, size, err := v.ReadFile(e.Path)
		if errors.Is(err, imaging.ErrContentElsewhere) {
			missing = append(missing, e.Path+": "+err.Error())
			return nil
		}
		if err != nil {
			return err
		}
		zf, err := zw.CreateHeader(&zip.FileHeader{Name: rel, Method: zip.Deflate, Modified: e.ModTime})
		if err != nil {
			return err
		}
		return copyWhole(zf, rd, size)
	}
	for _, e := range entries {
		seen = imaging.Visited{}
		if err := add(e, 0); err != nil {
			s.abortDownload("image archive", err)
		}
	}
	if err := errors.Join(noteMissing(zw, missing), zw.Close()); err != nil {
		s.abortDownload("image archive", err)
	}
}

// copyWhole copies a file into an archive; one that ends early is an error.
func copyWhole(w io.Writer, rd io.Reader, size int64) error {
	n, err := io.Copy(w, rd)
	if err == nil && n != size {
		err = fmt.Errorf("read %d of %d bytes", n, size)
	}
	return err
}

// noteMissing tells in the archive itself what files are not in it: the
// browser shows no message with a download.
func noteMissing(zw *zip.Writer, missing []string) error {
	if len(missing) == 0 {
		return nil
	}
	f, err := zw.CreateHeader(&zip.FileHeader{Name: "NOT IN THIS ARCHIVE.txt", Method: zip.Deflate, Modified: time.Now()})
	if err != nil {
		return err
	}
	_, err = io.WriteString(f, "These files could not be read from the backup:\r\n\r\n"+strings.Join(missing, "\r\n")+"\r\n")
	return err
}
