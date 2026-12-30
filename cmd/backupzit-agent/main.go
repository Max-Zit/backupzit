// Command backupzit-agent backs up and restores files and folders.
//
// Phase 1 is a command line tool; later it runs as a service controlled by
// the BackupZit management console.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/checker"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `backupzit-agent ` + "%s" + `

Usage:
  backupzit-agent <command> [options]

Managed mode (controlled by the BackupZit server):
  enroll         Register this machine with the management server
  set-server     Point an enrolled agent at a new address of the console
  service        install | uninstall | start | stop | status | run
  status         Show what the running agent is doing and its backup jobs
  tray-icon      hide | show: the tray icon on this Windows computer
  recovery       Recovery mode (started by the recovery ISO)

Files and folders:
  init           Create a new repository
  backup         Back up files and folders
  snapshots      List snapshots
  ls             List files in a snapshot
  restore        Restore files from a snapshot
  check          Verify repository integrity (--read-data reads everything)
  repair         Take damaged data packs (found by reading everything) out of the index
  recover        Find what an interrupted backup finished (no snapshot); --restore <dir> or --save
  snapshot remove  Remove snapshots and free the space only they used (--yes; without it, shows what would go)
  prune          Delete the data no snapshot uses (--yes; without it, shows what it would free)
                 Both are for repositories no console manages: in the console, remove backups there

Disk images (Windows):
  disks          Show disks and partitions
  image-backup   Back up a whole disk or selected partitions
  image-restore  Write an image onto a disk (erases it)
  partition-restore  Write one partition of an image to a disk; its other partitions stay
  disk-clone     Copy a disk onto another one, without a backup (recovery environment)
  image-layout   Show the target layout of an image restore (sizes, minimum sizes)
  ntfs-check     Check an NTFS volume of a disk or image read-only (as before a shrink)
  image-ls       List files inside an imaged partition
  image-extract  Copy files out of an imaged partition
  prepare-hardware  Prepare a restored Windows disk for different hardware
  drivers           Devices without driver, load drivers (recovery environment), add drivers to a Windows
  bitlocker         List locked BitLocker volumes, unlock one with its recovery key
  boot-repair       Make an existing Windows start again (boot files, MBR, active partition)
  access-package    Store repository credentials encrypted for the recovery medium (create, show)

Linux system (bare-metal restore, P2V):
  system-backup  Back up all local file systems and the disk layout
  system-show    Show the disk layout in a system backup
  system-restore Recreate the system on an empty disk (--target /dev/sdb)

Proxmox VE (agent on the Proxmox host):
  pve            list | backup | show | restore — VMs and containers
                 ls | extract — files of a guest disk (also of Hyper-V backups)
                 instant | instant-finish | instant-discard — instant recovery

Hyper-V (agent on the Hyper-V host):
  hyperv         list | backup | restore — VMs without agents inside

VMware ESXi (any agent as proxy, nothing installed on ESXi):
  vmware         list | backup | restore — VMs, password in BACKUPZIT_VMWARE_PASSWORD

Microsoft SQL Server (agent on the SQL Server machine):
  sql            list | backup | show | restore — databases, transaction logs, point in time

PostgreSQL (agent on the database server, Linux):
  pg             list | backup | restore — cluster, databases, WAL, point in time

MySQL / MariaDB (agent on the database server, Linux):
  mysql          list | backup | restore — databases, binary logs, point in time

  version        Print version

Repository options (all commands):
  --repo           Repository location (env BACKUPZIT_REPO):
                     D:\Backups\pc1 or /mnt/backup/pc1        local or mounted directory
                     sftp://user@host[:port]/path              SFTP
                     s3://endpoint/bucket[/prefix][?tls=false] S3 compatible
                     smb://[domain;]user@host/share[/path]     SMB share
                     azure://account/container[/path]          Azure Blob Storage
                     hardened://host[:8500]/path               BackupZit hardened repository
                     usb://LABEL/path                          removable disk found by its label
  --password       Recovery key of an encrypted repository (env BACKUPZIT_PASSWORD);
                   init with a password creates an encrypted repository
  --sftp-password  SFTP password (env BACKUPZIT_SFTP_PASSWORD)
  --sftp-key       Path to an SSH private key (env BACKUPZIT_SFTP_KEY)
  --sftp-hostkey   Expected server host key fingerprint "SHA256:..." (env BACKUPZIT_SFTP_HOSTKEY)
  --s3-access-key, --s3-secret-key, --s3-region  (env BACKUPZIT_S3_ACCESS_KEY, _SECRET_KEY, _REGION)
  --s3-lock-days   Write objects immutable (S3 Object Lock) for this many days
  --smb-password, --smb-domain  (env BACKUPZIT_SMB_PASSWORD, BACKUPZIT_SMB_DOMAIN)
  --azure-key, --azure-sas      (env BACKUPZIT_AZURE_KEY, BACKUPZIT_AZURE_SAS)
  --hardened-key, --hardened-fingerprint  (env BACKUPZIT_HARDENED_KEY, _FINGERPRINT)
  --as-of TIME     Read the repository as it was at TIME (read-only; S3 Object Lock
                   or hardened repository), e.g. 2026-10-01T14:30

Run "backupzit-agent <command> -h" for command options.
`

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

type repoFlags struct {
	location       string
	password       string
	opts           backend.Options
	asOf           string
	vmBlockSizeKiB int
}

func (rf *repoFlags) addVMBlockSizeFlag(fs *flag.FlagSet) {
	fs.IntVar(&rf.vmBlockSizeKiB, "block-size-kib", 0, "VM disk deduplication block size: 256, 512 or 1024 KiB (default 1024); changing size reads each disk in full once")
}

func addRepoFlags(fs *flag.FlagSet) *repoFlags {
	rf := &repoFlags{}
	fs.StringVar(&rf.location, "repo", os.Getenv("BACKUPZIT_REPO"), "repository location")
	fs.StringVar(&rf.password, "password", os.Getenv("BACKUPZIT_PASSWORD"), "repository password / recovery key for encrypted repositories (prefer the environment variable)")
	fs.StringVar(&rf.opts.SFTPPassword, "sftp-password", os.Getenv("BACKUPZIT_SFTP_PASSWORD"), "SFTP password")
	fs.StringVar(&rf.opts.SFTPKeyFile, "sftp-key", os.Getenv("BACKUPZIT_SFTP_KEY"), "SSH private key file")
	fs.StringVar(&rf.opts.SFTPHostKey, "sftp-hostkey", os.Getenv("BACKUPZIT_SFTP_HOSTKEY"), "expected host key fingerprint")
	fs.BoolVar(&rf.opts.SFTPInsecure, "sftp-insecure", false, "do not verify the SFTP host key (testing only)")
	fs.StringVar(&rf.opts.S3AccessKey, "s3-access-key", os.Getenv("BACKUPZIT_S3_ACCESS_KEY"), "S3 access key")
	fs.StringVar(&rf.opts.S3SecretKey, "s3-secret-key", os.Getenv("BACKUPZIT_S3_SECRET_KEY"), "S3 secret key (prefer the environment variable)")
	fs.StringVar(&rf.opts.S3Region, "s3-region", os.Getenv("BACKUPZIT_S3_REGION"), "S3 region")
	fs.IntVar(&rf.opts.S3LockDays, "s3-lock-days", 0, "write objects immutable (S3 Object Lock, compliance mode) for this many days")
	fs.StringVar(&rf.asOf, "as-of", "", "read the repository as it was at this time (read-only; S3 with Object Lock or hardened repository; e.g. 2026-10-01 or 2026-10-01T14:30), to recover after backups were deleted or overwritten")
	fs.StringVar(&rf.asOf, "s3-as-of", "", "same as --as-of")
	fs.StringVar(&rf.opts.HardenedKey, "hardened-key", os.Getenv("BACKUPZIT_HARDENED_KEY"), "hardened repository access key (prefer the environment variable)")
	fs.StringVar(&rf.opts.HardenedFingerprint, "hardened-fingerprint", os.Getenv("BACKUPZIT_HARDENED_FINGERPRINT"), "hardened repository certificate fingerprint (SHA256:...)")
	fs.StringVar(&rf.opts.SMBPassword, "smb-password", os.Getenv("BACKUPZIT_SMB_PASSWORD"), "SMB password (prefer the environment variable)")
	fs.StringVar(&rf.opts.SMBDomain, "smb-domain", os.Getenv("BACKUPZIT_SMB_DOMAIN"), "SMB domain")
	fs.StringVar(&rf.opts.AzureKey, "azure-key", os.Getenv("BACKUPZIT_AZURE_KEY"), "Azure storage account key (prefer the environment variable)")
	fs.StringVar(&rf.opts.AzureSAS, "azure-sas", os.Getenv("BACKUPZIT_AZURE_SAS"), "Azure SAS token (prefer the environment variable)")
	// -h prints the default of every flag: never a secret from the environment.
	for _, n := range []string{"password", "sftp-password", "s3-access-key", "s3-secret-key", "hardened-key", "smb-password", "azure-key", "azure-sas"} {
		fs.Lookup(n).DefValue = ""
	}
	return rf
}

func (rf *repoFlags) backend(ctx context.Context) (backend.Backend, error) {
	if rf.location == "" {
		return nil, errors.New("no repository given (use --repo or BACKUPZIT_REPO)")
	}
	if rf.asOf != "" {
		t, err := parseAsOf(rf.asOf)
		if err != nil {
			return nil, err
		}
		rf.opts.AsOf = t
	}
	return backend.Open(ctx, rf.location, rf.opts)
}

func (rf *repoFlags) open(ctx context.Context) (*repo.Repository, error) {
	if err := repo.ValidateVMBlockSizeKiB(rf.vmBlockSizeKiB); err != nil {
		return nil, err
	}
	be, err := rf.backend(ctx)
	if err != nil {
		return nil, err
	}
	r, err := repo.Open(ctx, be, repo.Password(rf.password))
	if err != nil {
		_ = be.Close()
		return nil, err
	}
	if err := r.SetVMBlockSizeKiB(rf.vmBlockSizeKiB); err != nil {
		_ = r.Close()
		return nil, err
	}
	return r, nil
}

// noArguments refuses what a command would silently ignore: "pve backup 100"
// backs up all guests, not guest 100.
func noArguments(fs *flag.FlagSet, hint string) error {
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q; %s", fs.Arg(0), hint)
	}
	return nil
}

// stopSignals end a command in an orderly way: a backup removes its snapshot.
// The service has its own handling.
func stopSignals(args []string) []os.Signal {
	if len(args) > 0 && args[0] == "service" {
		return []os.Signal{os.Interrupt}
	}
	return []os.Signal{os.Interrupt, syscall.SIGTERM}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals(os.Args[1:])...)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		var ec exitCodeError
		if errors.As(err, &ec) {
			os.Exit(ec.code)
		}
		os.Exit(1)
	}
}

// exitCodeError ends the program with its own exit code, e.g.
// recovery.ExitIncomplete for a restore that wrote the data but could not
// finish the disk: scripts can tell it from success and from failure.
type exitCodeError struct {
	code int
	msg  string
}

func (e exitCodeError) Error() string { return e.msg }

func run(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Printf(usage, version)
		if len(args) == 0 {
			pauseIfStandalone()
		}
		return nil
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "init":
		return cmdInit(ctx, rest)
	case "backup":
		return cmdBackup(ctx, rest)
	case "snapshots":
		return cmdSnapshots(ctx, rest)
	case "ls":
		return cmdLs(ctx, rest)
	case "restore":
		return cmdRestore(ctx, rest)
	case "check":
		return cmdCheck(ctx, rest)
	case "recover":
		return cmdRecover(ctx, rest)
	case "repair":
		return cmdRepair(ctx, rest)
	case "snapshot":
		return cmdSnapshot(ctx, rest)
	case "prune":
		return cmdPrune(ctx, rest)
	case "image-backup":
		return cmdImageBackup(ctx, rest)
	case "image-restore":
		return cmdImageRestore(ctx, rest)
	case "access-package":
		return cmdAccessPackage(ctx, rest)
	case "drivers":
		return cmdDrivers(ctx, rest)
	case "bitlocker":
		return cmdBitLocker(ctx, rest)
	case "ntfs-check":
		return cmdNTFSCheck(rest)
	case "boot-repair":
		return cmdBootRepair(ctx, rest)
	case "partition-restore":
		return cmdPartitionRestore(ctx, rest)
	case "disk-clone":
		return cmdDiskClone(ctx, rest)
	case "image-layout":
		return cmdImageLayout(ctx, rest)
	case "image-ls":
		return cmdImageLs(ctx, rest)
	case "image-extract":
		return cmdImageExtract(ctx, rest)
	case "recovery":
		return cmdRecovery(ctx, rest)
	case "status":
		return cmdStatus(ctx)
	case "system-backup":
		return cmdSystemBackup(ctx, rest)
	case "system-restore":
		return cmdSystemRestore(ctx, rest)
	case "system-show":
		return cmdSystemShow(ctx, rest)
	case "hyperv":
		return cmdHyperV(ctx, rest)
	case "sql":
		return cmdSQL(ctx, rest)
	case "pg":
		return cmdPG(ctx, rest)
	case "mysql":
		return cmdMySQL(ctx, rest)
	case "vmware":
		return cmdVMware(ctx, rest)
	case "nbd-serve":
		return cmdNBDServe(ctx, rest)
	case "esxi-nfs-serve":
		return cmdESXiNFSServe(ctx)
	case "pve":
		return cmdPVE(ctx, rest)
	case "prepare-hardware":
		return cmdPrepareHardware(ctx, rest)
	case "disks":
		return cmdDisks(rest)
	case "forget":
		return cmdForget(rest)
	case "tray-icon":
		return cmdTrayIcon(rest)
	case "set-server":
		return cmdSetServer(ctx, rest)
	case "enroll":
		return cmdEnroll(ctx, rest)
	case "service":
		return cmdService(rest)
	case "version":
		fmt.Println("backupzit-agent", version)
		return nil
	}
	return fmt.Errorf("unknown command %q (see backupzit-agent help)", cmd)
}

// initSettle: an agent may create the same repository at this moment (a
// variable for tests).
var initSettle = 3 * time.Second

func cmdInit(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	rf := addRepoFlags(fs)
	_ = fs.Parse(args)
	be, err := rf.backend(ctx)
	if err != nil {
		return err
	}
	r, err := repo.Init(ctx, be, repo.Password(rf.password), repo.Settle(initSettle))
	if err != nil {
		_ = be.Close()
		return err
	}
	defer r.Close()
	fmt.Printf("created repository %s at %s\n", r.Config().ID, be.Location())
	return nil
}

func cmdBackup(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("backup", flag.ExitOnError)
	rf := addRepoFlags(fs)
	var tags, excludes multiFlag
	fs.Var(&tags, "tag", "tag for the snapshot (repeatable)")
	fs.Var(&excludes, "exclude", "glob pattern of names to skip (repeatable)")
	noParent := fs.Bool("force", false, "read all files even if unchanged since the last snapshot")
	useVSS := fs.Bool("vss", false, "read from a snapshot: Volume Shadow Copy (Windows, requires administrator) or APFS local snapshot (macOS, requires root)")
	host := fs.String("host", "", "override hostname stored in the snapshot")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: backupzit-agent backup [options] <path>...")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if fs.NArg() == 0 {
		fs.Usage()
		return errors.New("no paths given")
	}
	r, err := rf.open(ctx)
	if err != nil {
		return err
	}
	defer r.Close()
	unlock, err := lockShared(ctx, rf, r, false)
	if err != nil {
		return err
	}
	defer unlock()

	last := time.Now()
	sn, err := archiver.Run(ctx, r, archiver.Options{
		Paths:    fs.Args(),
		Tags:     tags,
		Excludes: excludes,
		NoParent: *noParent,
		VSS:      *useVSS,
		Hostname: *host,
		Version:  version,
		Progress: func(p string, s *repo.SnapshotStats) {
			if time.Since(last) > 2*time.Second {
				last = time.Now()
				fmt.Printf("  %d files, %s read ... %s\n", s.Files, humanBytes(s.BytesRead), p)
			}
		},
	})
	if err != nil {
		return err
	}
	st := sn.Stats
	fmt.Printf("snapshot %s saved\n", sn.ID.Short())
	if n, err := r.KeepImmutable(ctx, sn); err != nil {
		return fmt.Errorf("extend immutability: %w", err)
	} else if n > 0 {
		fmt.Printf("  locks:  immutability of %d reused objects extended\n", n)
	}
	if len(sn.VSSVolumes) > 0 {
		fmt.Printf("  vss:    read from snapshot of %s\n", strings.Join(sn.VSSVolumes, ", "))
	}
	fmt.Printf("  files:  %d new, %d changed, %d unchanged (%d dirs)\n", st.FilesNew, st.FilesChanged, st.FilesSkipped, st.Dirs)
	fmt.Printf("  data:   %s total, %s read, %s new (%s stored)\n",
		humanBytes(st.Bytes), humanBytes(st.BytesRead), humanBytes(st.BytesAdded), humanBytes(st.BytesStored))
	fmt.Printf("  time:   %s\n", st.Duration.Round(time.Millisecond))
	if len(st.Errors) > 0 {
		fmt.Printf("  %d errors:\n", len(st.Errors))
		for _, e := range st.Errors {
			fmt.Println("   ", e)
		}
		return fmt.Errorf("backup finished with %d errors", len(st.Errors))
	}
	return nil
}

func cmdSnapshots(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("snapshots", flag.ExitOnError)
	rf := addRepoFlags(fs)
	_ = fs.Parse(args)
	r, err := rf.open(ctx)
	if err != nil {
		return err
	}
	defer r.Close()
	sns, err := r.ListSnapshots(ctx)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tTime\tHost\tFiles\tSize\tPaths")
	for _, sn := range sns {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\n", sn.ID.Short(), sn.Time.Local().Format("2006-01-02 15:04:05"),
			sn.Hostname, sn.Stats.Files, humanBytes(sn.Stats.Bytes), strings.Join(sn.Paths, ", "))
	}
	_ = tw.Flush()
	fmt.Printf("%d snapshots\n", len(sns))
	return nil
}

func cmdLs(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ls", flag.ExitOnError)
	rf := addRepoFlags(fs)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: backupzit-agent ls [options] <snapshot-id|latest>")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		fs.Usage()
		return errors.New("snapshot id required")
	}
	r, err := rf.open(ctx)
	if err != nil {
		return err
	}
	defer r.Close()
	sn, err := r.LoadSnapshot(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	var walk func(id repo.ID, prefix string) error
	walk = func(id repo.ID, prefix string) error {
		t, err := r.LoadTree(ctx, id)
		if err != nil {
			return err
		}
		for _, n := range t.Nodes {
			p := prefix + "/" + n.Name
			switch n.Type {
			case repo.NodeDir:
				fmt.Printf("d %12s  %s  %s/\n", "", n.ModTime.Local().Format("2006-01-02 15:04"), p)
				if n.Subtree != nil {
					if err := walk(*n.Subtree, p); err != nil {
						return err
					}
				}
			case repo.NodeFile:
				fmt.Printf("f %12d  %s  %s\n", n.Size, n.ModTime.Local().Format("2006-01-02 15:04"), p)
			case repo.NodeSymlink:
				fmt.Printf("l %12s  %s  %s -> %s\n", "", n.ModTime.Local().Format("2006-01-02 15:04"), p, n.LinkTarget)
			}
		}
		return nil
	}
	return walk(sn.Tree, "")
}

// cliWarn is where the commands print warnings (tests capture it).
var cliWarn io.Writer = os.Stderr

// lockShared takes the shared repository lock backup, restore and check hold
// while they work, like the runs of the console: a prune holds the exclusive
// lock, and without this it could delete what they are about to use.
// The returned function releases it. A point-in-time view (--as-of) is
// read-only and cannot be changed by a prune, so it takes no lock.
// readOnly (restore, check): storage this client may only read (a
// read-only share or key, a write-protected disk) must still restore, so
// when no prune holds the repository but the lock cannot be written, the
// command goes on without one and says so.
func lockShared(ctx context.Context, rf *repoFlags, r *repo.Repository, readOnly bool) (func(), error) {
	if rf.asOf != "" {
		return func() {}, nil
	}
	lock, err := r.Lock(ctx, false, cliLockWait)
	if errors.Is(err, repo.ErrLocked) {
		return nil, fmt.Errorf("the repository is in use by a prune or repair (%w); nothing was changed, try again when it has finished", err)
	}
	if readOnly && errors.Is(err, repo.ErrLockNotWritten) {
		fmt.Fprintf(cliWarn, "warning: no repository lock could be written (%v); going on without one, so do not start a prune of this repository until this has finished\n", err)
		return func() {}, nil
	}
	if err != nil {
		return nil, err
	}
	return func() { _ = lock.Unlock() }, nil
}

func cmdRestore(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	rf := addRepoFlags(fs)
	target := fs.String("target", "", "directory to restore into (required unless --original)")
	original := fs.Bool("original", false, "restore files to their original locations (overwrites existing files)")
	verify := fs.Bool("verify", false, "re-read restored files and compare them with the snapshot")
	var includes multiFlag
	fs.Var(&includes, "include", "restore only this path from the snapshot (repeatable)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: backupzit-agent restore [options] <snapshot-id|latest>")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		fs.Usage()
		return errors.New("snapshot id required")
	}
	if (*target == "") == !*original {
		return errors.New("specify exactly one of --target or --original")
	}
	r, err := rf.open(ctx)
	if err != nil {
		return err
	}
	defer r.Close()
	unlock, err := lockShared(ctx, rf, r, true)
	if err != nil {
		return err
	}
	defer unlock()
	sn, err := r.LoadSnapshot(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	fmt.Printf("restoring snapshot %s from %s\n", sn.ID.Short(), sn.Time.Local().Format("2006-01-02 15:04:05"))
	st, err := restorer.Run(ctx, r, sn, restorer.Options{Target: *target, Include: includes, Verify: *verify, CheckSpace: true})
	if err != nil {
		return err
	}
	fmt.Printf("restored %d files, %d dirs, %d symlinks, %s in %s\n",
		st.Files, st.Dirs, st.Symlinks, humanBytes(st.Bytes), st.Duration.Round(time.Millisecond))
	if *verify {
		fmt.Printf("verified %d files\n", st.FilesVerified)
	}
	if len(st.Errors) > 0 {
		for _, e := range st.Errors {
			fmt.Println("  ", e)
		}
		return fmt.Errorf("restore finished with %d errors", len(st.Errors))
	}
	return nil
}

func cmdCheck(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	rf := addRepoFlags(fs)
	readData := fs.Bool("read-data", false, "download and verify all data (slow)")
	_ = fs.Parse(args)
	r, err := rf.open(ctx)
	if err != nil {
		return err
	}
	defer r.Close()
	unlock, err := lockShared(ctx, rf, r, true)
	if err != nil {
		return err
	}
	defer unlock()
	res, err := checker.Run(ctx, r, checker.Options{ReadData: *readData})
	if err != nil {
		return err
	}
	fmt.Printf("%d snapshots, %d trees, %d data blobs, %d packs\n", res.Snapshots, res.Trees, res.DataBlobs, res.Packs)
	if *readData {
		fmt.Printf("read %d packs, verified %d blobs\n", res.PacksRead, res.BlobsRead)
	}
	for _, w := range res.Warnings {
		fmt.Println("warning:", w)
	}
	for _, e := range res.Errors {
		fmt.Println("ERROR:", e)
	}
	if !res.OK() {
		return fmt.Errorf("check found %d errors", len(res.Errors))
	}
	fmt.Println("no errors found")
	return nil
}

func humanBytes(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}

// parseAsOf accepts RFC 3339 or a local date with optional time.
func parseAsOf(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			if layout == "2006-01-02" {
				t = t.Add(24*time.Hour - time.Second) // end of that day
			}
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid --as-of %q (use e.g. 2026-10-01T14:30)", s)
}

// cmdRepair reads all data under the exclusive lock and takes the damaged
// packs out of the index, so that the next backups store that data again
// (otherwise they keep reusing it). It lists the snapshots that need the
// lost data; they are kept.
func cmdRepair(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("repair", flag.ExitOnError)
	rf := addRepoFlags(fs)
	dry := fs.Bool("dry-run", false, "only check and list what would be taken out")
	_ = fs.Parse(args)
	r, err := rf.open(ctx)
	if err != nil {
		return err
	}
	defer r.Close()
	lock, err := r.Lock(ctx, !*dry, time.Minute)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	// In a dry run the damaged index files stay, and the check lists them
	// again: they are not errors that repair leaves.
	indexErrs := 0
	// Packs the rebuild leaves out are reported like those DropDamagedPacks
	// takes out, with the backups that need their data.
	rep := &repo.RepairResult{}
	if bad := r.DamagedIndexFiles(); len(bad) > 0 {
		if *dry {
			indexErrs = len(bad)
		}
		for _, n := range bad {
			fmt.Println("damaged index file:", n)
		}
		if *dry {
			fmt.Printf("%d damaged index files; run without --dry-run to write a new index from the readable index files and the pack headers\n", len(bad))
		} else {
			rb, err := r.RebuildIndex(ctx)
			if err != nil {
				return fmt.Errorf("rebuild index: %w", err)
			}
			fmt.Printf("wrote a new index for %d packs and moved the damaged index files to index-damaged/\n", rb.Packs)
			for _, p := range rb.Left {
				fmt.Printf("pack %s is damaged and stays out of the index\n", p.Short())
			}
			rep = rb.Repair()
		}
	}
	fmt.Println("reading all data (this takes as long as a data check) ...")
	res, err := checker.Run(ctx, r, checker.Options{ReadData: true})
	if err != nil {
		return err
	}
	for _, e := range res.Errors {
		fmt.Println("ERROR:", e)
	}
	for _, p := range res.Unreadable {
		fmt.Println("not readable from here (left alone; check the network path):", p.String())
	}
	if len(res.Damaged) == 0 && rep.Packs > 0 {
		// The check's errors here are the backups that need the data taken
		// out (listed above), not other problems.
		printTakenOut(rep)
		return nil
	}
	if len(res.Damaged) == 0 {
		fmt.Printf("read %d packs: no damaged pack, nothing to repair\n", res.PacksRead)
		if n := len(res.Errors) - indexErrs; n > 0 {
			return fmt.Errorf("check found %d errors that repair does not fix", n)
		}
		if indexErrs > 0 {
			return fmt.Errorf("%d damaged index files; run without --dry-run to replace them", indexErrs)
		}
		return nil
	}
	for _, p := range res.Damaged {
		fmt.Println("damaged pack:", p.String())
	}
	if *dry {
		affected, err := r.AffectedByPacks(ctx, res.Damaged)
		if err != nil {
			return err
		}
		printAffected(affected)
		fmt.Printf("%d damaged packs; run without --dry-run to take them out of the index\n", len(res.Damaged))
		return nil
	}
	dropped, err := r.DropDamagedPacks(ctx, res.Damaged)
	if err != nil {
		return err
	}
	rep.Merge(dropped)
	printTakenOut(rep)
	return nil
}

// printTakenOut says which packs are out of the index (dropped, or left out
// of the rebuilt index) and which backups need their data.
func printTakenOut(rep *repo.RepairResult) {
	fmt.Printf("took %d packs (%d blobs) out of the index (their files go with the next cleanup); the next backups store that data again\n", rep.Packs, rep.Blobs)
	printAffected(rep)
}

// printAffected lists the backups that need the data of packs out of the
// index (in a dry run: of the packs repair would take out).
func printAffected(rep *repo.RepairResult) {
	for _, sn := range rep.Snapshots {
		fmt.Printf("snapshot %s of %s from %s needs lost data\n", sn.ID.Short(), sn.Hostname, sn.Time.Local().Format("2006-01-02 15:04"))
	}
	if n := len(rep.Unchecked); n > 0 {
		fmt.Printf("%d snapshots could not be read completely from here and are kept (not counted as affected)\n", n)
	}
}
