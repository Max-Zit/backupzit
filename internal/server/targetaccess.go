package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Changing the access data of a storage target (0.67): a rotated password,
// key or token is entered on the target's "Change credentials" page instead of
// creating the target again (which would start new repositories). The
// location (URL) stays, so the jobs, backups and runs of the target stay
// connected to it; only the secrets and settings that say how to sign in
// change. Fields left empty keep their value, and secrets are never shown.
// The new data is tested before it is saved (on the console, unless the
// target is reachable by agents only), the change needs the user's password
// (or two-factor code) again, and the audit log records which fields
// changed, never their values. Agents get the new data with their next run.

// accessChange is what the credentials form changes; empty: unchanged.
type accessChange struct {
	SFTPPassword, SFTPKey, SFTPHostKey string
	S3AccessKey, S3SecretKey, S3Region string
	SMBPassword, SMBDomain             string
	AzureSecret, AzureAuth             string // AzureAuth: "key" or "sas"
	HardenedKey, HardenedFingerprint   string
}

func accessFromForm(r *http.Request) accessChange {
	f := func(name string) string { return strings.TrimSpace(r.FormValue(name)) }
	return accessChange{
		// A password may begin or end with a space: kept as typed.
		SFTPPassword: r.FormValue("sftp_password"), SFTPKey: f("sftp_key"), SFTPHostKey: f("sftp_host_key"),
		S3AccessKey: f("s3_access_key"), S3SecretKey: f("s3_secret_key"), S3Region: f("s3_region"),
		SMBPassword: r.FormValue("smb_password"), SMBDomain: f("smb_domain"),
		AzureSecret: strings.TrimPrefix(f("azure_secret"), "?"), AzureAuth: f("azure_auth"),
		HardenedKey: f("hardened_key"), HardenedFingerprint: f("hardened_fingerprint"),
	}
}

// apply returns t with the changed fields and the names of those fields
// (for the audit log), or an error for a value the kind does not take.
func (c accessChange) apply(t Target) (Target, []string, error) {
	var changed []string
	set := func(dst *string, v, name string) {
		if v != "" && v != *dst {
			*dst = v
			changed = append(changed, name)
		}
	}
	switch t.Kind {
	case "sftp":
		if c.SFTPKey != "" {
			if !strings.Contains(c.SFTPKey, "PRIVATE KEY") {
				return t, nil, errors.New("the private key must be in OpenSSH or PEM format (-----BEGIN … PRIVATE KEY-----)")
			}
			set(&t.SFTPKey, c.SFTPKey, "private key")
		}
		set(&t.SFTPPassword, c.SFTPPassword, "password")
		if c.SFTPHostKey != "" && !strings.HasPrefix(c.SFTPHostKey, "SHA256:") {
			return t, nil, errors.New("the host key fingerprint looks like SHA256:…")
		}
		set(&t.SFTPHostKey, c.SFTPHostKey, "host key fingerprint")
	case "s3":
		if (c.S3AccessKey == "") != (c.S3SecretKey == "") {
			return t, nil, errors.New("enter the access key and the secret key together")
		}
		set(&t.S3AccessKey, c.S3AccessKey, "access key")
		set(&t.S3SecretKey, c.S3SecretKey, "secret key")
		set(&t.S3Region, c.S3Region, "region")
	case "smb":
		set(&t.SMBPassword, c.SMBPassword, "password")
		set(&t.SMBDomain, c.SMBDomain, "domain")
	case "azure":
		if c.AzureSecret != "" {
			if c.AzureAuth == "sas" {
				if t.AzureSAS != c.AzureSecret || t.AzureKey != "" {
					t.AzureSAS, t.AzureKey = c.AzureSecret, ""
					changed = append(changed, "SAS token")
				}
			} else if t.AzureKey != c.AzureSecret || t.AzureSAS != "" {
				t.AzureKey, t.AzureSAS = c.AzureSecret, ""
				changed = append(changed, "account key")
			}
		}
	case "hardened":
		if c.HardenedFingerprint != "" && !strings.HasPrefix(c.HardenedFingerprint, "SHA256:") {
			return t, nil, errors.New("the certificate fingerprint looks like SHA256:…")
		}
		set(&t.HardenedKey, c.HardenedKey, "access key")
		set(&t.HardenedFingerprint, c.HardenedFingerprint, "certificate fingerprint")
	default:
		return t, nil, errors.New("this storage has no access data: a local or USB disk is reached by its agent")
	}
	return t, changed, nil
}

// UpdateTargetAccess saves the access data of t (its location stays).
func (s *Store) UpdateTargetAccess(ctx context.Context, t Target) error {
	s.encryptTarget(&t)
	_, err := s.db.Exec(ctx, `UPDATE storage_targets SET sftp_password=$2, sftp_key=$3, sftp_host_key=$4, s3_access_key=$5, s3_secret_key=$6,
		s3_region=$7, smb_password=$8, smb_domain=$9, azure_key=$10, azure_sas=$11, hardened_key=$12, hardened_fingerprint=$13 WHERE id=$1`,
		t.ID, t.SFTPPassword, t.SFTPKey, t.SFTPHostKey, t.S3AccessKey, t.S3SecretKey, t.S3Region, t.SMBPassword, t.SMBDomain,
		t.AzureKey, t.AzureSAS, t.HardenedKey, t.HardenedFingerprint)
	return err
}

// handleTargetAccessPage serves GET /targets/{id}/access.
func (s *Server) handleTargetAccessPage(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := pathID(r)
	t, err := s.store.GetTarget(r.Context(), id)
	if err != nil || localTarget(t) {
		http.NotFound(w, r)
		return
	}
	s.render(w, r, "target_access", pageData{Title: "Change credentials", Nav: "targets", User: user, Data: map[string]any{"Target": t, "AzureSAS": t.AzureSAS != ""}})
}

// handleTargetAccess serves POST /targets/{id}/access.
func (s *Server) handleTargetAccess(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	back := fmt.Sprintf("/targets/%d/access", id)
	old, err := s.store.GetTarget(r.Context(), id)
	if err != nil || localTarget(old) {
		http.NotFound(w, r)
		return
	}
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	t, changed, err := accessFromForm(r).apply(old)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	l := requestLanguage(r)
	if len(changed) == 0 {
		redirectMsg(w, r, back, l.T("Nothing changed: the fields were empty or the same as before."))
		return
	}
	// Tested before it is saved: wrong data never replaces working data.
	note := ""
	if t.AgentsOnly {
		note = " " + l.T("It is reachable by agents only, so the console did not test it: use Test from an agent.")
	} else {
		ok, _, terr := testTargetLock(r.Context(), t)
		if terr != nil {
			s.logTestFailure(t, "", terr)
		}
		if _, terr = targetTestMessage(l, t.Name, "", ok, terr); terr != nil {
			redirectErr(w, r, back, fmt.Errorf("%s %w", l.T("Not saved: the storage cannot be reached with the new access data."), terr))
			return
		}
	}
	if err := s.store.UpdateTargetAccess(r.Context(), t); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.audit(r, "storage.access", "%s: changed %s", t.Name, strings.Join(changed, ", "))
	redirectMsg(w, r, "/targets", l.T("Credentials of %s saved; backups, copies and restores use it from their next run.", t.Name)+note)
}
