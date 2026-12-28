package server

import (
	"context"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
)

// Installation scripts (0.83, #207): next to an enrollment code the Agents
// page shows one script for Linux and one for Windows to paste into SSH, an
// elevated PowerShell or an RMM. Each downloads the agent package from this
// console, checks it against the SHA-256 written in the script, installs it
// and enrolls the computer: the steps of the installation over SSH and WinRM
// (deploy.go). Everything it does is readable in it.

// newDownloadKey gives the enrollment token tok a key that downloads the agent
// packages while the token is valid.
func (s *Store) newDownloadKey(ctx context.Context, tok string) (string, error) {
	key := randomID(24)
	ct, err := s.db.Exec(ctx, `UPDATE enrollment_tokens SET download_hash=$2 WHERE token_hash=$1`, hashToken(tok), hashToken(key))
	if err == nil && ct.RowsAffected() == 0 {
		err = ErrNotFound
	}
	return key, err
}

func (s *Store) validDownloadKey(ctx context.Context, key string) bool {
	var ok bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM enrollment_tokens WHERE download_hash=$1 AND expires_at > now())`, hashToken(key)).Scan(&ok)
	return err == nil && ok
}

// servePackage answers a download with the key of an installation script:
// agent installers of the downloads folder only.
func (s *Server) servePackage(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if s.store == nil || s.DistDir == "" || !deployName.MatchString(name) || fileKind(name) == "" || !s.store.validDownloadKey(r.Context(), r.PathValue("token")) {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, filepath.Join(s.DistDir, name))
}

// installScripts are the scripts for an enrollment code; "" for a system
// whose package the console does not offer.
type installScripts struct {
	Linux, Windows string
}

func (s *Server) installScripts(ctx context.Context, tok, code, consoleURL string) (installScripts, error) {
	var out installScripts
	key, err := s.store.newDownloadKey(ctx, tok)
	if err != nil {
		return out, err
	}
	base := strings.TrimRight(consoleURL, "/") + "/api/deploy/" + key + "/"
	deb, debErr := s.agentPackage("deb")
	rpm, rpmErr := s.agentPackage("rpm")
	if debErr == nil || rpmErr == nil {
		out.Linux = linuxScript(base, code, deb, rpm)
	}
	msi, msiErr := s.agentPackage("msi")
	legacy, legacyErr := s.agentPackage("legacy-msi")
	if msiErr == nil || legacyErr == nil {
		out.Windows = windowsScript(base, code, s.CertFingerprint, msi, legacy)
	}
	for _, err := range []error{debErr, rpmErr, msiErr, legacyErr} {
		if err != nil {
			s.log.Info("installation script without a package", "why", err)
		}
	}
	return out, nil
}

// linuxScript installs p (deb or rpm, whichever the system takes). It runs
// under sh -s, so nothing in it may read the script from the input. The
// certificate is not checked while downloading (curl and wget cannot pin the
// console's own one): the SHA-256 is what protects, and the address holds
// only the key for the package.
func linuxScript(base, code string, deb, rpm agentPkg) string {
	choose := func(p agentPkg) string {
		if p.name == "" {
			return "echo 'The console offers no package for this system.' >&2; exit 1"
		}
		return "f=" + shellQuote(p.name) + "; sum=" + p.sum + "; v=" + shellQuote(pkgVersion(p.name))
	}
	return `S=; [ "$(id -u)" = 0 ] || S=sudo
$S sh -s <<'BACKUPZIT'
# BackupZit agent: download from your console, check, install, enroll.
set -eu
[ "$(uname -m)" = x86_64 ] || { echo "The agent needs a 64-bit Intel/AMD system." >&2; exit 1; }
if command -v dpkg >/dev/null 2>&1; then ` + choose(deb) + `
elif command -v rpm >/dev/null 2>&1; then ` + choose(rpm) + `
else echo "Neither dpkg nor rpm found." >&2; exit 1; fi
have=$(backupzit-agent version </dev/null 2>/dev/null) || have=
if [ -n "$v" ] && [ "$have" = "backupzit-agent $v" ]; then echo "version $v is installed already"
` + strings.Replace(olderCheck("$have", "$v"), "if ", "elif ", 1) + `then echo "a newer version is installed and stays: $have"
else
url=` + shellQuote(base) + `$f
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT
if command -v curl >/dev/null 2>&1; then curl -fsSk -o "$t/$f" "$url"
else wget -q --no-check-certificate -O "$t/$f" "$url"; fi
echo "$sum  $t/$f" | sha256sum -c - >/dev/null || { echo "The package is not the one of this script: create a new script in the console." >&2; exit 1; }
echo "package verified"
case "$f" in
*.deb) dpkg -i "$t/$f" </dev/null || { DEBIAN_FRONTEND=noninteractive apt-get install -f -y </dev/null; dpkg -i "$t/$f" </dev/null; } ;;
*) if command -v dnf >/dev/null 2>&1; then dnf install -y "$t/$f" </dev/null; else rpm -U --replacepkgs "$t/$f" </dev/null; fi ;;
esac
fi
out=$(backupzit-agent enroll --if-not-enrolled --replace-removed --code - <<'BZCODE'
` + code + `
BZCODE
)
echo "$out"
systemctl enable backupzit-agent </dev/null
# A running backup goes on when nothing changed.
case "$out" in
*"keeping existing enrollment"*) systemctl start backupzit-agent </dev/null ;;
*) systemctl restart backupzit-agent </dev/null ;;
esac
echo "BackupZit agent installed and enrolled"
BACKUPZIT
`
}

// olderCheck is the beginning of a shell condition ("if ...; "): the agent
// installed, as "backupzit-agent version" names it in have, is newer than
// version v.
func olderCheck(have, v string) string {
	return `if [ -n ` + v + ` ] && printf '%s' "` + have + `" | grep -Eq '^backupzit-agent [0-9]+\.[0-9]+\.[0-9]+' && [ "` + have + `" != "backupzit-agent "` + v + ` ] &&
  [ "$(printf '%s\n%s\n' "` + have + `" "backupzit-agent "` + v + ` | sort -V | tail -n 1)" = "` + have + `" ]; `
}

// pkgVersion is the version in the name of a package; "" when there is none.
func pkgVersion(name string) string { return pkgVersionRE.FindString(name) }

var pkgVersionRE = regexp.MustCompile(`\d+\.\d+\.\d+`)

// windowsScript installs the package for the Windows version. One block, so
// that an error ends all of it when it is pasted; "throw" gives an RMM a
// failure without closing a window it was pasted into. It works from
// PowerShell 2 (Windows 7) on, so no Get-FileHash.
func windowsScript(base, code, fingerprint string, msi, legacy agentPkg) string {
	choose := func(p agentPkg) string {
		if p.name == "" {
			return "throw 'The console offers no package for this Windows version.'"
		}
		return "$name = " + psq(p.name) + "; $sum = '" + strings.ToUpper(p.sum) + "'; $v = " + psq(pkgVersion(p.name))
	}
	return `& {
# BackupZit agent: download from your console, check, install, enroll.
$ErrorActionPreference = 'Stop'
$me = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $me.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { throw 'Run this in PowerShell as administrator.' }
if (-not (Test-Path "$env:SystemRoot\SysWOW64")) { throw 'The agent needs 64-bit Windows.' }
if ([Environment]::OSVersion.Version.Major -ge 10) { ` + choose(msi) + ` }
else { ` + choose(legacy) + ` }
$code = '` + code + `'
$pf = $env:ProgramW6432 # also from a 32-bit PowerShell
if (-not $pf) { $pf = $env:ProgramFiles }
$exe = "$pf\backupzit Agent\backupzit-agent.exe"
$have = ''
if (Test-Path $exe) { $have = [string](& $exe version) }
$newer = $v -and ($have -match '^backupzit-agent (\d+\.\d+\.\d+)') -and ([version]$matches[1] -gt [version]$v)
if ($v -and ($have -eq "backupzit-agent $v")) { "version $v is installed already" }
elseif ($newer) { "a newer version is installed and stays: $have" } else {
$dir = Join-Path "$env:SystemRoot\Temp" ('backupzit-' + [Guid]::NewGuid())
[void](New-Item -ItemType Directory $dir)
$file = Join-Path $dir $name
$oldCheck = [Net.ServicePointManager]::ServerCertificateValidationCallback
$oldTls = [Net.ServicePointManager]::SecurityProtocol
try {
[Net.ServicePointManager]::SecurityProtocol = [Enum]::ToObject([Net.SecurityProtocolType], 3072) # TLS 1.2
# Only the certificate of your console is accepted.
` + psCertPin(fingerprint) + `(New-Object Net.WebClient).DownloadFile(` + psq(base) + ` + $name, $file)
$s = [IO.File]::OpenRead($file)
try { $got = [BitConverter]::ToString([Security.Cryptography.SHA256]::Create().ComputeHash($s)) -replace '-', '' } finally { $s.Close() }
if ($got -ne $sum) { throw 'The package is not the one of this script: create a new script in the console.' }
'package verified'
$log = "$env:SystemRoot\Temp\backupzit-agent-install.log"
$p = Start-Process msiexec.exe -ArgumentList @('/i', ('"' + $file + '"'), '/qn', '/norestart', ('ENROLLCODE="' + $code + '"'), '/l*v', ('"' + $log + '"')) -Wait -PassThru
if ($p.ExitCode -ne 0 -and $p.ExitCode -ne 3010) { throw ('msiexec exit code ' + $p.ExitCode + ', see ' + $log) }
} finally {
[Net.ServicePointManager]::ServerCertificateValidationCallback = $oldCheck
[Net.ServicePointManager]::SecurityProtocol = $oldTls
Remove-Item $dir -Recurse -Force -ErrorAction SilentlyContinue
}
}
$out = [string]($code | & $exe enroll --if-not-enrolled --replace-removed --code -)
if ($LASTEXITCODE -ne 0) { throw 'The agent is installed, but could not enroll.' }
$out
# A running backup goes on when nothing changed.
if ($out -notmatch 'keeping existing enrollment') { Restart-Service backupzit-agent }
'BackupZit agent installed and enrolled'
}
`
}
