package agent

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/logfile"
)

// Limits of a log sent to the console (the request holds at most 4 MB).
const (
	maxLogSend    = 2 << 20
	maxUpdateLogs = 3
	maxUpdateLog  = 128 << 10
)

// sendLog sends the end of the agent's log and the newest installer logs of
// updates to the console, for troubleshooting without access to the
// machine.
func (a *Agent) sendLog(ctx context.Context, run api.Run) api.RunResult {
	var b strings.Builder
	host, osName, arch := hostInfo(a.version)
	fmt.Fprintf(&b, "BackupZit agent %s on %s (%s/%s), %s\nConsole: %s\nLog file: %s\n\n", a.version, host, osName, arch,
		time.Now().Format(time.RFC3339), a.client.cfg.ServerURL, a.LogPath)
	if a.LogPath == "" {
		b.WriteString("(this agent writes no log file)\n")
	} else if text, err := logfile.Tail(a.LogPath, logfile.DefaultKeep, maxLogSend); err != nil {
		fmt.Fprintf(&b, "(log file: %v)\n", err)
	} else {
		b.Write(text)
	}
	for _, p := range newestFiles(updateDir(), "*.log", maxUpdateLogs) {
		text, err := installerLogTail(p, maxUpdateLog)
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "\n===== %s =====\n", p)
		b.Write(text)
	}
	err := a.client.post(ctx, fmt.Sprintf("%s%d/log", api.PathRunsPrefix, run.ID), api.AgentLog{Text: b.String()}, nil, true)
	if err != nil {
		return api.RunResult{Status: api.StatusFailed, Message: "send the log: " + err.Error()}
	}
	return api.RunResult{Status: api.StatusSuccess, Message: fmt.Sprintf("Log sent (%d KB)", (b.Len()+1023)/1024)}
}

// newestFiles lists up to n files of dir matching pattern, newest first.
func newestFiles(dir, pattern string, n int) []string {
	paths, _ := filepath.Glob(filepath.Join(dir, pattern))
	type fi struct {
		p string
		t time.Time
	}
	var list []fi
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			list = append(list, fi{p, st.ModTime()})
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].t.After(list[j].t) })
	var out []string
	for i := 0; i < len(list) && i < n; i++ {
		out = append(out, list[i].p)
	}
	return out
}

// installerLogTail returns the end of an installer log (at most max bytes
// of the file) as UTF-8. msiexec writes UTF-16LE with a BOM (#129): the
// encoding is taken from the file's own first bytes, the tail is read at an
// even offset and starts after the first whole UTF-16 newline, so it is
// never off by one byte. Other logs are returned like logfile.Tail does.
func installerLogTail(path string, max int64) ([]byte, error) {
	f, err := os.Open(path) // #nosec G304 -- the agent's own update logs
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var bom [2]byte
	if n, _ := io.ReadFull(f, bom[:]); n < 2 || bom != [2]byte{0xFF, 0xFE} {
		_ = f.Close()
		text, err := logfile.Tail(path, 0, max)
		if err == nil && runtime.GOOS == "windows" {
			text = utf16ToUTF8(text) // UTF-16 written without a BOM
		}
		return text, err
	}
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	off := int64(2)
	cut := false
	if st.Size()-off > max {
		off = st.Size() - max
		off += off & 1 // UTF-16 code units start at even offsets (after the BOM)
		cut = true
	}
	b := make([]byte, st.Size()-off)
	if _, err := f.ReadAt(b, off); err != nil && err != io.EOF {
		return nil, err
	}
	if cut { // drop the partial first line
		for i := 0; i+1 < len(b); i += 2 {
			if b[i] == '\n' && b[i+1] == 0 {
				b = b[i+2:]
				break
			}
		}
	}
	return decodeUTF16LE(b), nil
}

// utf16ToUTF8 converts a little-endian UTF-16 text (with or without BOM,
// also one that starts one byte into a code unit); other text is returned
// as it is.
func utf16ToUTF8(b []byte) []byte {
	switch {
	case len(b) >= 2 && b[0] == 0xFF && b[1] == 0xFE:
		return decodeUTF16LE(b[2:])
	case len(b) >= 4 && b[1] == 0 && b[3] == 0 && b[0] != 0:
		return decodeUTF16LE(b)
	case len(b) >= 5 && b[0] == 0 && b[2] == 0 && b[4] == 0 && b[1] != 0:
		return decodeUTF16LE(b[1:])
	}
	return b
}

// decodeUTF16LE decodes UTF-16LE code units (surrogate pairs included),
// leaving out NUL and carriage returns.
func decodeUTF16LE(b []byte) []byte {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
	}
	var sb strings.Builder
	for _, r := range utf16.Decode(u) {
		if r != 0 && r != '\r' {
			sb.WriteRune(r)
		}
	}
	return []byte(sb.String())
}
