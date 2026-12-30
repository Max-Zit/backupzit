package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/kardianos/service"
	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/leftover"
	"github.com/max-zit/backupzit/internal/logfile"
	"github.com/max-zit/backupzit/internal/trayhide"
)

const serviceName = "backupzit-agent"

func cmdEnroll(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("enroll", flag.ExitOnError)
	server := fs.String("server", "", "management server URL, e.g. https://backup.example.com:8443")
	token := fs.String("token", "", "enrollment token from the console")
	fp := fs.String("fingerprint", "", "server certificate fingerprint SHA256:... from the console")
	cfgPath := fs.String("config", agent.DefaultConfigPath(), "agent configuration file")
	force := fs.Bool("force", false, "replace an existing enrollment")
	ifNot := fs.Bool("if-not-enrolled", false, "do nothing if the agent is already enrolled (used by installers)")
	replaceRemoved := fs.Bool("replace-removed", false, "with --if-not-enrolled: enroll again when the console says that it no longer knows this computer (used by the installation scripts)")
	code := fs.String("code", "", "enrollment code from the console (BZ1-...), instead of --server/--token/--fingerprint; - reads it from the input")
	pending := fs.Bool("pending-ok", false, "if the console cannot be reached now, keep the code and let the service retry (used by installers)")
	keep := fs.Bool("keep-enrolled", false, "do nothing if the agent is enrolled or waits to enroll, whatever console the code is for (used by installer repairs)")
	_ = fs.Parse(args)
	if *code == "-" {
		c, err := readEnrollCode(os.Stdin)
		if err != nil {
			return err
		}
		*code = c
	}
	if *code != "" {
		s, t, f, err := api.DecodeEnrollCode(*code)
		if err != nil {
			return err
		}
		*server, *token, *fp = s, t, f
	}
	if *server == "" || *token == "" || *fp == "" {
		fs.Usage()
		return errors.New("--code, or --server, --token and --fingerprint are required")
	}
	// Before anything in the configuration folder is read or written (the
	// installer runs this as SYSTEM): not the agent's own folder → set
	// aside unread (HIGH 6).
	if aside, err := agent.TrustConfigDir(*cfgPath); err != nil {
		return err
	} else if aside != "" {
		fmt.Printf("%s was not the agent's own folder (made by another user, or a link); it was set aside unread as %s\n", filepath.Dir(*cfgPath), aside)
	}
	if *keep && !*force {
		if why := keptEnrollment(*cfgPath); why != "" {
			fmt.Println(why)
			return nil
		}
	}
	if old, err := agent.LoadConfig(*cfgPath); err == nil && !*force {
		switch {
		case *ifNot && *replaceRemoved && old.Fingerprint == *fp && agent.UnknownToConsole(ctx, old):
			// Removed in the console: kept, the enrollment would never work.
			fmt.Println("the console no longer knows this computer; enrolling again")
		case *ifNot && old.Fingerprint == *fp:
			// A reinstall or upgrade with the same code (GPO, RMM) keeps
			// the enrollment instead of adding the machine again.
			fmt.Println("agent is already enrolled with this console, keeping existing enrollment")
			return nil
		case *ifNot:
			// The code is for another console: the administrator moves the
			// machine, so the new code wins.
			fmt.Printf("agent was enrolled with %s; enrolling with %s\n", old.ServerURL, *server)
		default:
			return fmt.Errorf("agent is already enrolled (%s); use --force to enroll again", *cfgPath)
		}
	}
	// Run without root, the agent enrolls in user mode (#161): the console
	// knows from the start which jobs it can run.
	agent.SetUserMode(agent.RunsWithoutRoot())
	cfg, err := agent.Enroll(ctx, *server, *token, *fp, version)
	if err != nil {
		// Installers run enroll without a console; keep the reason on disk.
		_ = os.MkdirAll(filepath.Dir(*cfgPath), 0o700)
		if f, ferr := os.OpenFile(filepath.Join(filepath.Dir(*cfgPath), "enroll-error.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); ferr == nil {
			fmt.Fprintf(f, "%s enroll with %s failed: %v\n", time.Now().Format(time.RFC3339), *server, err)
			_ = f.Close()
		}
		if *pending && !strings.Contains(err.Error(), "invalid or expired enrollment token") {
			if old, lerr := agent.LoadConfig(*cfgPath); lerr == nil {
				// The service works with the enrollment it has and would never
				// try the new one.
				fmt.Printf("%s cannot be reached now (%v): the agent stays enrolled with %s; run enroll again later\n", *server, err, old.ServerURL)
				return nil
			}
			if perr := agent.SavePendingEnrollment(*cfgPath, *server, *token, *fp); perr == nil {
				fmt.Printf("console not reachable now (%v); the service keeps trying to enroll\n", err)
				return nil
			}
		}
		return err
	}
	// A replaced enrollment is set aside, so the machine can go back to its
	// previous console as the same agent (rename it to agent.json again).
	if _, err := os.Stat(*cfgPath); err == nil {
		kept := *cfgPath + ".replaced-" + time.Now().Format("20060102-150405")
		if os.Rename(*cfgPath, kept) == nil {
			fmt.Printf("previous enrollment kept as %s\n", kept)
		}
	}
	if err := cfg.Save(*cfgPath); err != nil {
		return fmt.Errorf("save configuration: %w", err)
	}
	fmt.Printf("enrolled as agent %s, configuration saved to %s\n", cfg.AgentUUID, *cfgPath)
	return nil
}

// readEnrollCode reads an enrollment code given as "--code -" from in: a
// script (the console's push-install) passes it this way so that it is not
// on the command line, which other users of the machine can read while the
// program runs (MED 15a).
func readEnrollCode(in io.Reader) (string, error) {
	b, err := io.ReadAll(io.LimitReader(in, 64<<10))
	if err != nil {
		return "", fmt.Errorf("read the enrollment code: %w", err)
	}
	// PowerShell with a UTF-8 console puts a byte order mark before it, or two.
	c := strings.TrimSpace(strings.TrimLeft(string(b), "\ufeff"))
	if c == "" {
		return "", errors.New("--code -: no enrollment code in the input")
	}
	return c, nil
}

// keptEnrollment says why "enroll --keep-enrolled" leaves the agent as it
// is (empty: not enrolled, the code is used). The MSI runs it on a repair
// or a reinstall of the same version (X4): Windows lets a standard user
// start a repair, whose actions run as SYSTEM with the properties given on
// the command line, so a repair never moves an enrolled machine to another
// console, also not one that only waits to enroll. A first installation or
// an upgrade still does (--if-not-enrolled), and so do set-server and
// "enroll --force" run by an administrator.
func keptEnrollment(cfgPath string) string {
	if _, err := os.Lstat(cfgPath); err == nil {
		return "agent is already enrolled; a repair keeps the existing enrollment (an administrator changes it with set-server or enroll --force)"
	}
	if s := agent.PendingServer(cfgPath); s != "" {
		return "agent waits to enroll with " + s + "; a repair keeps that enrollment"
	}
	return ""
}

// program adapts the agent loop to the service manager.
type program struct {
	cfgPath string
	cancel  context.CancelFunc
	done    chan struct{}
}

// Start never fails because of a missing enrollment: an MSI installed
// without a token starts the service, which waits until "enroll" is run.
func (p *program) Start(s service.Service) error {
	// The configuration folder is checked before anything uses it, the log
	// file in it (Windows) included: a folder another user made before the
	// agent was installed, or a link, is set aside unread (HIGH 6). While
	// that is not possible, nothing is written there and LoadConfig keeps
	// refusing (the tray shows why).
	aside, trustErr := agent.TrustConfigDir(p.cfgPath)
	logger := newLogger(p.cfgPath, trustErr == nil)
	startUserMode(logger)
	switch {
	case trustErr != nil:
		logger.Error("the configuration folder cannot be used", "err", trustErr)
	case aside != "":
		logger.Warn("the configuration folder was not the agent's own (made by another user before the agent was installed, or a link); it was set aside unread and the agent starts unenrolled",
			"folder", filepath.Dir(p.cfgPath), "set_aside_as", aside)
	}
	// With trustErr, LoadConfig below fails the same way and is retried.
	if trustErr == nil {
		if err := os.MkdirAll(filepath.Dir(p.cfgPath), 0o700); err == nil {
			if err := agent.SecureConfigDir(p.cfgPath); err != nil {
				logger.Warn("could not restrict access to the configuration directory", "err", err)
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.done = make(chan struct{})
	go func() {
		defer close(p.done)
		var warned bool
		// While not enrolled, the tray still gets an answer: "not enrolled"
		// and why, instead of "service not running".
		var waiting *waitingStatus
		for {
			cfg, err := agent.LoadConfig(p.cfgPath)
			if err == nil {
				if waiting != nil {
					waiting.stop()
				}
				if p.cfgPath == agent.DefaultConfigPath() {
					agent.MarkEnrolled()
				}
				ag := agent.New(cfg, logger, version)
				ag.LogPath = agent.LogPath(p.cfgPath)
				ag.ConfigPath = p.cfgPath
				if p.cfgPath == agent.DefaultConfigPath() {
					// Known object lock dates survive restarts and updates (#38).
					backend.RetainCacheFile = agent.RetainCachePath()
					backend.SMBSignedFile = agent.SMBSignedPath()
					// What backups create on the hypervisor is recorded until its
					// removal is verified (snapshot clean-up, 0.56).
					leftover.Open(agent.LeftoverPath())
					// Repositories a backup left data in, freed after the
					// next successful backup there (0.72).
					ag.RepoStatePath = agent.RepoStatePath()
				} else if agent.UserMode() {
					// User mode keeps them in the user's own folder (#161),
					// whatever the configuration is called; no hypervisor.
					backend.RetainCacheFile = agent.RetainCachePath()
					backend.SMBSignedFile = agent.SMBSignedPath()
					ag.RepoStatePath = agent.RepoStatePath()
				}
				go ag.ServeLocal(ctx)
				if !service.Interactive() {
					agent.StartTrayInSessions(logger)
				}
				ag.Run(ctx)
				return
			}
			if waiting == nil {
				waiting = startWaitingStatus(ctx, logger)
			}
			if ok, perr := agent.TryPendingEnrollment(ctx, p.cfgPath, version); ok {
				logger.Info("enrolled with the code from the installer")
				continue
			} else if perr != nil {
				logger.Warn("enrollment not possible yet, retrying", "err", perr)
				waiting.set(agent.PendingServer(p.cfgPath), perr.Error())
			} else {
				waiting.set("", "")
			}
			if !warned {
				logger.Warn("agent is not enrolled yet, waiting", "config", p.cfgPath, "err", err)
				warned = true
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Second):
			}
		}
	}()
	return nil
}

func (p *program) Stop(s service.Service) error {
	if p.cancel != nil {
		p.cancel()
		<-p.done
	}
	return nil
}

// startUserMode switches a Linux agent run without root to user mode
// (#161): working files and the status socket in the user's own folders,
// only the runs it can do without root (the console is told with every
// poll), no updates from the console. An existing installation run as a
// user switches by replacing the program: the same configuration,
// enrollment, jobs and history.
func startUserMode(logger *slog.Logger) {
	if !agent.RunsWithoutRoot() {
		return
	}
	agent.SetUserMode(true)
	if err := agent.PrepareUserMode(); err != nil {
		logger.Warn("user mode: the agent's own folder cannot be used", "folder", agent.StateDir(), "err", err)
	}
	sock, _ := agent.UseUserSocket()
	if sock == "" {
		sock = "none"
	}
	logger.Info("running without root (user mode): files, copy and Microsoft 365 jobs only; update the agent by hand",
		"state", agent.StateDir(), "status_socket", sock)
}

// newLogger writes the agent log; without toFile (the folder of the log is
// not the agent's own) only to stdout.
func newLogger(cfgPath string, toFile bool) *slog.Logger {
	var w io.Writer = os.Stdout
	if !toFile {
		return slog.New(slog.NewTextHandler(w, nil))
	}
	logPath := agent.LogPath(cfgPath)
	_ = os.MkdirAll(filepath.Dir(logPath), 0o700)
	// Agents up to 0.37 wrote the log next to the configuration in /etc.
	if old := filepath.Join(filepath.Dir(cfgPath), "agent.log"); old != logPath {
		if _, err := os.Stat(logPath); os.IsNotExist(err) {
			_ = os.Rename(old, logPath)
		}
	}
	if f, err := logfile.Open(logPath); err == nil {
		// Interactive runs and systemd (journal) also get the log on stdout;
		// the Windows service and the macOS LaunchDaemon only write the file
		// (launchd has no journal: stdout would be a second, never rotated
		// copy of the log).
		if service.Interactive() || (runtime.GOOS != "windows" && runtime.GOOS != "darwin") {
			w = io.MultiWriter(os.Stdout, f)
		} else {
			w = f
		}
	}
	return slog.New(slog.NewTextHandler(w, nil))
}

func newService(cfgPath string) (service.Service, *program, error) {
	p := &program{cfgPath: cfgPath}
	args := []string{"service", "run"}
	if cfgPath != agent.DefaultConfigPath() {
		args = append(args, "--config", cfgPath)
	}
	svc, err := service.New(p, &service.Config{
		Name:        serviceName,
		DisplayName: "BackupZit Agent",
		Description: "Backs up this machine as instructed by the BackupZit management server.",
		Arguments:   args,
		Option: service.KeyValue{
			"OnFailure":              "restart",
			"OnFailureDelayDuration": "30s",
			"DelayedAutoStart":       true,
			"Restart":                "always",
		},
	})
	if err != nil {
		return nil, p, err
	}
	return platformService(svc, args, p), p, nil
}

// cmdService handles: service install|uninstall|start|stop|status|run
func cmdService(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: backupzit-agent service install|uninstall|start|stop|status|run [--config FILE]")
	}
	action := args[0]
	fs := flag.NewFlagSet("service", flag.ExitOnError)
	cfgPath := fs.String("config", agent.DefaultConfigPath(), "agent configuration file")
	_ = fs.Parse(args[1:])
	svc, _, err := newService(*cfgPath)
	if err != nil {
		return err
	}
	switch action {
	case "run":
		// Invoked by the service manager (or manually in the foreground).
		return svc.Run()
	case "status":
		st, err := svc.Status()
		if err != nil {
			return err
		}
		fmt.Println(map[service.Status]string{
			service.StatusRunning: "running", service.StatusStopped: "stopped", service.StatusUnknown: "unknown",
		}[st])
		return nil
	case "install":
		if _, err := agent.LoadConfig(*cfgPath); err != nil && installNeedsEnrollment {
			return fmt.Errorf("enroll the agent before installing the service: %w", err)
		}
	}
	if err := service.Control(svc, action); err != nil {
		return err
	}
	fmt.Printf("service %s: %s ok\n", serviceName, action)
	return nil
}

// cmdSetServer points an enrolled agent at a new address of the console
// (after the console's IP address or name changed). The console's
// certificate must stay the same.
func cmdSetServer(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("set-server", flag.ExitOnError)
	cfgPath := fs.String("config", agent.DefaultConfigPath(), "agent configuration file")
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		return errors.New("usage: backupzit-agent set-server https://new-address:8443")
	}
	u, err := url.Parse(strings.TrimRight(fs.Arg(0), "/"))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("the address must look like https://backup.example.com:8443")
	}
	cfg, err := agent.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := agent.ProbeServer(pctx, u.String(), cfg.Fingerprint); err != nil {
		return fmt.Errorf("the console does not answer at %s with its certificate %s: %w", u, cfg.Fingerprint, err)
	}
	old := cfg.ServerURL
	cfg.ServerURL = u.String()
	if err := cfg.Save(*cfgPath); err != nil {
		return err
	}
	fmt.Printf("console address changed from %s to %s; restart the agent service to use it\n", old, cfg.ServerURL)
	return nil
}

// cmdForget is run by the uninstaller: the enrollment is set aside (renamed,
// not deleted), so a new installation asks for an enrollment code again.
func cmdForget(args []string) error {
	fs := flag.NewFlagSet("forget", flag.ExitOnError)
	cfgPath := fs.String("config", agent.DefaultConfigPath(), "agent configuration file")
	_ = fs.Parse(args)
	agent.UnmarkEnrolled()
	trayhide.Clear() // a new installation shows the tray icon unless told otherwise (#146)
	if err := agent.ForgetPendingEnrollment(*cfgPath); err != nil {
		return err
	}
	if _, err := os.Stat(*cfgPath); err != nil {
		return nil
	}
	kept := *cfgPath + ".removed-" + time.Now().Format("20060102-150405")
	if err := os.Rename(*cfgPath, kept); err != nil {
		return err
	}
	fmt.Println("enrollment set aside in", kept)
	return nil
}
