# Security policy

## Supported versions

Security fixes are released for the newest BackupZit version. Consoles check for updates and install signed releases from *Settings → Updates*; agents are updated from the *Agents* page.

## Reporting a vulnerability

Please report security problems privately, not in a public issue:

1. Open the [Security tab](https://github.com/Max-Zit/backupzit/security) of this repository.
2. Click **Report a vulnerability** and describe the problem, the affected version and how to reproduce it.

We confirm reports within a few working days, fix confirmed problems in a new release and credit the reporter in the release notes unless they prefer otherwise.

## What to know when you set it up

- **The console controls the agents.** Whoever controls the console — an administrator account or the console server itself — can run backups, restores that overwrite files and the commands of jobs as root or SYSTEM on every agent. Protect it like other systems with that reach: two-factor sign-in, four-eyes approval, web access only from the administrators' network, and the console server patched and not shared with other services.
- **Machines on one storage target share it.** Agents that back up to the same target use its credentials and its recovery key, so root or SYSTEM on one of them can read the other machines' backups there and, without immutable storage, delete them. Use immutable storage (the hardened repository or S3 Object Lock), so a compromised machine cannot delete backups, and separate targets with their own account and key for machines that must not trust each other.
- **An agent cannot claim to be another kind of machine.** Since 0.71 the operating system family of an agent is fixed at its first report: job groups ("all Windows computers", Hyper-V clusters) ignore a later claim of another system, which is audited and reported. A Hyper-V cluster job only uses nodes that a trusted node lists or that a user confirmed.
- **The agent's secret is never handed out from backups.** Since 0.71 file backups leave the agent's `agent.json` out, and the console never downloads or restores it file by file from any backup (file browser, disk images, VMs), so a user with the restore role cannot take over an agent and its storage credentials. System, disk image and VM backups keep it, so a whole-machine restore comes back enrolled. Adding or changing the commands of a job asks for the password or two-factor code. Since 0.72 short (8.3) names in a source do not get around this, and the console's own `server.env` (database password) is downloaded or restored from a backup only by administrators. Since 0.75 this admin-only rule covers all of the console's secrets: `/etc/backupzit/server.env` and, in `/var/lib/backupzit`, the secrets key, the certificate and ACME keys, the embedded database `pgdata` and the initial admin password, also inside container volumes and for file downloads and restores from disk images. This is defence in depth, not a boundary: a whole-machine or whole-VM restore of the console host brings everything back, so restore permissions for that host should only go to people trusted with the console itself.
- **Downloads of whole-machine data ask again.** Since 0.73 downloading files from disk image, VM, system and Proxmox container backups asks for the password or two-factor code (single sign-on users: a sign-in in the last 10 minutes); one confirmation covers that session's downloads for 5 minutes. A stolen session alone cannot carry registry hives, `NTDS.dit` or `/etc/shadow` out of the backups. Downloads from ordinary file backups are unchanged. Since 0.85 the same confirmation is needed in the console to restore single files of such backups into a folder, to add a storage target (with four-eyes approval a second administrator approves it) and to remove one, whose recovery key the console holds. The REST API cannot ask: its restores need a token with the restore right, so give that right sparingly. A page left open shows the sign-in page as soon as its session ends, and comes back to the same page after the sign-in. Switching off the Proxmox replica of a VM job waits for a second administrator when four-eyes approval is on.
- **Recovery media trust only themselves.** Since 0.85 a recovery medium uses the connection settings (`recovery.json`) on itself without a question; settings found on any other drive are shown and used only after a yes, because every user of a computer can put a file on its disks. The Linux recovery system starts only its own system image, and an agent on a recovery medium never runs the commands of jobs. Make media built with older versions again.
- **A hardened repository is updated on its own server only.** `backupzit-repo update` (0.85) and the install script check the signature of the release; neither the console nor an access key can start an update.
- **A VM restored on another hypervisor is always a new VM.** Since 0.74 a restore to another platform never overwrites, renames or removes an existing VM, disk or file; names and settings read from the backup are checked before they reach the target's tools, and a VMware restore refuses a datastore it would fill (a full datastore pauses every VM on it).
- **An agent that copies for another uses its storage.** A copy job run by another agent than the source job's (0.64) gives that agent the source storage's credentials and recovery key for each run, as if it backed up there itself. Choose only agents you trust as much as the source machines, such as the agent on the console server; the choice is recorded in the audit log. Since 0.72 only users with the storage permission choose that agent.
- **The console backup has its own key.** Since 0.69 the backup of the console (database, `secrets.key`, certificate keys) is encrypted with the console backup key, which no agent receives, not with the storage's recovery key; since 0.70 in a repository of its own with its own master key (the first 0.70 console backup starts it and deletes the older console backups). Keep that key with the recovery sheets: restoring the console needs it. Showing it, a recovery key or a recovery sheet, and creating enrollment or recovery codes ask for the administrator's password or two-factor code first.
- **A suspicious backup pauses more than retention.** When a backup looks like ransomware or mass deletion, the job removes no older backups, copy jobs after each backup and replication do not start, and copy jobs remove no older copies until someone has checked the machine.
- **Bucket versioning alone does not protect backups.** Since 0.72 a delete on an S3 bucket with versioning but without Object Lock removes every version of the object, so a bad prune or a compromised agent with the storage credentials deletes the data for good. Only S3 Object Lock or the hardened repository keep backups that a machine or a user tries to delete.
- **A Microsoft 365 restore needs a sign-in each time.** The app registration of the backup can only read. A restore into the tenant (0.80) uses a second registration with delegated permissions and no secret: someone signs in at Microsoft for each restore, and the agent keeps that sign-in only in its memory and forgets it afterwards. Microsoft does not end it then, so after a restore revoke the sessions of the restore account and block its sign-in: whoever controlled the agent during the restore could have copied it. BackupZit only adds, always in new places, and refuses every other call. Microsoft has no permission that only allows adding, though, so while a restore runs, a compromised agent or console could delete what the restore account can reach. Use an account without administrator roles, give it access only to what is being restored, and take the access away afterwards.
- **A FullZit connection has narrow rights.** Its tokens (0.80) can read, and if the administrator allows it run, test, check, enable and disable jobs, and create jobs from job templates. They cannot delete backups or change settings. They restore only with a right of its own (0.84, off by default): named files of file backups into a new folder beside the original, which never overwrites anything, each approved by an administrator unless that is turned off; on another computer only after an administrator approved the two computers, into a folder only administrators can open. File contents never pass through the API. End a connection under *Settings*; its tokens stop at once.
- **A directory account belongs to a person, not to a name.** Since 0.84 LDAP and single sign-on accounts are tied to the permanent identifier the directory gives (objectGUID, entryUUID, the provider's subject). Several spellings of a name are one account, and somebody new with an old name does not get the former person's account.
- **A locked restore point is kept by the console, not by the storage.** Nothing in BackupZit removes it (0.84), and an agent's report cannot end the lock. Somebody with the storage's own credentials still can, except on immutable storage, whose protection the console extends for locked restore points every day.
- **The restore role writes as root.** A restore runs as root or SYSTEM on the agent and can overwrite any file there, so in practice the restore role can change every agent it may restore to. Give it only to people you would trust with administrator access on those machines.

## How releases are protected

- Every release is signed with the BackupZit release key; consoles verify the signature and checksums before installing an update. Agents download updates only from their console over the pinned connection. Since 0.56 they install an update only if the installer is in the list of agent installers signed with the release key (checked with the key built into the agent) and is newer than the agent; a changed installer on the console is refused. Older agents check only the SHA-256 checksum the console gives.
- Release packages are built from tagged commits of this repository; the appliance and recovery images carry a written source offer (`SOURCE-CODE.txt`).

## How BackupZit is tested

**On every change (GitHub Actions, results in the [Security tab](https://github.com/Max-Zit/backupzit/security)):**

| Check | What it finds |
|---|---|
| [CI](https://github.com/Max-Zit/backupzit/actions/workflows/ci.yml): `go vet` and the full test suite on Linux, build for Windows | regressions; the tests run the console against an embedded PostgreSQL and in-process SFTP, S3 and vSphere simulators |
| The whole test suite again with the Go **race detector** | data races between backups, schedules and web requests |
| **Fuzzing** of every parser that reads untrusted input: repository pack headers, index files and compressed blobs, VMX files and datastore paths, VMFS/LVM metadata, update manifests and signatures, enrollment codes, snapshot paths, network files, hardened-repository object names and access-key files, schedules, redirect targets, SSO state, MFA tokens, SAML metadata and responses, and uploaded certificates | crashes, memory exhaustion and checks that can be bypassed |
| [gosec](https://github.com/securego/gosec) for Linux, Windows and macOS | insecure Go patterns: command execution, file permissions, weak cryptography; every accepted finding carries a written reason in the code |
| [staticcheck](https://staticcheck.dev/) for Linux, Windows and macOS (the macOS menu bar app on a Mac) | bugs and dead code |
| [govulncheck](https://go.dev/doc/security/vuln/) | known vulnerabilities in Go and in the dependencies the code actually calls |
| [CodeQL](https://codeql.github.com/) (Go, JavaScript, workflows) | injection, path traversal, unsafe redirects and other data-flow bugs |
| [Dependabot](https://docs.github.com/code-security/dependabot) | vulnerable or outdated Go modules and actions |
| Secret scanning with push protection | credentials committed by mistake |
| [OpenSSF Scorecard](https://scorecard.dev/viewer/?uri=github.com/Max-Zit/backupzit) | supply-chain practices of the repository |

The release branch accepts only commits that pass the build, tests, race detector, fuzzing, gosec, staticcheck and govulncheck.

**Before every release (in a test lab, on the exact release candidate):**

| Check | What it finds |
|---|---|
| [Semgrep](https://semgrep.dev/) (Go, JavaScript, secrets, OWASP Top 10 rules) | injection, XSS, insecure cookies, open redirects |
| [Trivy](https://trivy.dev/) | vulnerable dependencies, secrets and misconfigurations |
| [Gitleaks](https://gitleaks.io/) | secrets in the whole git history |
| [OWASP ZAP](https://www.zaproxy.org/) full scan, signed in as an administrator | XSS, SQL injection, CSRF, path traversal and header problems in the running console |
| Role probes and a crawl of every page as administrator, operator, restore operator and viewer | every write or admin route refuses roles that may not use it; forms and saved values work in every role and language |
| Appliance image: Trivy over its operating-system packages, a [Lynis](https://cisofy.com/lynis/) hardening audit, [testssl.sh](https://testssl.sh/) on the console port and [Nuclei](https://github.com/projectdiscovery/nuclei) | outdated packages, weak OS settings, TLS problems, known exposures |
| [OpenVAS / Greenbone](https://www.greenbone.net/) and nmap, when the network side of the appliance changes | network-level vulnerabilities and open ports |
| End-to-end QA on real systems | backups and restores of every supported source (Windows, Linux, Proxmox VE, Hyper-V and Hyper-V clusters, VMware ESXi and vCenter, SQL Server, PostgreSQL, MariaDB, NAS, Microsoft 365) to every storage type, roles, LDAP/SSO, API. Restoring into a Microsoft 365 tenant has been tested only against simulated Microsoft servers so far |

Findings are fixed before the release; accepted risks are documented in the release notes.
