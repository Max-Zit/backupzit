// Command backupzit-server runs the management console and agent API.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/logfile"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/tlsutil"
	"github.com/max-zit/backupzit/internal/update"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func run() error {
	listen := flag.String("listen", env("BACKUPZIT_LISTEN", ":8443"), "HTTPS listen address")
	dbURL := flag.String("db", env("BACKUPZIT_DB", ""), "PostgreSQL URL, e.g. postgres://backupzit:pass@localhost/backupzit")
	dataDir := flag.String("data-dir", env("BACKUPZIT_DATA_DIR", defaultDataDir()), "directory for TLS certificate and agent downloads")
	publicURL := flag.String("public-url", env("BACKUPZIT_PUBLIC_URL", ""), "URL agents use to reach this server (default: as seen in the browser)")
	tlsHosts := flag.String("tls-hosts", env("BACKUPZIT_TLS_HOSTS", ""), "comma-separated DNS names/IPs for the generated certificate")
	devDB := flag.Bool("dev-embedded-db", false, "start a private PostgreSQL in the data directory (development/evaluation only)")
	setPassword := flag.String("set-admin-password", "", "set the password of user 'admin' and exit")
	unblock := flag.String("unblock-ip", "", "lift the sign-in block of an address (or \"all\") and exit")
	resetTwoFactor := flag.String("reset-two-factor", "", "turn off two-factor sign-in of this user (lost authenticator and recovery codes), sign the user out, and exit")
	devHTTP := flag.String("dev-http", "", "also serve plain HTTP on this loopback address, e.g. 127.0.0.1:8080 (development only)")
	showVersion := flag.Bool("version", false, "print version and exit")
	restoreConsole := flag.Bool("restore-console", false, "restore a console backup into the database and data directory, then exit (stop the service first; credentials as on the storage target's recovery sheet, in the environment)")
	restoreRepo := flag.String("repo", os.Getenv("BACKUPZIT_REPO"), "with --restore-console: repository of the console backups (<target>/backupzit-console)")
	restoreSnapshot := flag.String("snapshot", "latest", "with --restore-console: backup to restore")
	applyUpdate := flag.Bool("apply-update", false, "install an update requested in the web console (run by the backupzit-update service as root) and exit")
	setup := flag.Bool("setup", false, "the text menu of the appliance (network, server name, admin password); run as root")
	healthcheck := flag.Bool("healthcheck", false, "container image: exit 0 when the console answers on its listen address (used by HEALTHCHECK)")
	showInitial := flag.Bool("initial-password", false, "print the generated first password of user 'admin' (while it is still in use) and exit")
	freeSpace := flag.Int64("free-unused-space", 0, "delete, in the repositories of this agent (its ID), the data no backup uses, then exit; the backups are not touched")
	freeDryRun := flag.Bool("dry-run", false, "with --free-unused-space: only count what would be freed")
	freeRepack := flag.Bool("repack", false, "with --free-unused-space: also rewrite packs that are only partly used (slower)")
	restorePre := flag.String("restore-pre-upgrade", "", "container image: load the copy of the console made before an update (a folder in <data-dir>/pre-upgrade) and exit; \"list\" shows the copies; run it with the image of the version the copy was made from")
	flag.Parse()

	if *showVersion {
		fmt.Println("backupzit-server", version)
		return nil
	}
	if *healthcheck {
		return checkHealth(*listen)
	}
	if *showInitial {
		b, err := os.ReadFile(filepath.Join(*dataDir, "initial-admin-password.txt"))
		if err != nil {
			return errors.New("no generated first password (it was changed, or BACKUPZIT_ADMIN_PASSWORD was set)")
		}
		fmt.Print(string(b))
		return nil
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *setup {
		return runSetup(ctx)
	}
	if *applyUpdate {
		return runApplyUpdate(ctx, *dataDir, *dbURL, *listen, log)
	}
	if *restoreConsole {
		return runRestoreConsole(ctx, *dbURL, *dataDir, *restoreRepo, *restoreSnapshot)
	}
	if *restorePre == "list" { // the image has no shell to look into the volume
		names := server.PreUpgradeCopies(*dataDir)
		if len(names) == 0 {
			fmt.Println("no copies made before updates in", filepath.Join(*dataDir, server.PreUpgradeDir))
		}
		for _, n := range names {
			fmt.Println(n)
		}
		return nil
	}
	if *restorePre != "" {
		dir := *restorePre
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(*dataDir, server.PreUpgradeDir, dir)
		}
		if err := server.RestorePreUpgrade(ctx, *dbURL, *dataDir, dir, func(format string, args ...any) { fmt.Printf(format+"\n", args...) }); err != nil {
			return err
		}
		fmt.Println("console restored from the copy; start the container again")
		return nil
	}

	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		return err
	}
	// The log also goes to a rotated file in the data directory, for the
	// diagnostics download in the console (the journal keeps its own copy).
	logPath := filepath.Join(*dataDir, "logs", "server.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err == nil {
		if lf, err := logfile.Open(logPath); err == nil {
			defer lf.Close()
			log = slog.New(slog.NewTextHandler(io.MultiWriter(os.Stdout, lf), nil))
		} else {
			log.Warn("log file", "err", err)
		}
	}
	if *devDB {
		pg, url, err := startEmbeddedDB(*dataDir)
		if err != nil {
			return fmt.Errorf("embedded database: %w", err)
		}
		defer pg.Stop()
		*dbURL = url
		log.Warn("using embedded development database", "dir", filepath.Join(*dataDir, "pgdata"))
	}
	if *dbURL == "" {
		return errors.New("database URL required (--db or BACKUPZIT_DB)")
	}
	var updatedFrom string
	// A one-off command next to the running console leaves its version file
	// and the copies made before an update alone.
	if server.InContainer() && *freeSpace == 0 {
		// A new image updates the database on its first start: keep a copy
		// of the console from before, for going back to the previous image.
		dir, from, err := server.PreUpgradeCopy(ctx, *dbURL, *dataDir, version)
		if err != nil {
			return err
		}
		if dir != "" {
			log.Info("copy of the console made before this version changes the database", "dir", dir, "from", from)
			updatedFrom = from
		}
	}
	pool, err := server.OpenDB(ctx, *dbURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	store := server.NewStore(pool)
	key, created, err := server.LoadOrCreateSecretKey(*dataDir)
	if err != nil {
		return fmt.Errorf("secrets key: %w", err)
	}
	if err := store.UseSecretKey(key); err != nil {
		return err
	}
	if created {
		log.Warn("created a new secrets key; back it up together with the database", "file", filepath.Join(*dataDir, server.SecretKeyFile))
	}
	if n, err := store.EncryptExistingSecrets(ctx); err != nil {
		return fmt.Errorf("encrypt stored secrets: %w", err)
	} else if n > 0 {
		log.Info("encrypted secrets stored in plaintext by an earlier version", "records", n)
	}

	if *setPassword != "" {
		if err := store.SetPassword(ctx, "admin", *setPassword); err != nil {
			return err
		}
		fmt.Println("password for 'admin' updated")
		return nil
	}
	if *resetTwoFactor != "" {
		if err := store.ResetTwoFactor(ctx, *resetTwoFactor); err != nil {
			return err
		}
		fmt.Printf("two-factor sign-in of %q turned off; sign in with the password and set it up again under My account%s", *resetTwoFactor, "\n")
		return nil
	}
	if *unblock != "" {
		n, err := store.UnblockAddress(ctx, *unblock)
		if err != nil {
			return err
		}
		fmt.Printf("%d address(es) unblocked\n", n)
		return nil
	}
	if *freeSpace != 0 {
		return server.FreeUnusedSpace(ctx, store, *freeSpace, *freeDryRun, *freeRepack, func(m string) { fmt.Println(m) })
	}
	if err := ensureAdmin(ctx, store, *dataDir, log); err != nil {
		return err
	}
	forgetChangedInitialPassword(ctx, store, *dataDir, log)

	var hosts []string
	for _, h := range strings.Split(*tlsHosts, ",") {
		if h = strings.TrimSpace(h); h != "" {
			hosts = append(hosts, h)
		}
	}
	cert, err := server.LoadOrCreateCert(*dataDir, hosts)
	if err != nil {
		return fmt.Errorf("tls certificate: %w", err)
	}

	srv, err := server.New(store, log)
	if err != nil {
		return err
	}
	srv.CertFingerprint = server.CertFingerprint(cert)
	srv.PublicURL = strings.TrimRight(*publicURL, "/")
	srv.DistDir = filepath.Join(*dataDir, "dist")
	if server.InContainer() {
		if err := server.SyncDist("/usr/share/backupzit/dist", srv.DistDir); err != nil {
			log.Warn("agent installers of the image", "err", err)
		}
	}
	if _, port, err := net.SplitHostPort(*listen); err == nil {
		srv.AgentPort = port
	}
	srv.InitialPasswordFile = filepath.Join(*dataDir, "initial-admin-password.txt")
	srv.Version = version
	srv.UpdatedFrom = updatedFrom
	srv.LogFile = logPath
	_ = os.MkdirAll(srv.DistDir, 0o755) // #nosec G301 -- public agent installers

	srv.Notifier = server.NewNotifier(store, log, srv.ConsoleURL)
	srv.StartWeb(ctx, *dataDir)
	srv.StartUpdates(ctx, *dataDir)
	srv.StartConsoleBackup(ctx, *dataDir)
	srv.StartAuditChain(ctx, *dataDir)
	sched := server.NewScheduler(store, log)
	sched.Notifier = srv.Notifier
	go sched.Run(ctx)

	hs := &http.Server{
		Addr:              *listen,
		Handler:           srv.MainHandler(),
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12, CipherSuites: tlsutil.ServerCipherSuites},
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       5 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
	go func() {
		<-ctx.Done()
		server.Shutdown(hs)
	}()
	if *devHTTP != "" {
		if host, _, _ := strings.Cut(*devHTTP, ":"); host != "127.0.0.1" && host != "localhost" {
			return errors.New("--dev-http only accepts a loopback address")
		}
		plain := &http.Server{Addr: *devHTTP, Handler: srv.Handler(), ReadHeaderTimeout: 15 * time.Second, ReadTimeout: 5 * time.Minute, IdleTimeout: 2 * time.Minute}
		go plain.ListenAndServe()
		go func() { <-ctx.Done(); server.Shutdown(plain) }()
		log.Warn("serving plain HTTP for development", "addr", *devHTTP)
	}
	log.Info("BackupZit server listening", "addr", *listen, "fingerprint", srv.CertFingerprint, "version", version)
	if err := hs.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func defaultDataDir() string {
	if os.PathSeparator == '\\' {
		return filepath.Join(env("ProgramData", `C:\ProgramData`), "backupzit-server")
	}
	return "/var/lib/backupzit"
}

// ensureAdmin creates the 'admin' user on first start. The password comes
// from BACKUPZIT_ADMIN_PASSWORD or is generated and written to a file.
func ensureAdmin(ctx context.Context, store *server.Store, dataDir string, log *slog.Logger) error {
	pw := os.Getenv("BACKUPZIT_ADMIN_PASSWORD")
	generated := pw == ""
	if generated {
		pw = server.RandomPassword()
	}
	created, err := store.EnsureAdmin(ctx, "admin", pw)
	if err != nil || !created {
		return err
	}
	if generated {
		p := filepath.Join(dataDir, "initial-admin-password.txt")
		if err := os.WriteFile(p, []byte(pw+"\n"), 0o600); err != nil { // #nosec G703 -- file in the console's data directory
			return err
		}
		log.Warn("created user 'admin' with a generated password", "password_file", p)
	} else {
		log.Info("created user 'admin' from BACKUPZIT_ADMIN_PASSWORD")
	}
	return nil
}

func startEmbeddedDB(dataDir string) (*embeddedpostgres.EmbeddedPostgres, string, error) {
	const port = 54321
	pg := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		Port(port).
		Username("backupzit").Password("backupzit").Database("backupzit").
		DataPath(filepath.Join(dataDir, "pgdata")).
		RuntimePath(filepath.Join(dataDir, "pgruntime")).
		BinariesPath(filepath.Join(dataDir, "pgbin")).
		Logger(nil))
	if err := pg.Start(); err != nil {
		return nil, "", err
	}
	return pg, fmt.Sprintf("postgres://backupzit:backupzit@localhost:%d/backupzit?sslmode=disable", port), nil
}

// runApplyUpdate installs an update the console requested (as root).
func runApplyUpdate(ctx context.Context, dataDir, dbURL, listen string, log *slog.Logger) error {
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		port = "8443"
	}
	a := &update.Applier{
		Dir: filepath.Join(dataDir, "update"), Work: "/var/lib/backupzit-update", Binary: bin, CurrentVersion: version,
		DBURL: dbURL, HealthURL: "https://127.0.0.1:" + port + "/login", Service: "backupzit-server",
		Log: func(format string, args ...any) { log.Info(fmt.Sprintf(format, args...)) },
	}
	_, err = a.Apply(ctx)
	return err
}

// runRestoreConsole restores a console backup (see Settings → Console backup).
func runRestoreConsole(ctx context.Context, dbURL, dataDir, repoURL, snapshot string) error {
	if dbURL == "" || repoURL == "" {
		return errors.New("--restore-console needs BACKUPZIT_DB (from /etc/backupzit/server.env) and --repo")
	}
	opts := backend.Options{
		SFTPPassword: os.Getenv("BACKUPZIT_SFTP_PASSWORD"), SFTPKeyFile: os.Getenv("BACKUPZIT_SFTP_KEY"), SFTPHostKey: os.Getenv("BACKUPZIT_SFTP_HOSTKEY"),
		S3AccessKey: os.Getenv("BACKUPZIT_S3_ACCESS_KEY"), S3SecretKey: os.Getenv("BACKUPZIT_S3_SECRET_KEY"), S3Region: os.Getenv("BACKUPZIT_S3_REGION"),
		SMBPassword: os.Getenv("BACKUPZIT_SMB_PASSWORD"), SMBDomain: os.Getenv("BACKUPZIT_SMB_DOMAIN"),
		HardenedKey: os.Getenv("BACKUPZIT_HARDENED_KEY"), HardenedFingerprint: os.Getenv("BACKUPZIT_HARDENED_FINGERPRINT"),
		AzureKey: os.Getenv("BACKUPZIT_AZURE_KEY"), AzureSAS: os.Getenv("BACKUPZIT_AZURE_SAS"),
	}
	be, err := backend.Open(ctx, repoURL, opts)
	if err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	r, err := repo.Open(ctx, be, repo.Password(os.Getenv("BACKUPZIT_PASSWORD")))
	if err != nil {
		_ = be.Close()
		return fmt.Errorf("open repository (BACKUPZIT_PASSWORD: the console backup key from Settings → Console backup; for console backups made before 0.69 the storage's recovery key): %w", err)
	}
	defer r.Close()
	sn, err := server.RestoreConsole(ctx, dbURL, dataDir, r, snapshot, func(format string, args ...any) { fmt.Printf(format+"\n", args...) })
	if err != nil {
		return err
	}
	fmt.Printf("console restored from the backup of %s; start the service: systemctl start backupzit-server\n", sn.Time.Local().Format("2006-01-02 15:04"))
	return nil
}

// forgetChangedInitialPassword removes the file with the generated first
// password once it no longer works (admin changed it, also with versions
// that kept the file), so the appliance screen stops showing it.
func forgetChangedInitialPassword(ctx context.Context, store *server.Store, dataDir string, log *slog.Logger) {
	p := filepath.Join(dataDir, "initial-admin-password.txt")
	b, err := os.ReadFile(p) // #nosec G304 -- file named on the command line by the administrator
	if err != nil {
		return
	}
	if pw := strings.TrimSpace(string(b)); pw != "" && !store.LocalPasswordMatches(ctx, "admin", pw) {
		if os.Remove(p) == nil {
			log.Info("the initial admin password was changed; its file was removed", "file", p)
		}
	}
}

// checkHealth asks the console on this host for its sign-in page, as a
// complete TLS client (a bare TCP probe would fill the log with handshake
// errors).
func checkHealth(listen string) error {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		// The console's own certificate; only the local port is checked.
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}, // #nosec G402 -- health check of our own service on this machine
	}}
	resp, err := c.Get("https://127.0.0.1:" + port + "/login")
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("console answered %s", resp.Status)
	}
	return nil
}
