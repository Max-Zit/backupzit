package main

import (
	"bytes"
	"context"
	"flag"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// -h prints the defaults of all flags; those from the environment are secrets.
func TestHelpShowsNoSecrets(t *testing.T) {
	for _, n := range []string{"PASSWORD", "SFTP_PASSWORD", "S3_ACCESS_KEY", "S3_SECRET_KEY", "HARDENED_KEY", "SMB_PASSWORD", "AZURE_KEY", "AZURE_SAS"} {
		t.Setenv("BACKUPZIT_"+n, "hidden-"+n)
	}
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	var out bytes.Buffer
	fs.SetOutput(&out)
	rf := addRepoFlags(fs)
	fs.PrintDefaults()
	if strings.Contains(out.String(), "hidden-") {
		t.Error("the help shows a secret:\n" + out.String())
	}
	if err := fs.Parse(nil); err != nil || rf.password != "hidden-PASSWORD" || rf.opts.AzureSAS != "hidden-AZURE_SAS" {
		t.Error("the values of the environment are not used", err)
	}
}

// "pve backup 100" backed up every guest.
func TestVMBackupRefusesArguments(t *testing.T) {
	for _, f := range []func(context.Context, []string) error{cmdVMware} {
		if err := f(context.Background(), []string{"backup", "100"}); err == nil || !strings.Contains(err.Error(), "--vmid") {
			t.Error(err)
		}
	}
}

func TestStopSignals(t *testing.T) {
	if !slices.Contains(stopSignals([]string{"pve", "backup"}), os.Signal(syscall.SIGTERM)) {
		t.Error("SIGTERM ends a backup without removing its snapshot")
	}
	if slices.Contains(stopSignals([]string{"service", "run"}), os.Signal(syscall.SIGTERM)) {
		t.Error("the service handles SIGTERM itself")
	}
}
