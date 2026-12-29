package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/max-zit/backupzit/internal/update"
)

const defaultSource = "https://github.com/Max-Zit/backupzit/releases/latest/download"

// cmdUpdate installs a newer signed release of this program. Only root on
// this server starts it; neither a console nor an access key can. The
// configuration, the access keys, the certificate and the backups stay as
// they are.
func cmdUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	source := fs.String("source", defaultSource, "release address, or a folder with manifest.json, manifest.json.sig and the package (a server without internet access)")
	check := fs.Bool("check", false, "only tell whether there is a newer version")
	now := fs.Bool("now", false, "do not wait until no client is connected")
	_ = fs.Parse(args)
	if fs.NArg() > 0 {
		return errors.New("usage: backupzit-repo update [--check] [--now] [--source ADDRESS|FOLDER]")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	src := update.Source{Base: *source}
	m, _, _, err := src.Latest(ctx)
	if err != nil {
		return fmt.Errorf("read the release at %s: %w", *source, err)
	}
	if !update.Newer(m.Version, version) {
		// Never back to an older version, also with a valid signature: an
		// old release may have holes that were closed since.
		fmt.Printf("backupzit-repo %s is up to date (the release there is %s)\n", version, m.Version)
		return nil
	}
	fmt.Printf("backupzit-repo %s is installed, %s is available\n", version, m.Version)
	if *check {
		return nil
	}
	if os.Geteuid() != 0 {
		return errors.New("run as root (sudo backupzit-repo update)")
	}
	format, err := installedFormat(ctx)
	if err != nil {
		return err
	}
	f, ok := m.Find("repo", format, runtime.GOARCH)
	if !ok {
		return fmt.Errorf("release %s has no %s package of the repository for %s", m.Version, format, runtime.GOARCH)
	}
	if f.Name != filepath.Base(f.Name) {
		return errors.New("the release names a package with a path")
	}
	// A folder of its own that only root can enter: nobody exchanges the
	// package between the check and the installation.
	dir, err := os.MkdirTemp("/var/tmp", "backupzit-repo-update-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	pkg := filepath.Join(dir, f.Name)
	if err := src.Download(ctx, f, pkg); err != nil {
		return fmt.Errorf("download %s: %w", f.Name, err)
	}
	fmt.Println("signature and checksum are right")

	addr := localAddr(envOr("BACKUPZIT_REPO_LISTEN", ":8500"))
	if !*now {
		if err := waitQuiet(ctx, addr, 10*time.Minute); err != nil {
			return err
		}
	}
	fmt.Printf("installing %s\n", f.Name)
	// From here on neither Ctrl+C nor a lost terminal may end this program: the
	// package manager would lose its output and stop halfway.
	signal.Notify(make(chan os.Signal, 1), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	if err := install(format, pkg); err != nil {
		return fmt.Errorf("install %s: %w", f.Name, err)
	}
	if err := checkUpdated(m.Version, addr); err != nil {
		return err
	}
	fmt.Printf("backupzit-repo %s is running\n", m.Version)
	return nil
}

// installedFormat tells which package manager installed this program.
func installedFormat(ctx context.Context) (string, error) {
	if out, err := exec.CommandContext(ctx, "dpkg-query", "-W", "-f", "${db:Status-Status}", "backupzit-repo").Output(); err == nil && string(out) == "installed" {
		return "deb", nil
	}
	if exec.CommandContext(ctx, "rpm", "-q", "backupzit-repo").Run() == nil {
		return "rpm", nil
	}
	return "", errors.New("backupzit-repo was not installed from its package; install the deb or rpm of the release")
}

// installCommand keeps a changed repo.env without a question.
func installCommand(format, pkg string) []string {
	if format == "rpm" {
		return []string{"rpm", "-U", pkg}
	}
	return []string{"dpkg", "--force-confold", "-i", pkg}
}

func install(format, pkg string) error {
	argv := installCommand(format, pkg)
	cmd := exec.Command(argv[0], argv[1:]...) // #nosec G204 -- fixed programs, the package was checked above
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
	// A process group of its own: Ctrl+C in the terminal does not reach it.
	ownGroup(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w\n%s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// checkUpdated makes sure that the new version is installed and that the
// service answers.
func checkUpdated(want, addr string) error {
	out, err := exec.Command("/usr/bin/backupzit-repo", "version").Output()
	if err != nil {
		return fmt.Errorf("the new version does not start: %w", err)
	}
	if got := strings.TrimSpace(strings.TrimPrefix(string(out), "backupzit-repo ")); got != want {
		return fmt.Errorf("version %s is installed, %s was expected", got, want)
	}
	var lastErr error
	for range 30 {
		if lastErr = answers(addr); lastErr == nil {
			return nil
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("version %s is installed, but the service does not answer on %s (%w); see: journalctl -u backupzit-repo -n 50. The stored backups are not touched by an update", want, addr, lastErr)
}

// answers makes a TLS connection to the service. It sends nothing, so the
// certificate does not matter here.
func answers(addr string) error {
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 5 * time.Second}, Config: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}} // #nosec G402 -- only whether the local service answers
	c, err := d.Dial("tcp", addr)
	if err != nil {
		return err
	}
	return c.Close()
}

// localAddr is where this computer reaches a listen address (":8500").
func localAddr(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return listen
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// waitQuiet waits until no client is connected: a backup keeps its
// connections open. Clients repeat what a restart interrupts, but only for
// a few seconds.
func waitQuiet(ctx context.Context, addr string, limit time.Duration) error {
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	port, err := strconv.Atoi(p)
	if err != nil {
		return err
	}
	end := time.Now().Add(limit)
	said := false
	for {
		n := connections(port)
		if n == 0 {
			return nil
		}
		if !said {
			said = true
			fmt.Printf("clients are connected (connections: %d), probably a backup is running; waiting up to %.0f minutes (Ctrl+C stops, nothing is changed)\n", n, limit.Minutes())
		}
		if time.Now().After(end) {
			return errors.New("clients are still connected; nothing was changed. Run the update again when no backup is running, or with --now")
		}
		select {
		case <-ctx.Done():
			return errors.New("stopped; nothing was changed")
		case <-time.After(5 * time.Second):
		}
	}
}

// connections counts the established connections to a local TCP port.
func connections(port int) int {
	n := 0
	for _, p := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		f, err := os.Open(p) // #nosec G304 -- fixed names
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if establishedOn(sc.Text(), port) {
				n++
			}
		}
		_ = f.Close()
	}
	return n
}

// establishedOn reads one line of /proc/net/tcp: "0: 0100007F:2134 ... 01".
func establishedOn(line string, port int) bool {
	f := strings.Fields(line)
	if len(f) < 4 || f[3] != "01" {
		return false
	}
	_, h, ok := strings.Cut(f[1], ":")
	if !ok || len(h) != 4 {
		return false
	}
	b, err := hex.DecodeString(h)
	return err == nil && int(b[0])<<8|int(b[1]) == port
}
