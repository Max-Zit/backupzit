package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/recovery"
	"github.com/max-zit/backupzit/internal/uilang"
)

// recoveryConfig is read from \backupzit\recovery.json on the boot medium
// (USB/ISO), so recovery media can connect without typing. On another drive
// it is used after a question (chooseRecoveryConfig).
type recoveryConfig struct {
	Server      string `json:"server"`
	Token       string `json:"token"`
	Fingerprint string `json:"fingerprint"`
}

// recoveryFile is a recovery.json that was found: where, and whether it is
// on the medium this computer was started from.
type recoveryFile struct {
	path   string
	onBoot bool
	cfg    recoveryConfig
}

// findRecoveryConfigs returns the settings found, those of the boot medium
// first.
func findRecoveryConfigs() []recoveryFile {
	var candidates []string
	if runtime.GOOS == "windows" {
		for d := 'C'; d <= 'Z'; d++ {
			candidates = append(candidates, string(d)+`:\backupzit\recovery.json`)
		}
	} else {
		// The Linux recovery ISO (live medium) and other mounted media;
		// bz-recovery-start copies those of other disks below /mnt.
		for _, pat := range []string{"/run/live/medium/backupzit/recovery.json", "/mnt/*/backupzit/recovery.json",
			"/media/*/backupzit/recovery.json", "/media/*/*/backupzit/recovery.json"} {
			m, _ := filepath.Glob(pat)
			candidates = append(candidates, m...)
		}
	}
	return readRecoveryConfigs(candidates, recovery.OnBootMedium)
}

func readRecoveryConfigs(paths []string, onBoot func(string) bool) []recoveryFile {
	var boot, other []recoveryFile
	for _, p := range paths {
		c, ok := readRecoveryConfig(p)
		if !ok {
			continue
		}
		if onBoot(p) {
			boot = append(boot, recoveryFile{p, true, c})
		} else {
			other = append(other, recoveryFile{p, false, c})
		}
	}
	return append(boot, other...)
}

// readRecoveryConfig reads one recovery.json. The file may be anybody's: it
// is small, and what is shown of it has no control characters, which could
// hide or change the question on the screen.
func readRecoveryConfig(p string) (recoveryConfig, bool) {
	var c recoveryConfig
	if st, err := os.Lstat(p); err != nil || !st.Mode().IsRegular() || st.Size() > 64<<10 {
		return c, false
	}
	b, err := os.ReadFile(p) // #nosec G304 -- the fixed name on the drives of this computer
	if err != nil || json.Unmarshal(b, &c) != nil || c.Server == "" {
		return c, false
	}
	for _, s := range []string{c.Server, c.Token, c.Fingerprint} {
		if len(s) > 512 || strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) {
			return c, false
		}
	}
	return c, true
}

// chooseRecoveryConfig returns the settings to connect with. Those of the
// boot medium are used as they are. Any user of a computer can put a file
// on its disks, and the console named there gets full control of this
// computer: settings from anywhere else are used only after a yes.
func chooseRecoveryConfig(in *bufio.Reader, files []recoveryFile) (recoveryConfig, bool) {
	for _, f := range files {
		if f.onBoot {
			fmt.Println(tf("Einstellungen aus %s", "using settings from %s", f.path))
			return f.cfg, true
		}
		fmt.Println(tf("Diese Einstellungen liegen nicht auf dem Medium, von dem dieser Computer gestartet wurde: %s",
			"These settings are not on the medium this computer was started from: %s", f.path))
		fmt.Println("  " + f.cfg.Server)
		if f.cfg.Fingerprint != "" {
			fmt.Println("  " + f.cfg.Fingerprint)
		}
		if a, _ := prompt(in, tf("Nur verwenden, wenn das Ihre BackupZit-Konsole ist. Damit verbinden? [%s/N]: ",
			"Use them only if this is your BackupZit console. Connect to it? [%s/N]: ", yesLetter())); confirmed(a) {
			return f.cfg, true
		}
	}
	return recoveryConfig{}, false
}

// prompt asks q and reads one line. At the end of the input (stdin
// closed) it returns an error, so the questions do not repeat forever.
func prompt(in *bufio.Reader, q string) (string, error) {
	fmt.Print(q)
	s, err := in.ReadString('\n')
	if err != nil && s == "" {
		fmt.Println()
		return "", fmt.Errorf("%s: %w", t("keine Eingabe", "no input"), err)
	}
	return strings.TrimSpace(s), nil
}

// recoveryLang is the language of the console mode, picked as the recovery
// program picks its own (uilang.Detect): arg is --lang, which the program
// passes on when it opens the console mode; env is BACKUPZIT_LANG, which
// startnet.cmd sets before it starts the console mode without --lang.
func recoveryLang(arg, env string, system func() string) string {
	return uilang.Detect([]string{"--lang=" + arg}, env, system)
}

// confirmed tells whether answer a says yes: "y" or "yes" in every
// language (a keyboard with Latin letters can always answer), and the
// language's own letter and word. Anything else, an empty answer too, is
// no: the fingerprint is then not trusted (#95).
func confirmed(a string) bool {
	a = strings.ToLower(strings.TrimSpace(a))
	return a != "" && (a == "y" || a == "yes" || a == strings.ToLower(yesLetter()) || a == strings.ToLower(t("ja", "yes")))
}

// yesLetter is the answer yes in one letter, as the question shows it.
func yesLetter() string { return t("j", "y") }

// waitingText says that the agent is connected and ready.
func waitingText() string {
	return t("Warte auf eine Wiederherstellung aus der Konsole. Dieses Fenster offen lassen.",
		"Waiting for a restore started from the console. Keep this window open.")
}

// cmdRecovery runs a temporary agent from recovery media (WinPE). It
// connects to the server, reports the local disks and executes restore
// runs until the machine is rebooted. Its texts are in the language of the
// recovery program; the log lines of the agent stay English, as in every
// agent log.
func cmdRecovery(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("recovery", flag.ExitOnError)
	c := recoveryConfig{}
	fs.StringVar(&c.Server, "server", "", "server URL")
	fs.StringVar(&c.Token, "token", "", "recovery/enrollment token")
	fs.StringVar(&c.Fingerprint, "fingerprint", "", "server certificate fingerprint")
	langFlag := fs.String("lang", "", "language of the texts, e.g. de (default: "+uilang.Env+", then the display language)")
	_ = fs.Parse(args)
	lang = recoveryLang(*langFlag, os.Getenv(uilang.Env), uilang.System)

	fmt.Println("==============================================")
	fmt.Println(tf(" BackupZit-Wiederherstellungsumgebung  %s", " BackupZit recovery environment  %s", version))
	fmt.Println("==============================================")
	in := bufio.NewReader(os.Stdin)
	if c.Server == "" {
		if fc, ok := chooseRecoveryConfig(in, findRecoveryConfigs()); ok {
			c = fc
		}
	}
	for c.Server == "" {
		s, err := prompt(in, t("Serveradresse (z. B. https://192.168.1.10:8443): ", "Server address (e.g. https://192.168.1.10:8443): "))
		if err != nil {
			return err
		}
		c.Server = s
	}
	if !strings.HasPrefix(c.Server, "https://") {
		c.Server = "https://" + c.Server
	}
	for c.Token == "" {
		s, err := prompt(in, t("Wiederherstellungscode (Konsole > Wiederherstellung): ", "Recovery code (Console > Recovery): "))
		if err != nil {
			return err
		}
		c.Token = s
	}
	if c.Fingerprint == "" {
		fp, err := agent.FetchFingerprint(ctx, c.Server)
		if err != nil {
			return fmt.Errorf("%s: %w", tf("%s ist nicht erreichbar", "cannot reach %s", c.Server), err)
		}
		fmt.Println(t("Der Server hat diesen Zertifikat-Fingerabdruck vorgelegt:", "The server presented this certificate fingerprint:"))
		fmt.Println("  " + fp)
		if a, _ := prompt(in, tf("Stimmt er mit dem Fingerabdruck in der Konsole überein? [%s/N]: ", "Does it match the fingerprint shown in the console? [%s/N]: ", yesLetter())); !confirmed(a) {
			return errors.New(t("Fingerabdruck nicht bestätigt", "fingerprint not confirmed"))
		}
		c.Fingerprint = fp
	}

	var cfg *agent.Config
	var err error
	for attempt := 1; ; attempt++ {
		cfg, err = agent.EnrollRecovery(ctx, c.Server, c.Token, c.Fingerprint, version)
		if err == nil {
			break
		}
		fmt.Println(tf("Verbindung zu %s fehlgeschlagen: %v", "connecting to %s failed: %v", c.Server, err))
		if attempt >= 30 || strings.Contains(err.Error(), "token") || strings.Contains(err.Error(), "fingerprint") {
			return err
		}
		time.Sleep(5 * time.Second) // network may still be starting
	}
	host, _ := os.Hostname()
	fmt.Println(tf("verbunden mit %s als %s", "connected to %s as %s", c.Server, host))
	fmt.Println()
	if disks, err := imaging.ListDisks(); err == nil {
		fmt.Println(t("Lokale Disks:", "Local disks:"))
		for _, d := range disks {
			fmt.Println(tf("  Disk %d: %s, %s, %d Partitionen", "  Disk %d: %s, %s, %d partitions", d.Number, d.Model, humanBytes(d.Size), len(d.Partitions)))
		}
	}
	fmt.Println()
	fmt.Println(waitingText())

	a := agent.New(cfg, slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})), version)
	a.VSS = false
	a.Recovery = true
	a.InventoryInterval = time.Minute
	a.Run(ctx)
	return nil
}
