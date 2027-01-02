// Package server implements the BackupZit management console: the web UI
// for administrators and the HTTPS API that agents poll.
package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/pve"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

//go:embed templates/*.html templates/docs
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

const sessionCookie = "bz_session"

// Server is the management console.
type Server struct {
	// proxySeen is when a request from this machine last carried
	// X-Forwarded-For while no reverse proxy is set (A20, unix seconds);
	// proxyLogged when that was last logged.
	proxySeen, proxyLogged atomic.Int64
	// pending are connections waiting for the user to confirm the machine's
	// identity (B3).
	pending     *pendingStore
	pendingOnce sync.Once
	// consoleBackupMu: one console backup at a time (the daily one and
	// Backup now share the staging folder, S13).
	consoleBackupMu sync.Mutex
	// consoleBackups is 1 while it runs: an update must not cut it off.
	consoleBackups atomic.Int32
	// apiJobsMu: one job from a template at a time through the API, so the
	// daily limit and the Idempotency-Key hold (jobtemplates.go).
	apiJobsMu sync.Mutex
	// fileRestoreMu: the same for file restores, which read the backup first.
	fileRestoreMu sync.Mutex
	// connectWrong counts wrong codes of FullZit connections (connect.go).
	connectWrong connectLimiter
	// ldapTokens caches the directory checks of API tokens (B8).
	ldapTokens ldapTokenCache
	seen       seenURL // the address users open the console with (ConsoleURL)
	store      *Store
	// dups finds agent enrollments used by two machines at once.
	// agentNotices bounds the notices one agent can cause (agentnotices.go).
	agentNotices noticeLimit
	dups         *dupTracker
	// repoVersions: what the hardened repositories run (repoversion.go).
	repoVersions repoVersions
	// noJob caches the dashboard's VM backups without a job (#73).
	noJob noJobCache
	// deploys are agent installations started from the console.
	deploys    *deployer
	deployOnce sync.Once
	// shaCache holds SHA-256 sums of installers offered as agent updates.
	shaCache sync.Map
	guard    *loginGuard
	web      *webTLS
	upd      *updater
	access   webAccessCache
	// syslog sends audit entries out; auditState is the last chain check.
	syslog     *syslogSender
	auditState atomic.Pointer[AuditIntegrity]
	dataDir    string
	log        *slog.Logger
	// AgentPort is the port agents connect to (of the main listener).
	AgentPort string
	// InitialPasswordFile holds the generated first password of "admin"
	// (removed when the password is changed).
	InitialPasswordFile string
	// CertFingerprint is shown in enrollment instructions.
	CertFingerprint string
	// PublicURL is how agents reach the server, e.g. https://backup.example.com:8443
	PublicURL string
	// DistDir holds agent installers offered for download.
	DistDir      string
	PollInterval int
	Version      string
	// LogFile is the server's rotated log file ("" when it logs to stdout
	// only).
	LogFile string
	// UpdatedFrom is the version this console ran before a new container
	// image started on it ("" otherwise).
	UpdatedFrom string

	// pageSrc is the source of each page per language (language -> page ->
	// file); pages holds those parsed so far. A page is parsed the first time
	// it is shown in a language: all 14 languages parsed at start took about
	// 440 MB, most of it for languages nobody uses.
	pageSrc map[string]map[string]string
	pagesMu sync.Mutex
	pages   map[string]map[string]*template.Template
	// inventoryWanted holds the agents asked to send their inventory with
	// their next poll (Refresh on the Agents page).
	inventoryWanted sync.Map
	// Notifier is triggered when a run finishes (optional).
	Notifier *Notifier
	cache    *repoCache
	// cleanups are running deletions of a removed agent's backups.
	cleanups sync.WaitGroup
	// extending: the protection of locked restore points is being extended.
	extending atomic.Bool
	// background counts those of cleanups that an update must not cut off.
	background atomic.Int32
	// live is the progress of running runs reported by the agents.
	live liveProgress
	// relay holds the storage reads waiting for agents (relay.go, #63).
	relay relayHub
	// keyQuestions are the open challenges to security keys (factors.go).
	keyQuestions keyChallenges
	// retentionSkips says why a run was handed out without its retention
	// (run ID → text, see skipRetention).
	retentionSkips sync.Map
	// clocks is how far the agents' clocks are off.
	clocks    clockTracker
	sessCache sessionCache
	clock     func() time.Time // replaceable in tests
}

// New creates a server.
func New(store *Store, log *slog.Logger) (*Server, error) {
	s := &Server{store: store, log: log, PollInterval: 30, Version: "dev", cache: newRepoCache(), clock: time.Now, dups: newDupTracker()}
	s.cache.relay = s.relayOpen
	if log != nil {
		repo.SetLockLog(func(msg string, kv ...any) { log.Warn(msg, kv...) })
	}
	s.guard = newLoginGuard(store, func() time.Time { return s.clock() })
	s.guard.onBlock = s.notifyBlock
	if err := s.loadTemplates(); err != nil {
		return nil, err
	}
	return s, nil
}

// releaseVersion is a version number of a release ("0.63.0"), which has a
// tag in the repository; development builds ("dev", "0.63.0-3-gabc") do not.
var releaseVersion = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

// sourceURL is where the source code of console version v is: the tag of
// the release, or the repository for a development build (AGPLv3, plan
// item I).
func sourceURL(v string) string {
	const repo = "https://github.com/Max-Zit/backupzit"
	if releaseVersion.MatchString(v) {
		return repo + "/tree/v" + v
	}
	return repo
}

var funcs = template.FuncMap{
	// sourceurl links the footer's licence to the source code of the
	// running version.
	"sourceurl": sourceURL,
	// zone names the console server's time zone, e.g. "CEST, UTC+02:00".
	"zone": func() string { return time.Now().Format("MST, UTC-07:00") },
	// clock, ago, ts, nextrun: English here; langFuncs replaces them with
	// the page language's (datetime.go).
	"clock":      func() map[string]any { return clockData(languages[0]) },
	"ago":        func(t any) string { return agoText(languages[0], t) },
	"canDecide":  canDecide,
	"samePerson": samePerson,
	"ts":         func(t any) string { return tsText(languages[0], t) },
	"bytes":      humanBytes,
	"twice":      func(n uint64) uint64 { return 2 * n },
	"ratio":      compressionRatio,
	"saved":      dedupSaved,
	"signedbytes": func(f float64) string {
		if f < 0 {
			return "−" + humanBytes(uint64(-f))
		}
		return "+" + humanBytes(uint64(f))
	},
	"join": strings.Join,
	// lockeduntil is when restore points of t whose job last backed up at
	// newest stay locked at least (S3 Object Lock days; zero: not known, as
	// on a hardened repository, whose period only its server knows; B2).
	"lockeduntil": func(t Target, newest time.Time) time.Time {
		if t.S3LockDays <= 0 {
			return time.Time{}
		}
		return newest.AddDate(0, 0, t.S3LockDays)
	},
	"days": days,
	"sub":  func(a, b int) int { return a - b },
	"pct":  func(f float64) string { return fmt.Sprintf("%.1f", f) },
	"fx":   func(f float64) string { return fmt.Sprintf("%.1f", f) },
	"dur": func(d time.Duration) string {
		if d < time.Minute {
			return d.Round(time.Second).String()
		}
		return d.Round(time.Minute).String()
	},
	"initial": func(s string) string {
		for _, r := range s {
			return strings.ToUpper(string(r))
		}
		return "?"
	},
	"derefID": derefID,
	"deref": func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	},
	"short": func(s string) string {
		if len(s) > 8 {
			return s[:8]
		}
		return s
	},
	"nextrun":  func(stored string) string { return nextRunText(languages[0], stored) },
	"schedule": DescribeSchedule,
	"imagesel": DescribeImageSelection,
	"vmsel": func(paths []string, exclude ...[]string) string {
		return describeVMSelection(languages[0], paths, exclude...)
	},
	// missingsel: the ticked VM IDs the host does not list now (migrated to
	// another node, renamed host, not reported yet). They stay ticked in the
	// job form, so that saving the form for another change does not drop
	// them from the job.
	"missingsel": func(sel []string, gs []pve.Guest) []string {
		var out []string
		for _, id := range sel {
			if id == "" || id == "*" {
				continue
			}
			if !slices.ContainsFunc(gs, func(g pve.Guest) bool { return strconv.Itoa(g.VMID) == id }) {
				out = append(out, id)
			}
		}
		return out
	},
	// guests of one kind: "lxc" for Proxmox containers, "vm" for the others.
	"guestsof": func(kind string, gs []pve.Guest) []pve.Guest {
		var out []pve.Guest
		for _, g := range gs {
			if (g.Type == "lxc") == (kind == "lxc") {
				out = append(out, g)
			}
		}
		return out
	},
	"bytes64": func(n int64) string { return humanBytes(uint64(n)) },
	"upper":   strings.ToUpper,
	"seq":     func(n int) []int { return make([]int, n) },
	"deref64": func(p *int64) int64 {
		if p == nil {
			return 0
		}
		return *p
	},
	"deref2": func(p *int) int {
		if p == nil {
			return 0
		}
		return *p
	},
	"markdown": markdownHTML,
	// partref addresses a partition of disk image img of a backup (browse links).
	"partref": imaging.PartRef,
	"partkind": func(gpt string, mbr uint8) string {
		return imaging.Partition{GPTType: gpt, MBRType: mbr}.Kind()
	},
	"kindtitle":     kindTitleEN,
	"stopquestion":  func(k string) string { return k }, // per language: i18n.go
	"crossplatform": crossPlatformLabel,
	"skew":          func(d time.Duration) string { return skewShort(languageByCode("en"), d) },
	"groupscope":    groupScopeTitle,
	"everyChoices":  everyChoices, "minutesText": minutesText, "jobkind": jobKindTitle,
	"has": func(list []string, v string) bool { return slices.Contains(list, v) },
	// list makes a slice of its arguments, e.g. for option lists.
	"list":  func(v ...int) []int { return v },
	"hasID": func(ids []int64, id int64) bool { return slices.Contains(ids, id) },
	"hours": func() []int {
		h := make([]int, 24)
		for i := range h {
			h[i] = i
		}
		return h
	},
	"monthdays": func() []int {
		d := make([]int, 28)
		for i := range d {
			d[i] = i + 1
		}
		return d
	},
	// weekdays in display order, Monday first.
	"weekdays": func() []struct {
		Num  int
		Name string
	} {
		return []struct {
			Num  int
			Name string
		}{{1, "Mon"}, {2, "Tue"}, {3, "Wed"}, {4, "Thu"}, {5, "Fri"}, {6, "Sat"}, {0, "Sun"}}
	},
}

// scheduleFromForm builds a schedule from the job form fields.
func scheduleFromForm(r *http.Request) (string, error) {
	sc := Schedule{Kind: r.FormValue("sched_kind")}
	if sc.Kind == "" {
		sc.Kind = SchedManual
	}
	for _, d := range r.Form["sched_days"] {
		if n, err := strconv.Atoi(d); err == nil {
			sc.Days = append(sc.Days, n)
		}
	}
	switch sc.Kind {
	case SchedDaily:
		for _, t := range r.Form["sched_time"] {
			if t = strings.TrimSpace(t); t != "" {
				sc.Times = append(sc.Times, t)
			}
		}
		if len(sc.Days) == 0 {
			return "", errors.New("select at least one day")
		}
	case SchedInterval:
		sc.EveryMinutes, _ = strconv.Atoi(r.FormValue("sched_every"))
		if r.FormValue("sched_window") == "on" {
			sc.FromHour, _ = strconv.Atoi(r.FormValue("sched_from"))
			sc.ToHour, _ = strconv.Atoi(r.FormValue("sched_to"))
		}
		if len(sc.Days) == 0 {
			return "", errors.New("select at least one day")
		}
	case SchedMonthly:
		sc.DayOfMonth, _ = strconv.Atoi(r.FormValue("sched_dom"))
		sc.Times = []string{r.FormValue("sched_month_time")}
	case SchedChain:
		sc.AfterJob, _ = strconv.ParseInt(r.FormValue("sched_after_job"), 10, 64)
		sc.AfterAny = r.FormValue("sched_after_any") == "on"
	}
	if err := sc.Validate(); err != nil {
		return "", err
	}
	return sc.Encode(), nil
}

// fileExists reports whether the embedded templates hold a file.
func fileExists(name string) bool {
	_, err := fs.Stat(templateFS, name)
	return err == nil
}

func (s *Server) loadTemplates() error {
	s.pageSrc = map[string]map[string]string{}
	s.pages = map[string]map[string]*template.Template{}
	entries, err := fs.ReadDir(templateFS, "templates")
	if err != nil {
		return err
	}
	// One set per language: T and the text helpers are bound to it.
	for _, l := range languages {
		s.pageSrc[l.Code] = map[string]string{}
		s.pages[l.Code] = map[string]*template.Template{}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() {
				continue // docs/<language>: translated guide pages
			}
			// Files starting with "_" hold templates shared by several pages.
			if name == "layout.html" || strings.HasPrefix(name, "_") {
				continue
			}
			src := "templates/" + name
			// The user guide is translated page by page; a page without a
			// translation is shown in English.
			if strings.HasPrefix(name, "doc_") && l.Code != "en" {
				if tr := "templates/docs/" + l.Code + "/" + name; fileExists(tr) {
					src = tr
				}
			}
			s.pageSrc[l.Code][strings.TrimSuffix(name, ".html")] = src
		}
	}
	// The login page is parsed now, so that a broken template set shows at
	// start, not at the first sign-in.
	if _, err := s.parsePage("en", "login"); err != nil {
		return err
	}
	return nil
}

// page returns the template of a page in a language, parsing it the first
// time it is needed.
func (s *Server) page(lang, name string) (*template.Template, bool) {
	t, err := s.parsePage(lang, name)
	if err != nil {
		if s.log != nil {
			s.log.Error("page template", "page", name, "language", lang, "err", err)
		}
		return nil, false
	}
	return t, t != nil
}

func (s *Server) parsePage(lang, name string) (*template.Template, error) {
	s.pagesMu.Lock()
	defer s.pagesMu.Unlock()
	if t := s.pages[lang][name]; t != nil {
		return t, nil
	}
	src, ok := s.pageSrc[lang][name]
	if !ok {
		return nil, nil
	}
	l := languageByCode(lang)
	t, err := template.New("layout.html").Funcs(funcs).Funcs(langFuncs(l)).ParseFS(templateFS, "templates/layout.html", "templates/_*.html", src)
	if err != nil {
		return nil, fmt.Errorf("template %s: %w", src, err)
	}
	s.pages[lang][name] = t
	return t, nil
}

// Handler returns the HTTP handler for UI and agent API.
// Handler serves the console on the web port.
func (s *Server) Handler() http.Handler { return s.handler(false) }

// MainHandler serves the agents' port (8443), which also has the web
// console unless Settings → Sign-in & security limits it to agents.
func (s *Server) MainHandler() http.Handler { return s.handler(true) }

func (s *Server) handler(main bool) http.Handler {
	mux := http.NewServeMux()

	s.registerAPI(mux)

	// Agent API
	mux.HandleFunc("POST "+api.PathEnroll, s.handleEnroll)
	mux.HandleFunc("POST "+api.PathPoll, s.agentAuth(s.handlePoll))
	mux.HandleFunc("GET /api/deploy/{token}/{name}", s.handleDeployDownload)
	mux.HandleFunc("GET "+api.PathDownloadPrefix+"{file}", s.agentAuth(s.handleAgentDownload))
	mux.HandleFunc("POST "+api.PathRelayNext, s.agentAuth(s.handleRelayNext))
	mux.HandleFunc("POST "+api.PathRelayReplyPrefix+"{id}", s.agentAuth(s.handleRelayReply))
	mux.HandleFunc("POST "+api.PathJobRunPrefix+"{id}/run", s.agentAuth(s.handleAgentJobRun))
	mux.HandleFunc("POST "+api.PathRunsPrefix+"{id}/finish", s.agentAuth(s.handleRunFinish))
	mux.HandleFunc("POST "+api.PathRunsPrefix+"{id}"+api.PathRunKeep, s.agentAuth(s.handleRunKeep))
	mux.HandleFunc("POST "+api.PathRunsPrefix+"{id}/log", s.agentAuth(s.handleAgentLogUpload))

	// UI
	static, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(static))))
	mux.HandleFunc("GET /login", s.handleLoginPage)
	mux.HandleFunc("POST /login", s.handleLogin)
	mux.HandleFunc("POST /lang", s.handleLanguage)
	mux.HandleFunc("GET /login/2fa", s.handleLogin2FA)
	mux.HandleFunc("POST /login/2fa", s.handleLogin2FA)
	mux.HandleFunc("POST /login/2fa/key/start", s.handleLoginKeyStart)
	mux.HandleFunc("GET /login/sso", s.handleSSOStart)
	mux.HandleFunc("GET /login/sso/callback", s.handleOIDCCallback)
	mux.HandleFunc("POST /login/sso/acs", s.handleSAMLACS)
	mux.HandleFunc("GET /login/sso/metadata", s.handleSAMLMetadata)
	mux.HandleFunc("POST /logout", s.ui("", s.handleLogout))
	mux.HandleFunc("GET /session/left", s.handleSessionLeft)
	mux.HandleFunc("GET /{$}", s.ui(PermView, s.handleDashboard))
	mux.HandleFunc("GET /agents", s.ui(PermView, s.handleAgents))
	mux.HandleFunc("GET /agents/new", s.ui(PermView, s.handleAgentsNew))
	mux.HandleFunc("POST /agents/token", s.ui(PermStorage, s.handleAgentToken))
	mux.HandleFunc("POST /agents/tokens/revoke", s.ui(PermStorage, s.handleRevokeEnrollmentTokens))
	mux.HandleFunc("POST /agents/install", s.ui(PermStorage, s.handleDeployStart))
	mux.HandleFunc("POST /agents/install/confirm", s.ui(PermStorage, s.handleDeployConfirm))
	mux.HandleFunc("GET /agents/install/{id}", s.ui(PermStorage, s.handleDeployPage))
	mux.HandleFunc("GET /agents/remove/{id}", s.ui(PermAgents, s.handleAgentRemovePage))
	mux.HandleFunc("POST /agents/{id}/delete", s.ui(PermAgents, s.handleAgentDelete))
	mux.HandleFunc("POST /agents/{id}/adopt", s.ui(PermAgents, s.handleAgentAdopt))
	mux.HandleFunc("POST /agents/{id}/hvcluster-ok", s.ui(PermAgents, s.handleAgentHVClusterOK))
	mux.HandleFunc("POST /agents/{id}/update", s.ui(PermAgents, s.handleAgentUpdate))
	mux.HandleFunc("POST /agents/{id}/max-runs", s.ui(PermAgents, s.handleAgentMaxRuns))
	mux.HandleFunc("POST /agents/{id}/tray", s.ui(PermAgents, s.handleAgentTray))
	mux.HandleFunc("POST /agents/tray-default", s.ui(PermAgents, s.handleNewAgentsTray))
	mux.HandleFunc("GET /agents/{id}", s.ui(PermView, s.handleAgentPage))
	mux.HandleFunc("POST /agents/{id}/labels", s.ui(PermAgents, s.handleAgentLabels))
	mux.HandleFunc("POST /agents/{id}/missing", s.ui(PermAgents, s.handleAgentMissing))
	mux.HandleFunc("POST /agents/{id}/log", s.ui(PermAgents, s.handleAgentLogRequest))
	mux.HandleFunc("POST /agents/{id}/inventory", s.ui(PermAgents, s.handleAgentInventoryRequest))
	mux.HandleFunc("POST /leftovers/clean", s.ui(PermAgents, s.handleLeftoverClean))
	mux.HandleFunc("GET /runs/{id}/log", s.ui(PermAgents, s.handleAgentLogDownload))
	mux.HandleFunc("POST /agents/update-all", s.ui(PermAgents, s.handleAgentUpdateAll))
	mux.HandleFunc("POST /vmware", s.ui(PermStorage, s.handleVMwareCreate))
	mux.HandleFunc("POST /vmware/confirm", s.ui(PermStorage, s.handleVMwareConfirm))
	mux.HandleFunc("POST /vmware/{id}/refresh", s.ui(PermAgents, s.handleVMwareRefresh))
	mux.HandleFunc("POST /vmware/{id}/proxy", s.ui(PermStorage, s.handleVMwareProxy))
	mux.HandleFunc("POST /vmware/{id}/method", s.ui(PermAgents, s.handleVMwareMethod))
	mux.HandleFunc("POST /vmware/{id}/hotadd", s.ui(PermAgents, s.handleVMwareHotAdd))
	mux.HandleFunc("POST /vmware/{id}/connection", s.ui(PermStorage, s.handleVMwareConnection))
	mux.HandleFunc("POST /vmware/{id}/proxies", s.ui(PermStorage, s.handleVMwareProxies))
	// Accepting a changed certificate decides where the vCenter/ESXi
	// password goes next (U2): the storage permission's, like adding hosts.
	mux.HandleFunc("POST /vmware/{id}/certificate", s.ui(PermStorage, s.handleVMwareCertificate))
	mux.HandleFunc("POST /vmware/{id}/ssh-key", s.ui(PermStorage, s.handleVMwareSSHKey))
	mux.HandleFunc("GET /vmware/{id}/access", s.ui(PermStorage, s.handleVMwareAccessPage))
	mux.HandleFunc("POST /vmware/{id}/access", s.ui(PermStorage, s.handleVMwareAccess))
	mux.HandleFunc("POST /vmware/{id}/delete", s.ui(PermAgents, s.handleVMwareDelete))
	mux.HandleFunc("GET /targets", s.ui(PermView, s.handleTargets))
	mux.HandleFunc("POST /targets", s.ui(PermStorage, s.handleTargetCreate))
	mux.HandleFunc("POST /targets/{id}/delete", s.ui(PermStorage, s.handleTargetDelete))
	mux.HandleFunc("GET /targets/{id}/test", s.ui(PermStorage, s.handleTargetTestPage))
	mux.HandleFunc("POST /targets/{id}/test", s.ui(PermStorage, s.handleTargetTest))
	mux.HandleFunc("GET /targets/{id}/access", s.ui(PermStorage, s.handleTargetAccessPage))
	mux.HandleFunc("POST /targets/{id}/access", s.ui(PermStorage, s.handleTargetAccess))
	mux.HandleFunc("POST /targets/{id}/uploads", s.ui(PermStorage, s.handleTargetUploads))
	mux.HandleFunc("POST /targets/{id}/warn-size", s.ui(PermStorage, s.handleTargetWarnSize))
	mux.HandleFunc("POST /targets/{id}/agents-only", s.ui(PermStorage, s.handleTargetAgentsOnly))
	mux.HandleFunc("GET /targets/new", s.ui(PermStorage, s.handleTargetNew))
	mux.HandleFunc("GET /targets/{id}/stored", s.ui(PermView, s.handleTargetStored))
	mux.HandleFunc("GET /targets/{id}/backups", s.ui(PermView, s.handleTargetBackups))
	mux.HandleFunc("POST /targets/{id}/backups/delete", s.ui(PermStorage, s.handleTargetBackupsDelete))
	mux.HandleFunc("POST /targets/{id}/repos/delete", s.ui(PermStorage, s.handleEmptyRepoDelete))
	mux.HandleFunc("GET /targets/{id}/versions", s.ui(PermStorage, s.handleHiddenVersionsPage))
	mux.HandleFunc("POST /targets/{id}/versions", s.ui(PermStorage, s.handleHiddenVersions))
	mux.HandleFunc("GET /targets/{id}/vms", s.ui(PermView, s.handleTargetVMs))
	mux.HandleFunc("POST /targets/{id}/vms/delete", s.ui(PermStorage, s.handleTargetVMsDelete))
	mux.HandleFunc("GET /targets/{id}/scan", s.ui(PermStorage, s.handleTargetScan))
	mux.HandleFunc("POST /targets/{id}/scan", s.ui(PermStorage, s.handleTargetScanStart))
	mux.HandleFunc("POST /targets/{id}/import", s.ui(PermStorage, s.handleTargetImport))
	mux.HandleFunc("POST /targets/{id}/reactivate", s.ui(PermStorage, s.handleTargetReactivate))
	mux.HandleFunc("POST /targets/{id}/recovery-key", s.ui(PermStorage, s.handleRecoveryKey))
	mux.HandleFunc("POST /targets/{id}/recovery-sheet", s.ui(PermStorage, s.handleRecoverySheet))
	mux.HandleFunc("GET /jobs", s.ui(PermView, s.handleJobs))
	mux.HandleFunc("GET /jobs/new", s.ui(PermJobs, s.handleJobNew))
	mux.HandleFunc("POST /jobs", s.ui(PermJobs, s.handleJobCreate))
	// Job templates are administrators': jobs made from them through the
	// API get their storage and retention.
	mux.HandleFunc("GET /job-templates", s.ui(PermSettings, s.handleJobTemplates))
	mux.HandleFunc("POST /job-templates/{id}/delete", s.ui(PermSettings, s.handleJobTemplateDelete))
	mux.HandleFunc("POST /jobs/{id}/template", s.ui(PermSettings, s.handleJobTemplateCreate))
	mux.HandleFunc("GET /job-groups/{id}", s.ui(PermView, s.handleGroup))
	mux.HandleFunc("GET /job-groups/{id}/edit", s.ui(PermJobs, s.handleGroupEditPage))
	mux.HandleFunc("POST /job-groups/{id}/edit", s.ui(PermJobs, s.handleGroupEdit))
	mux.HandleFunc("POST /job-groups/{id}/run", s.ui(PermRun, s.handleGroupRun))
	mux.HandleFunc("POST /job-groups/{id}/enable", s.ui(PermJobs, s.handleGroupEnable(true)))
	mux.HandleFunc("POST /job-groups/{id}/disable", s.ui(PermJobs, s.handleGroupEnable(false)))
	mux.HandleFunc("POST /job-groups/{id}/delete", s.ui(PermJobs, s.handleGroupDelete))
	mux.HandleFunc("GET /jobs/{id}", s.ui(PermView, s.handleJob))
	mux.HandleFunc("POST /jobs/{id}/run", s.ui(PermRun, s.handleJobRun))
	mux.HandleFunc("POST /jobs/{id}/test", s.ui(PermRun, s.handleJobTest))
	mux.HandleFunc("POST /jobs/{id}/check", s.ui(PermRun, s.handleJobCheck))
	mux.HandleFunc("POST /runs/{id}/lock", s.ui(PermJobs, s.handleRunLock))
	mux.HandleFunc("POST /runs/{id}/unlock", s.ui(PermStorage, s.handleRunUnlock))
	mux.HandleFunc("POST /runs/{id}/repair", s.ui(PermJobs, s.handleRepoRepair))
	mux.HandleFunc("POST /runs/{id}/recover", s.ui(PermRun, s.handleRecover(false)))
	mux.HandleFunc("POST /runs/{id}/recover-dismiss", s.ui(PermJobs, s.handleRecover(true)))
	mux.HandleFunc("POST /runs/{id}/forget-missing", s.ui(PermJobs, s.handleForgetMissing))
	mux.HandleFunc("POST /runs/{id}/missing-ack", s.ui(PermJobs, s.handleMissingAck))
	mux.HandleFunc("POST /runs/{id}/m365-ignore", s.ui(PermJobs, s.handleM365Ignore))
	mux.HandleFunc("POST /jobs/{id}/m365-gone-remove", s.ui(PermStorage, s.handleM365GoneRemove))
	mux.HandleFunc("POST /jobs/{id}/m365-ignore-remove", s.ui(PermJobs, s.handleM365IgnoreRemove))
	mux.HandleFunc("POST /jobs/{id}/release-hold", s.ui(PermJobs, s.handleJobReleaseHold))
	mux.HandleFunc("POST /jobs/{id}/volume-reset", s.ui(PermJobs, s.handleJobVolumeReset))
	mux.HandleFunc("POST /jobs/{id}/files-reset", s.ui(PermJobs, s.handleJobFilesReset))
	mux.HandleFunc("GET /jobs/{id}/suspicious", s.ui(PermSettings, s.handleAnomalyModePage))
	mux.HandleFunc("POST /jobs/{id}/suspicious", s.ui(PermSettings, s.handleAnomalyMode))
	mux.HandleFunc("POST /jobs/{id}/enable", s.ui(PermJobs, s.handleJobEnable(true)))
	mux.HandleFunc("POST /jobs/{id}/disable", s.ui(PermJobs, s.handleJobEnable(false)))
	mux.HandleFunc("POST /jobs/{id}/delete", s.ui(PermJobs, s.handleJobDelete))
	mux.HandleFunc("GET /jobs/{id}/edit", s.ui(PermJobs, s.handleJobEditPage))
	mux.HandleFunc("POST /jobs/{id}/edit", s.ui(PermJobs, s.handleJobEdit))
	mux.HandleFunc("POST /jobs/m365-directory", s.ui(PermJobs, s.handleM365Directory))
	mux.HandleFunc("POST /jobs/{id}/replica-start", s.ui(PermRestore, s.handleReplicaStart))
	mux.HandleFunc("GET /restore", s.ui(PermRestore, s.handleRestoreWizard))
	mux.HandleFunc("GET /runs", s.ui(PermView, s.handleRuns))
	mux.HandleFunc("GET /runs/{id}", s.ui(PermView, s.handleRun))
	mux.HandleFunc("POST /runs/{id}/restore", s.ui(PermRestore, s.handleRestore))
	mux.HandleFunc("POST /runs/{id}/reviewed", s.ui(PermJobs, s.handleRunReviewed))
	mux.HandleFunc("POST /runs/{id}/cancel", s.ui(PermRun, s.handleRunCancel))
	mux.HandleFunc("POST /runs/cancel-all", s.ui(PermRun, s.handleRunsCancelAll))
	mux.HandleFunc("GET /runs/{id}/files", s.ui(PermRestore, s.handleFileBrowse))
	mux.HandleFunc("POST /runs/{id}/files-download", s.ui(PermRestore, s.handleFileDownload))
	mux.HandleFunc("POST /runs/{id}/files-pick-restore", s.ui(PermRestore, s.handleFilePickRestore))
	mux.HandleFunc("POST /runs/{id}/files-m365-restore", s.ui(PermRestore, s.handleM365Restore))
	mux.HandleFunc("POST /runs/{id}/instant", s.ui(PermRestore, s.handleInstantEnd))
	mux.HandleFunc("POST /runs/{id}/instant-forget", s.ui(PermRestore, s.handleInstantForget))
	mux.HandleFunc("GET /runs/{id}/browse", s.ui(PermRestore, s.handleBrowse))
	mux.HandleFunc("POST /runs/{id}/files-restore", s.ui(PermRestore, s.handleFilesRestore))
	mux.HandleFunc("POST /runs/{id}/image-download", s.ui(PermRestore, s.handleImageDownload))
	mux.HandleFunc("GET /runs/{id}/vmbrowse", s.ui(PermRestore, s.handleVMBrowse))
	mux.HandleFunc("POST /runs/{id}/vmdownload", s.ui(PermRestore, s.handleVMDownload))
	mux.HandleFunc("POST /runs/{id}/vmfiles-restore", s.ui(PermRestore, s.handleVMFilesRestore))
	mux.HandleFunc("GET /downloads/{file}", s.ui(PermView, s.handleDownload))
	mux.HandleFunc("GET /reports", s.ui(PermView, s.handleReports))
	mux.HandleFunc("GET /reports/csv", s.ui(PermView, s.handleReportCSV))
	mux.HandleFunc("GET /reports/pdf", s.ui(PermView, s.handleReportPDF))
	mux.HandleFunc("POST /reports/email", s.ui(PermJobs, s.handleReportEmail))
	mux.HandleFunc("POST /reports/schedules", s.ui(PermJobs, s.handleReportScheduleCreate))
	mux.HandleFunc("POST /reports/schedules/{id}/delete", s.ui(PermJobs, s.handleReportScheduleDelete))
	mux.HandleFunc("GET /calendar", s.ui(PermView, s.handleCalendar))
	mux.HandleFunc("GET /docs", s.ui(PermView, s.handleDocs))
	mux.HandleFunc("GET /docs/search", s.ui(PermView, s.handleDocsSearch))
	mux.HandleFunc("GET /docs/{page}", s.ui(PermView, s.handleDocs))
	mux.HandleFunc("POST /settings/ldap", s.ui(PermSettings, s.handleSettingsLDAP))
	mux.HandleFunc("POST /settings/sso", s.ui(PermSettings, s.handleSettingsSSO))
	mux.HandleFunc("GET /users", s.ui(PermUsers, s.handleUsers))
	mux.HandleFunc("GET /users/new", s.ui(PermUsers, s.handleUserNew))
	mux.HandleFunc("POST /users", s.ui(PermUsers, s.handleUserCreate))
	mux.HandleFunc("GET /users/{id}", s.ui(PermUsers, s.handleUser))
	mux.HandleFunc("POST /users/{id}", s.ui(PermUsers, s.handleUserUpdate))
	mux.HandleFunc("POST /users/{id}/password", s.ui(PermUsers, s.handleUserPassword))
	mux.HandleFunc("POST /users/{id}/delete", s.ui(PermUsers, s.handleUserDelete))
	mux.HandleFunc("GET /audit", s.ui(PermUsers, s.handleAudit))
	mux.HandleFunc("POST /audit/verify", s.ui(PermUsers, s.handleAuditVerify))
	mux.HandleFunc("GET /account", s.ui("", s.handleAccount))
	mux.HandleFunc("GET /account/confirm", s.ui("", s.handleSSOConfirm))
	mux.HandleFunc("POST /account/password", s.ui("", s.handleAccountPassword))
	mux.HandleFunc("POST /account/tokens", s.ui(PermView, s.handleTokenCreate))
	mux.HandleFunc("POST /account/tokens/{id}/delete", s.ui(PermView, s.handleTokenDelete))
	mux.HandleFunc("POST /account/tokens/{id}/create-jobs-off", s.ui(PermView, s.handleTokenCreateJobsOff))
	mux.HandleFunc("GET /account/2fa", s.ui("", s.handleAccount2FA))
	mux.HandleFunc("POST /account/2fa/enable", s.ui("", s.handleAccount2FAEnable))
	mux.HandleFunc("POST /account/2fa/codes", s.ui("", s.handleAccount2FACodes))
	mux.HandleFunc("POST /account/2fa/disable", s.ui("", s.handleAccount2FADisable))
	mux.HandleFunc("GET /account/2fa/app", s.ui("", s.handleFactorAppAdd))
	mux.HandleFunc("POST /account/2fa/app", s.ui("", s.handleFactorAppAdd))
	mux.HandleFunc("POST /account/2fa/key/start", s.ui("", s.handleFactorKeyStart))
	mux.HandleFunc("POST /account/2fa/key", s.ui("", s.handleFactorKeyAdd))
	mux.HandleFunc("POST /account/2fa/factors/{id}/rename", s.ui("", s.handleFactorRename))
	mux.HandleFunc("POST /account/2fa/factors/{id}/remove", s.ui("", s.handleFactorRemove))
	mux.HandleFunc("POST /users/{id}/2fa-reset", s.ui(PermUsers, s.handleUser2FAReset))
	mux.HandleFunc("GET /recovery", s.ui(PermView, s.handleRecovery))
	// CONNECT v1: FullZit gets its tokens by one click (connect.go).
	mux.HandleFunc("GET /connect", s.handleConnect)
	mux.HandleFunc("POST /connect", s.ui(PermUsers, s.handleConnectDecision))
	mux.HandleFunc("POST /settings/fullzit/{id}/end", s.ui(PermSettings, s.handleConnectionEnd))
	mux.HandleFunc("POST /settings/fullzit/{id}/pair-end", s.ui(PermSettings, s.handleRestorePairEnd))
	mux.HandleFunc("GET /settings", s.ui(PermSettings, s.handleSettings))
	mux.HandleFunc("GET /settings/{tab}", s.ui(PermSettings, s.handleSettings))
	mux.HandleFunc("GET /settings/diagnostics/bundle", s.ui(PermSettings, s.handleDiagnosticsBundle))
	mux.HandleFunc("POST /settings/email", s.ui(PermSettings, s.handleSettingsEmail))
	mux.HandleFunc("POST /settings/chat", s.ui(PermSettings, s.handleSettingsChat))
	mux.HandleFunc("POST /settings/sessions", s.ui(PermSettings, s.handleSettingsSessions))
	mux.HandleFunc("POST /settings/certificate", s.ui(PermSettings, s.handleSettingsCertificate))
	mux.HandleFunc("POST /settings/certificate/renew", s.ui(PermSettings, s.handleCertificateRenew))
	mux.HandleFunc("POST /settings/updates", s.ui(PermSettings, s.handleUpdateSettings))
	mux.HandleFunc("POST /settings/updates/check", s.ui(PermSettings, s.handleUpdateCheck))
	mux.HandleFunc("POST /settings/updates/cleanup", s.ui(PermSettings, s.handleUpdateCleanup)) // #112
	mux.HandleFunc("POST /settings/updates/install", s.ui(PermSettings, s.handleUpdateInstall))
	mux.HandleFunc("POST /settings/updates/upload", s.ui(PermSettings, s.handleUpdateUpload))
	mux.HandleFunc("POST /settings/updates/hide-banner", s.ui(PermSettings, s.handleUpdateBannerHide))
	mux.HandleFunc("POST /settings/os", s.ui(PermSettings, s.handleOSAction))
	mux.HandleFunc("POST /settings/network", s.ui(PermSettings, s.handleNetworkSettings))
	mux.HandleFunc("POST /settings/ssh", s.ui(PermSettings, s.handleSSHSettings))
	mux.HandleFunc("POST /settings/timezone", s.ui(PermSettings, s.handleTimeZoneSettings))
	mux.HandleFunc("POST /settings/console", s.ui(PermSettings, s.handleConsoleBackupSettings))
	mux.HandleFunc("POST /settings/console/run", s.ui(PermSettings, s.handleConsoleBackupRun))
	mux.HandleFunc("POST /settings/console/key", s.ui(PermSettings, s.handleConsoleKey))
	mux.HandleFunc("POST /settings/login-protection", s.ui(PermSettings, s.handleSettingsLoginProtection))
	mux.HandleFunc("POST /settings/web-access", s.ui(PermSettings, s.handleSettingsWebAccess))
	mux.HandleFunc("POST /settings/audit-syslog", s.ui(PermSettings, s.handleSettingsAuditSyslog))
	mux.HandleFunc("POST /settings/unblock", s.ui(PermSettings, s.handleUnblockAddress))
	mux.HandleFunc("POST /settings/tests", s.ui(PermSettings, s.handleSettingsRestoreTests))
	mux.HandleFunc("POST /settings/four-eyes", s.ui(PermSettings, s.handleSettingsFourEyes))
	mux.HandleFunc("GET /approvals", s.ui(PermView, s.handleApprovals))
	mux.HandleFunc("POST /approvals/{id}/{decision}", s.ui(PermView, s.handleApprovalDecision))
	// A recovery code enrolls an agent for 30 days, and an agent receives the
	// storage credentials and recovery key of what it backs up or restores
	// (U2): the same permission as adding agents (H-N2).
	mux.HandleFunc("POST /recovery/token", s.ui(PermStorage, s.handleRecoveryToken))
	mux.HandleFunc("POST /recovery/recovery.json", s.ui(PermStorage, s.handleRecoveryJSON))
	mux.HandleFunc("POST /recovery/access-package", s.ui(PermStorage, s.handleAccessPackage))
	mux.HandleFunc("POST /recovery/access-packages/forget", s.ui(PermStorage, s.handleAccessPackagesForget))

	return securityHeaders(s.limitAccess(limitBody(mux), main))
}

// Largest request bodies the console reads: before a sign-in only a form,
// elsewhere forms and API calls, and the uploads of an offline update.
const (
	maxLoginBody  = 64 << 10
	maxFormBody   = 8 << 20
	maxUploadBody = 4 << 30
	// A signed SAML response lists the user's groups: with hundreds of
	// groups (Entra ID, AD FS) it is several hundred KiB of base64.
	maxSAMLBody = 1 << 20
)

// bodyLimit is the largest body a request may carry; 0 for requests without
// one (and the agents' paths, which limit their own bodies).
func bodyLimit(r *http.Request) int64 {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return 0
	}
	p := r.URL.Path
	switch {
	case agentPath(p):
		return 0
	case p == "/settings/updates/upload":
		return maxUploadBody
	case p == "/login/sso/acs":
		return maxSAMLBody
	case p == "/login" || p == "/login/2fa" || p == "/login/2fa/key/start" || p == "/lang" || p == "/connect" || p == "/api/v1/connect/token":
		return maxLoginBody
	}
	return maxFormBody
}

// limitBody caps the size of request bodies (bodyLimit); an oversized body
// fails to read, so the form or the JSON is rejected. A GET or HEAD has none:
// FormValue would read a multipart one of any size, into temporary files too,
// also for somebody who is not signed in.
func limitBody(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			r.Body = http.NoBody
		}
		if n := bodyLimit(r); n > 0 {
			if r.ContentLength > n {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, n)
		}
		h.ServeHTTP(w, r)
	})
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		w.Header().Set("Cross-Origin-Embedder-Policy", "require-corp")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		h.ServeHTTP(w, r)
	})
}

// ---- UI plumbing

type pageData struct {
	Title   string
	Nav     string
	User    string
	Flash   string
	Error   string
	Version string
	Data    any
	// Head is more for <head> (the page that opens itself again, connect.go).
	Head template.HTML
	// Me is the signed-in user (set by render).
	Me *User
	// FourEyes and Approvals (pending requests) are set by render.
	FourEyes  bool
	Approvals int
	// SSO is the sign-in button text when single sign-on is set up (login page).
	SSO string
	// Update is the "new version available" banner (set by render).
	Update *updateBanner
	// SessionLeft is how many milliseconds the session lasts without
	// further activity, SessionNext the page to come back to after signing
	// in again (set by render for signed-in pages, #153).
	SessionLeft int64
	SessionNext string
	// Next is the page to go to after signing in (login pages).
	Next string
	// DownloadOK: the session confirmed a download less than
	// downloadGrace ago, so the download pages leave the confirmation
	// field out (set by render for those pages).
	DownloadOK bool
}

// autoRefreshCookie marks the automatic reload of a page with active runs.
const autoRefreshCookie = "bz_autorefresh"

// ui requires a signed-in user whose role has perm, and rejects
// cross-site form posts.
func (s *Server) ui(perm Perm, h func(w http.ResponseWriter, r *http.Request, user string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(sessionCookie)
		if err != nil {
			http.Redirect(w, r, loginURL(r), http.StatusSeeOther)
			return
		}
		// The automatic reload of a page with active runs (app.js) marks
		// itself with a cookie: it is not the user's activity (0.78 F1).
		auto := false
		if _, err := r.Cookie(autoRefreshCookie); err == nil {
			auto = r.Method == http.MethodGet
			http.SetCookie(w, &http.Cookie{Name: autoRefreshCookie, Value: "", Path: "/", MaxAge: -1, Secure: s.guard.Secure(r), SameSite: http.SameSiteStrictMode}) // #nosec G124 -- clears the marker app.js sets (not HttpOnly by design: the page script sets it); holds no secret
		}
		u, left, err := s.store.sessionUserLeft(r.Context(), c.Value, s.sessionSettings(r.Context()).Idle(), !auto)
		if err != nil {
			http.Redirect(w, r, loginURL(r), http.StatusSeeOther)
			return
		}
		if r.Method == http.MethodPost && !sameOrigin(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		if u.Source == "ldap" {
			// The directory may have taken the account or the role away since
			// the sign-in (0.84).
			role, err := s.sessionRole(r.Context(), u)
			if err != nil {
				s.log.Warn("session ended: the directory has no role for the user", "user", u.Username)
				_ = s.store.Logout(r.Context(), c.Value)
				http.Redirect(w, r, loginURL(r), http.StatusSeeOther)
				return
			}
			if roleRank[role] < roleRank[u.Role] {
				u.Role = role
			}
		}
		// Pages of a signed-in user stay out of browser and proxy caches.
		w.Header().Set("Cache-Control", "no-store")
		ctx := context.WithValue(r.Context(), userCtxKey, &u)
		r = r.WithContext(context.WithValue(ctx, sessionLeftKey, left))
		if !u.TwoFactor && s.sessionSettings(r.Context()).mustUse2FA(&u) && !strings.HasPrefix(r.URL.Path, "/account") && r.URL.Path != "/logout" && !strings.HasPrefix(r.URL.Path, "/docs") {
			redirectErr(w, r, "/account/2fa", errors.New("set up two-factor authentication to continue — it is required for your account"))
			return
		}
		if perm != "" && !u.Can(string(perm)) {
			s.log.Warn("permission denied", "user", u.Username, "role", u.Role, "path", r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
			s.render(w, r, "forbidden", pageData{Title: "Not allowed", User: u.Username})
			return
		}
		h(w, r, u.Username)
	}
}

func sameOrigin(r *http.Request) bool {
	src := r.Header.Get("Origin")
	if src == "" || src == "null" {
		src = r.Header.Get("Referer")
	}
	if src == "" {
		return false
	}
	u, err := url.Parse(src)
	return err == nil && u.Host == r.Host
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, page string, d pageData) {
	if me := currentUser(r); d.User != "" && me != nil && me.Can(string(PermSettings)) {
		// Only users who may change the settings: anyone else could point
		// the links in emails and the tray at another host with a forged
		// Host header.
		s.noteConsoleURL(r)
	}
	lang := requestLanguage(r)
	t, ok := s.page(lang.Code, page)
	if page == "login" {
		if c := s.ssoSettings(r.Context()); c.Protocol != "" {
			d.SSO = c.label()
		}
	}
	if page == "login" || page == "login2fa" {
		d.Next = safeNext(r.FormValue("next"))
	}
	if left, ok := r.Context().Value(sessionLeftKey).(time.Duration); ok && d.User != "" && left > 0 {
		d.SessionLeft = left.Milliseconds()
		d.SessionNext = returnPath(r)
	}
	if !ok {
		http.Error(w, "unknown page", http.StatusInternalServerError)
		return
	}
	// Messages from redirects are signed, so a crafted link cannot make the
	// console display arbitrary text.
	q := r.URL.Query()
	if d.Flash == "" && validFlash(q.Get("msg"), q.Get("sig")) {
		d.Flash = q.Get("msg")
	}
	if d.Error == "" && validFlash(q.Get("err"), q.Get("sig")) {
		d.Error = q.Get("err")
	}
	// Fixed messages are translated; ones with names or numbers stay English.
	d.Flash, d.Error = lang.T(d.Flash), lang.T(d.Error)
	if d.Me == nil {
		d.Me = currentUser(r)
	}
	if d.Me != nil && d.Me.Source == "sso" && !s.ssoConfirmed(r, ssoFreshSignIn) {
		d.Me.ConfirmURL = ssoConfirmURL(returnPath(r))
	}
	if d.Me != nil && (page == "browse" || page == "vmbrowse" || page == "filebrowse") {
		d.DownloadOK = s.downloadConfirmed(r)
	}
	if d.Me != nil {
		d.FourEyes = s.store.fourEyes(r.Context())
		d.Approvals = s.store.PendingApprovals(r.Context())
		d.Update = s.updateBannerFor(r.Context(), d.Me, r.URL.Path)
	}
	if d.User != "" {
		w.Header().Set("Cache-Control", "no-store")
	}
	d.Version = s.Version
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.Execute(w, d); err != nil {
		s.log.Error("render", "page", page, "err", err)
	}
}

func redirectMsg(w http.ResponseWriter, r *http.Request, to, msg string) {
	redirectFlash(w, r, to, "msg", msg)
}

func redirectErr(w http.ResponseWriter, r *http.Request, to string, err error) {
	redirectFlash(w, r, to, "err", err.Error())
}

func redirectFlash(w http.ResponseWriter, r *http.Request, to, kind, text string) {
	to, frag, _ := strings.Cut(to, "#")
	sep := "?"
	if strings.Contains(to, "?") {
		sep = "&"
	}
	v := url.Values{kind: {text}, "sig": {flashSig(text)}}
	if frag != "" {
		frag = "#" + frag
	}
	http.Redirect(w, r, to+sep+v.Encode()+frag, http.StatusSeeOther) // #nosec G710 -- callers pass fixed paths or paths checked by localPath
}

// flashKey signs redirect messages; it changes on every start, which only
// hides messages of links from before a restart.
var flashKey = func() []byte {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}()

func flashSig(text string) string {
	m := hmac.New(sha256.New, flashKey)
	m.Write([]byte(text))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil)[:16])
}

func validFlash(text, sig string) bool {
	return text != "" && hmac.Equal([]byte(sig), []byte(flashSig(text)))
}

func (s *Server) serverError(w http.ResponseWriter, err error) {
	s.log.Error("request failed", "err", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

func pathID(r *http.Request) (int64, error) {
	return strconv.ParseInt(r.PathValue("id"), 10, 64)
}

func formID(r *http.Request, name string) int64 {
	id, _ := strconv.ParseInt(r.FormValue(name), 10, 64)
	return id
}

// lines splits a textarea into trimmed, non-empty lines, without the
// invisible characters a line copied from a web page or a code block may
// carry at its start or end (a BOM, zero-width characters, no-break
// spaces: #188); inside a name they stay (X6).
func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = fsutil.CleanSource(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// ---- auth pages

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "login", pageData{Title: "Sign in"})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "cross-site request rejected", http.StatusForbidden)
		return
	}
	username := r.FormValue("username")
	release, wait := s.guard.Begin(r, username)
	defer release()
	if wait > 0 {
		s.log.Warn("sign-in refused: too many failed attempts", "user", username, "remote", s.guard.ClientIP(r))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusTooManyRequests)
		s.render(w, r, "login", pageData{Title: "Sign in",
			Error: fmt.Sprintf("Too many failed sign-ins. Try again in %d minutes.", int(wait.Minutes())+1)})
		return
	}
	u, err := s.authenticate(r.Context(), username, r.FormValue("password"))
	if err != nil {
		s.guard.Fail(r, username, "sign-ins")
		s.log.Warn("failed login", "user", username, "remote", s.guard.ClientIP(r), "err", err)
		s.auditAs(r, clip(username, 64), "login.failed", "")
		msg := errBadLogin.Error()
		if errors.Is(err, errNoRole) || errors.Is(err, errDirectoryNameTaken) || errors.Is(err, errDirectoryIsLocal) || errors.Is(err, errDirectoryDuplicates) {
			msg = err.Error()
		}
		s.render(w, r, "login", pageData{Title: "Sign in", Error: msg})
		return
	}
	if u.TwoFactor {
		// Failure counters are reset only after the second factor.
		http.SetCookie(w, &http.Cookie{Name: mfaCookie, Value: mfaToken(u.ID, u.pwHash, s.clock().Add(5*time.Minute)), Path: "/login", // #nosec G124 -- Secure is set when the console is reached over HTTPS (guard.Secure); HttpOnly and SameSite are set
			HttpOnly: true, Secure: s.guard.Secure(r), SameSite: http.SameSiteStrictMode, MaxAge: 300})
		to := "/login/2fa"
		if next := safeNext(r.FormValue("next")); next != "" {
			to += "?" + url.Values{"next": {next}}.Encode()
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
		return
	}
	s.startSession(w, r, u, "password", r.FormValue("next"))
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request, _ string) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		_ = s.store.Logout(r.Context(), c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.guard.Secure(r), SameSite: http.SameSiteStrictMode}) // #nosec G124 -- Secure is set when the console is reached over HTTPS (guard.Secure); HttpOnly and SameSite are set
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---- dashboard

// dashboardQueries is how many parts of the dashboard read the database at
// the same time.
const dashboardQueries = 3

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request, user string) {
	// Attention, protection and RPO each read the jobs' coverage: once.
	ctx := withCoverageCache(r.Context())
	// The parts below do not depend on each other (they only read), so the
	// page waits for its slowest part instead of the sum of all.
	now, lang := time.Now(), requestLanguage(r)
	var (
		wg             sync.WaitGroup
		sum            Summary
		runs           []Run
		instant        []InstantVM
		att            []Attention
		prot           Protection
		rpo            *RPOSummary
		sumErr, runErr error
	)
	// The coverage runs its three queries at once; it is read first, so the
	// parts that use it find it ready. Then at most dashboardQueries parts
	// run at once: the console's connection pool on a small appliance holds
	// four, and agent polls must not wait behind one page.
	_, _ = s.store.jobCoverage(ctx)
	slots := make(chan struct{}, dashboardQueries)
	var panicMu sync.Mutex
	var panicErr error
	failPart := func(err error) {
		panicMu.Lock()
		if panicErr == nil {
			panicErr = err
		}
		panicMu.Unlock()
	}
	spawn := func(fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			defer recoverInto(failPart) // one broken part fails the page, not the console
			fn()
		}()
	}
	spawn(func() { sum, sumErr = s.store.Summary(ctx) })
	runType, showUpdates, runFilter := dashboardRunFilter(r.URL.Query())
	spawn(func() { runs, runErr = s.store.ListRuns(ctx, runFilter) })
	spawn(func() { instant, _ = s.store.RunningInstantVMs(ctx) })
	spawn(func() { att = visibleAttention(s.attention(ctx, now, lang), currentUser(r)) })
	spawn(func() { prot = s.protection(ctx) })
	spawn(func() { rpo = s.rpoSummary(ctx, now) })
	wg.Wait()
	if panicErr != nil {
		s.serverError(w, panicErr)
		return
	}
	if sumErr != nil {
		s.serverError(w, sumErr)
		return
	}
	if runErr != nil {
		s.serverError(w, runErr)
		return
	}
	prog := s.withProgress(ctx, runs)
	s.render(w, r, "dashboard", pageData{Title: "Dashboard", Nav: "dashboard", User: user,
		Data: map[string]any{"Summary": sum, "Runs": prog, "Instant": instant, "Attention": att, "Protection": prot, "RPO": rpo,
			"RunType": runType, "ShowUpdates": showUpdates, "RunTypes": runTypes, "AttentionFailed": attentionFailed(att),
			"JobType": runFilter.JobKind, "JobTypes": jobTypes, "ActivityURL": (runsQuery{Type: runType, JobType: runFilter.JobKind}).URL(1)}})
}

// ---- agents

type enrollInfo struct {
	Code        string // all of the below in one string for the installer
	Token       string
	Expires     time.Time
	ServerURL   string
	Fingerprint string
	Scripts     installScripts
}

func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request, user string) {
	agents, err := s.store.ListAgents(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	allAgents, allTags := agents, agentTags(agents)
	tag := strings.TrimSpace(r.URL.Query().Get("tag"))
	if tag != "" {
		var sel []Agent
		for _, a := range agents {
			if a.HasTag(tag) {
				sel = append(sel, a)
			}
		}
		agents = sel
	}
	removed, _ := s.store.listRemovedAgents(r.Context())
	// A computer enrolled again while its old agent is offline (#110): the
	// old entry can be removed with its backups kept and connected here.
	// Pointers, not values (#121, #122): the template's index of an agent
	// without an older entry must give nil, not a zero Agent, which "with"
	// takes as true and showed on every agent with a link to /agents/remove/0.
	enrolledBefore := map[int64]*Agent{}
	for _, n := range allAgents {
		for i := range allAgents {
			o := &allAgents[i]
			if o.ID != n.ID && strings.EqualFold(o.Hostname, n.Hostname) && n.Online() && !o.Online() && o.EnrolledAt.Before(n.EnrolledAt) && !o.Recovery && !n.Recovery {
				enrolledBefore[n.ID] = o
			}
		}
	}
	hosts, err := s.store.ListVMwareHosts(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	unprotected := map[int64]bool{}
	if jobs, err := s.store.ListJobs(r.Context()); err == nil {
		for _, a := range unprotectedAgents(agents, jobs, s.clock()) {
			unprotected[a.ID] = true
		}
	}
	s.render(w, r, "agents", pageData{Title: "Agents", Nav: "agents", User: user, Data: map[string]any{
		"Agents": agents, "Updates": s.availableUpdates(allAgents), "ManualUpdates": s.manualUpdates(allAgents), "VMwareHosts": hosts, "Duplicates": s.dups.current(s.clock()), "ClockSkew": s.clocks.skewed(s.clock()), "Removed": removed, "EnrolledBefore": enrolledBefore,
		"Unprotected": unprotected, "AllTags": allTags, "Tag": tag, "ProxyChoices": s.store.proxyChoices(r.Context(), hosts, allAgents),
	}})
}

// handleAgentsNew serves GET /agents/new: enrollment codes, the installation
// from the console and the downloads (for everybody).
func (s *Server) handleAgentsNew(w http.ResponseWriter, r *http.Request, user string) {
	s.agentsNewPage(w, r, user, nil)
}

func (s *Server) agentsNewPage(w http.ResponseWriter, r *http.Request, user string, enroll *enrollInfo) {
	s.render(w, r, "agents_new", pageData{Title: "Add agents", Nav: "agents", User: user, Data: map[string]any{
		"Enroll": enroll, "Downloads": s.downloads(), "NewAgentsHideTray": s.store.newAgentsHideTray(r.Context())}})
}

func (s *Server) handleAgentToken(w http.ResponseWriter, r *http.Request, user string) {
	if !s.stepUp(w, r, user, "Create enrollment token", "An enrollment token lets any machine join this console as an agent for 7 days. Confirm that it is you.", "/agents/new") {
		return
	}
	tok, exp, err := s.store.CreateEnrollmentToken(r.Context(), 7*24*time.Hour)
	if err != nil {
		s.serverError(w, err)
		return
	}
	pub := s.publicURL(r)
	code := api.EncodeEnrollCode(pub, tok, s.CertFingerprint)
	var scripts installScripts
	if pub != "" { // without the console's address they could download nothing
		if scripts, err = s.installScripts(r.Context(), tok, code, pub); err != nil {
			s.serverError(w, err)
			return
		}
	}
	s.agentsNewPage(w, r, user, &enrollInfo{Token: tok, Expires: exp, ServerURL: pub, Fingerprint: s.CertFingerprint, Code: code, Scripts: scripts})
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request, _ string) {
	name := r.PathValue("file")
	if s.DistDir == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Disposition", "attachment; filename="+strconv.Quote(name))
	http.ServeFile(w, r, filepath.Join(s.DistDir, name))
}

// ---- targets

func (s *Server) handleTargets(w http.ResponseWriter, r *http.Request, user string) {
	targets, err := s.store.ListTargets(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	usage, err := s.store.storageUsage(r.Context(), time.Now())
	if err != nil {
		s.serverError(w, err)
		return
	}
	outdated := map[int64]*outdatedRepo{}
	for _, t := range targets {
		if o := s.outdatedRepo(t); o != nil {
			outdated[t.ID] = o
		}
	}
	s.render(w, r, "targets", pageData{Title: "Storage", Nav: "targets", User: user,
		Data: map[string]any{"Targets": targets, "Usage": usage, "Outdated": outdated}})
}

// handleTargetNew serves GET /targets/new, the form for another storage target.
func (s *Server) handleTargetNew(w http.ResponseWriter, r *http.Request, user string) {
	// Agents a new target can be tested from (recovery media cannot).
	all, err := s.store.ListAgents(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	var agents []Agent
	for _, a := range all {
		if !a.Recovery {
			agents = append(agents, a)
		}
	}
	s.render(w, r, "target_new", pageData{Title: "Add storage target", Nav: "targets", User: user, Data: map[string]any{"Agents": agents}})
}

func (s *Server) handleTargetCreate(w http.ResponseWriter, r *http.Request, _ string) {
	t := Target{
		Name:         r.FormValue("name"),
		Kind:         r.FormValue("kind"),
		URL:          r.FormValue("url"),
		SFTPPassword: r.FormValue("sftp_password"),
		SFTPKey:      strings.TrimSpace(r.FormValue("sftp_key")),
		SFTPHostKey:  r.FormValue("sftp_host_key"),
		Encrypted:    r.FormValue("encrypted") == "on",
		AgentsOnly:   r.FormValue("agents_only") == "on",
	}
	if t.Kind == "s3" {
		u, err := s3Location(r.FormValue("s3_endpoint"), r.FormValue("s3_bucket"), r.FormValue("s3_prefix"), r.FormValue("s3_http") == "on")
		if err != nil {
			redirectErr(w, r, "/targets/new", err)
			return
		}
		t.URL = u
		if t.Uploads, err = parseUploads(r.FormValue("s3_uploads")); err != nil {
			redirectErr(w, r, "/targets/new", err)
			return
		}
		// Pasted keys often carry a space or a line break (#68).
		t.S3AccessKey = strings.TrimSpace(r.FormValue("s3_access_key"))
		t.S3SecretKey = strings.TrimSpace(r.FormValue("s3_secret_key"))
		t.S3Region = strings.TrimSpace(r.FormValue("s3_region"))
		if r.FormValue("s3_immutable") == "on" {
			t.S3LockDays = atoiDefault(r.FormValue("s3_lock_days"))
			if t.S3LockDays < 1 || t.S3LockDays > 3650 {
				redirectErr(w, r, "/targets/new", errors.New("immutability period must be 1 to 3650 days"))
				return
			}
		}
	}
	var err error
	if t.WarnBytes, err = parseWarnSize(r.FormValue("warn_size"), r.FormValue("warn_unit")); err != nil {
		redirectErr(w, r, "/targets/new", err)
		return
	}
	if t.Kind == "usb" {
		u, err := usbLocation(r.FormValue("usb_label"), r.FormValue("usb_path"))
		if err != nil {
			redirectErr(w, r, "/targets/new", err)
			return
		}
		t.URL = u
	}
	if t.Kind == "azure" {
		u, err := azureLocation(r.FormValue("azure_account"), r.FormValue("azure_container"), r.FormValue("azure_path"), r.FormValue("azure_endpoint"))
		if err != nil {
			redirectErr(w, r, "/targets/new", err)
			return
		}
		if t.Uploads, err = parseUploads(r.FormValue("azure_uploads")); err != nil {
			redirectErr(w, r, "/targets/new", err)
			return
		}
		t.URL = u
		if r.FormValue("azure_auth") == "sas" {
			t.AzureSAS = strings.TrimPrefix(strings.TrimSpace(r.FormValue("azure_secret")), "?")
		} else {
			t.AzureKey = strings.TrimSpace(r.FormValue("azure_secret"))
		}
	}
	if t.Kind == "hardened" {
		u, err := hardenedLocation(r.FormValue("hardened_host"), r.FormValue("hardened_path"))
		if err != nil {
			redirectErr(w, r, "/targets/new", err)
			return
		}
		t.URL = u
		t.HardenedKey = strings.TrimSpace(r.FormValue("hardened_key"))
		t.HardenedFingerprint = strings.TrimSpace(r.FormValue("hardened_fingerprint"))
	}
	if t.Kind == "smb" {
		u, err := smbLocation(r.FormValue("smb_host"), r.FormValue("smb_share"), r.FormValue("smb_path"), r.FormValue("smb_user"))
		if err != nil {
			redirectErr(w, r, "/targets/new", err)
			return
		}
		t.URL = u
		t.SMBPassword = r.FormValue("smb_password")
		t.SMBDomain = r.FormValue("smb_domain")
	}
	if k := r.FormValue("recovery_key"); t.Encrypted && strings.TrimSpace(k) != "" {
		key, err := parseRecoveryKey(k)
		if err != nil {
			redirectErr(w, r, "/targets/new", err)
			return
		}
		t.RecoveryKey = key
	}
	if err := checkTarget(&t); err != nil {
		redirectErr(w, r, "/targets/new", err)
		return
	}
	// A stolen session alone must not add storage of its own and copy the
	// backups there: confirmed, and approved when four-eyes approval is on.
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, "/targets/new", err)
		return
	}
	if s.targetNeedsApproval(w, r, t) {
		return
	}
	id, err := s.store.CreateTarget(r.Context(), t)
	if err != nil {
		redirectErr(w, r, "/targets/new", err)
		return
	}
	agentsOnly := ""
	if t.AgentsOnly && !localTarget(t) {
		agentsOnly = " (reachable by agents only)"
	}
	s.audit(r, "storage.create", "%s (%s) %s%s", t.Name, t.Kind, t.URL, agentsOnly)
	// Test it right away, so a typo shows now and not at the first backup:
	// on the console, or on the agent chosen in the form (storage the
	// console cannot reach, #63).
	saved, err := s.store.GetTarget(r.Context(), id)
	l := requestLanguage(r)
	added := l.T("Storage target added.")
	// Nothing else tells where the new key is, and it is needed when the
	// console is lost (0.89). Whoever entered a key has it.
	keyNote := ""
	if t.Encrypted && t.RecoveryKey == "" {
		keyNote = " " + l.T("Save its recovery key now: click Recovery key in the list. Without it, nobody can read the backups if this console is lost.")
	}
	if err != nil || localTarget(saved) {
		redirectMsg(w, r, "/targets", added+keyNote)
		return
	}
	if from := r.FormValue("test_from"); from != "" && from != "console" {
		agentID, _ := strconv.ParseInt(from, 10, 64)
		s.startAgentTest(w, r, saved, agentID, "/targets", added+keyNote)
		return
	}
	if saved.AgentsOnly {
		redirectMsg(w, r, "/targets", added+" "+l.T("It is reachable by agents only, so the console does not connect to it; Test from an agent tests it on an agent at its site.")+keyNote)
		return
	}
	msg, terr := s.testTarget(r.Context(), l, saved)
	if terr != nil {
		redirectErr(w, r, "/targets", fmt.Errorf("%s %w%s", added, terr, keyNote))
		return
	}
	redirectMsg(w, r, "/targets", added+" "+msg+keyNote)
}

// handleTargetAgentsOnly serves POST /targets/{id}/agents-only: the option
// "Connect through agents only" of an existing target, on or off (#63).
func (s *Server) handleTargetAgentsOnly(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	t, err := s.store.GetTarget(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	on := r.FormValue("on") == "on"
	// The console writes its own backup there: it must reach the storage.
	if cb := s.consoleBackupSettings(r.Context()); on && cb.Enabled && cb.TargetID == t.ID {
		redirectErr(w, r, "/targets", errors.New("the console backup goes to this storage target; choose another target under Settings → Console backup first"))
		return
	}
	if err := s.store.SetTargetAgentsOnly(r.Context(), id, on); err != nil {
		redirectErr(w, r, "/targets", err)
		return
	}
	s.audit(r, "storage.agents_only", "storage %s reachable by agents only: %v", t.Name, on)
	if on {
		redirectMsg(w, r, "/targets", "The storage target is marked reachable by agents only: the console does not connect to it any more. Agents test it and search it for backups.")
		return
	}
	redirectMsg(w, r, "/targets", "The console connects to the storage target again: it tests it, searches it and browses the files of its backups.")
}

// consoleBackupUsesTarget refuses removing a storage target the console
// backup uses: checked when the removal is asked for and again when it is
// approved (0.72 review R2-4: the setting may change in between).
func (s *Server) consoleBackupUsesTarget(ctx context.Context, id int64) error {
	if cb := s.consoleBackupSettings(ctx); cb.Enabled && cb.TargetID == id {
		return errors.New("the console backup uses this storage target: choose another one under Settings → Console backup first")
	}
	return nil
}

func (s *Server) handleTargetDelete(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := pathID(r)
	t, err := s.store.GetTarget(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if s.consoleBackupUsesTarget(r.Context(), id) != nil {
		redirectFlash(w, r, "/targets", "err", "The console backup uses this storage target: choose another one under Settings → Console backup first.")
		return
	}
	if err := s.store.lockedIn(r.Context(), id, "", nil); err != nil {
		redirectErr(w, r, "/targets", err)
		return
	}
	l := requestLanguage(r)
	// Said before the password is asked for, with the names (#230).
	if used, err := s.store.targetUsers(r.Context(), id); err != nil {
		s.serverError(w, err)
		return
	} else if len(used) > 0 {
		redirectFlash(w, r, "/targets", "err", errorIn(l, targetUsedError(used)))
		return
	}
	// The target holds the only live copy of its recovery key: removing it
	// takes more than an open session.
	text := l.T("Remove storage target %v? Data on the storage is not deleted.", t.Name)
	if t.Encrypted {
		text += " " + l.T("The console forgets its recovery key: without the key or a recovery sheet nobody can read the encrypted backups any more. Save the sheet first.")
	}
	if !s.stepUp(w, r, user, "Remove storage target", text, "/targets") {
		return
	}
	if s.needsApproval(w, r, "/targets", "storage.delete", id, t.Name, nil) {
		return
	}
	if err := s.store.DeleteTarget(r.Context(), id); err != nil {
		redirectErr(w, r, "/targets", err)
		return
	}
	s.audit(r, "storage.delete", "target %d", id)
	redirectMsg(w, r, "/targets", "Storage target removed. Data on the storage was not deleted.")
}

// ---- jobs

func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	jobs, err := s.store.ListJobs(ctx)
	if err != nil {
		s.serverError(w, err)
		return
	}
	groups, err := s.store.ListJobGroups(ctx)
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.render(w, r, "jobs", pageData{Title: "Backup jobs", Nav: "jobs", User: user,
		Data: map[string]any{"Jobs": jobs, "Coverage": s.coverageMap(ctx), "JobKinds": jobKindCounts(jobs), "FailedJobs": failedJobs(jobs),
			"Groups": groups, "GroupCounts": groupCounts(jobs)}})
}

// handleJobNew serves GET /jobs/new, the form for a backup job.
func (s *Server) handleJobNew(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	jobs, err := s.store.ListJobs(ctx)
	if err != nil {
		s.serverError(w, err)
		return
	}
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		s.serverError(w, err)
		return
	}
	targets, err := s.store.ListTargets(ctx)
	if err != nil {
		s.serverError(w, err)
		return
	}
	hosts, err := s.store.ListVMwareHosts(ctx)
	if err != nil {
		s.serverError(w, err)
		return
	}
	vmInv := pveInventories(agents)
	clusters := hvClusters(agents)
	for _, c := range clusters {
		vmInv["hvcluster:"+c.Name] = c.Guests
	}
	var usable []VMwareHost
	for _, h := range hosts {
		if h.ProxyAgentID == nil {
			continue
		}
		usable = append(usable, h)
		gs := []pve.Guest{}
		if inv := h.Inv(); inv != nil && inv.Guests != nil {
			gs = inv.Guests
		}
		vmInv["vmware:"+strconv.FormatInt(h.ID, 10)] = gs
	}
	s.render(w, r, "job_new", pageData{Title: "New backup job", Nav: "jobs", User: user,
		Data: map[string]any{"Agents": agents, "Targets": targets, "Inventory": inventories(agents), "SourceJobs": sourceJobs(jobs),
			"PVE": vmInv, "VMwareHosts": usable, "HVClusters": clusters, "Form": s.jobForm(r, Job{}, false, agents)}})
}

func (s *Server) handleJobCreate(w http.ResponseWriter, r *http.Request, _ string) {
	_ = r.ParseForm()
	sched, err := scheduleFromForm(r)
	if err != nil {
		redirectErr(w, r, "/jobs/new", err)
		return
	}
	if a := r.FormValue("agent_id"); strings.HasPrefix(a, "group:") || strings.HasPrefix(a, "hvcluster:") {
		s.handleGroupCreate(w, r, sched)
		return
	}
	job := Job{
		Kind:      r.FormValue("kind"),
		Retention: retentionFromForm(r),
		Options:   optionsFromForm(r, JobOptions{}, canCommands(r)),
		AgentID:   formID(r, "agent_id"),
		TargetID:  formID(r, "target_id"),
		Name:      r.FormValue("name"),
		Paths:     lines(r.FormValue("paths")),
		Excludes:  lines(r.FormValue("excludes")),
		Schedule:  sched,
		Enabled:   true,
	}
	if err := s.confirmCommands(r, JobOptions{}, job.Options); err != nil {
		redirectErr(w, r, "/jobs/new", err)
		return
	}
	if job.Kind == JobSQL {
		// Excludes: MySQL/MariaDB tables backed up without data (#145).
		job.Paths, job.Excludes = lines(r.FormValue("sql_databases")), lines(r.FormValue("sql_nodata"))
	}
	if job.Kind == JobM365 {
		job.Paths, job.Excludes = m365FormUsers(r), nil
	}
	if job.Kind == JobCopy {
		job.SourceJobID = optionalID(r.FormValue("source_job"))
		job.Paths, job.Excludes = nil, nil
	}
	if id, ok := strings.CutPrefix(r.FormValue("agent_id"), "vmware:"); ok {
		hid, _ := strconv.ParseInt(id, 10, 64)
		job.VMwareHostID = &hid
		if job.Kind != JobVM {
			redirectErr(w, r, "/jobs/new", errors.New("a VMware ESXi host can only be backed up with a virtual machines job"))
			return
		}
	}
	if job.Kind == JobVM {
		job.Paths, job.Excludes = vmFormSelection(r)
	}
	if job.Kind == JobImage {
		if d, err := strconv.Atoi(r.FormValue("image_disk")); err == nil {
			job.ImageDisk = &d
			if d != imaging.AllDisks {
				job.ImagePartitions = s.partitionSelection(r, formID(r, "agent_id"), d)
				// The disk by serial number or partition table ID, not only by
				// its number, which can change (#113).
				k, err := s.store.jobDiskOfAgent(r.Context(), formID(r, "agent_id"), d, job.ImagePartitions)
				if err != nil {
					redirectErr(w, r, "/jobs/new", err)
					return
				}
				job.Options.ImageDiskKey = k
			}
		}
	}
	note, _, err := s.m365Precheck(r.Context(), requestLanguage(r), job, nil)
	if err != nil {
		redirectErr(w, r, "/jobs/new", err)
		return
	}
	id, err := s.store.CreateJob(r.Context(), job)
	if err != nil {
		redirectErr(w, r, "/jobs/new", err)
		return
	}
	copyNote := ""
	if saved, err := s.store.GetJob(r.Context(), id); err == nil {
		copyNote = s.store.copyAgentAudit(r.Context(), nil, saved)
	}
	s.audit(r, "job.create", "#%d %s%s%s", id, job.Name, commandsAudit(JobOptions{}, job.Options), copyNote)
	redirectMsg(w, r, fmt.Sprintf("/jobs/%d", id), joinNote(requestLanguage(r), "Job created.", note))
}

func (s *Server) handleJob(w http.ResponseWriter, r *http.Request, user string) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	j, err := s.store.GetJob(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		s.serverError(w, err)
		return
	}
	runs, err := s.store.ListRuns(r.Context(), RunFilter{JobID: id, Limit: 51})
	if err != nil {
		s.serverError(w, err)
		return
	}
	moreRuns := len(runs) > 50 // the older ones: on the Activity page (#171)
	if moreRuns {
		runs = runs[:50]
	}
	data := map[string]any{"Job": j, "Runs": s.withProgress(r.Context(), runs), "Coverage": s.coverageMap(r.Context())[j.ID], "Protected": nil, "ProtectedSQL": nil, "ProtectedRun": nil,
		"Replicas": s.jobReplicas(r.Context(), j), "Active": activeRuns(runs), "RPO": rpoState(j, s.coverageMap(r.Context())[j.ID], time.Now()), "AfterJob": s.afterJob(r.Context(), j),
		"AfterJobGone": s.afterJobGone(r.Context(), j), "ChainedJobs": s.store.chainedAfterEnabled(r.Context(), j.ID), "MoreRuns": moreRuns}
	if j.RetentionHold {
		// The form names what the page showed (C2).
		runs, err := unreviewedRuns(r.Context(), s.store.db, j.ID)
		if err != nil {
			s.serverError(w, err)
			return
		}
		data["Unreviewed"] = runs
		if data["VolumeFlagged"], err = s.store.volumeFlagged(r.Context(), runs); err != nil {
			s.serverError(w, err)
			return
		}
		if data["FilesFlagged"], data["FilesAcceptable"], err = s.store.filesFlagged(r.Context(), runs); err != nil {
			s.serverError(w, err)
			return
		}
	}
	if data["AcceptedVolume"], err = s.store.acceptedVolume(r.Context(), j.ID); err != nil {
		s.serverError(w, err)
		return
	}
	data["AnomalyChecked"], data["AnomalyTitle"] = anomalyChecked(j.Kind), anomalyModeTitle(j.AnomalyMode)
	if data["AcceptedFiles"], err = s.store.acceptedFiles(r.Context(), j.ID); err != nil {
		s.serverError(w, err)
		return
	}
	if data["OtherPoints"], err = s.store.joblessPoints(r.Context(), j); err != nil {
		s.serverError(w, err)
		return
	}
	if v := s.jobDiskOf(r.Context(), j); v != nil {
		data["JobDisk"] = v // #113
	}
	if len(j.Options.ImageExclude) > 0 {
		a, _ := s.store.GetAgent(r.Context(), j.AgentID) // without it: shown as not connected
		data["ExcludedDisks"] = leftOut(imageExcludeChoices(a, j.Options.ImageExclude))
	}
	if pr, err := s.store.newestBackup(r.Context(), j.ID); err == nil && pr != nil {
		data["ProtectedRun"] = pr
		if d := vmDetails(*pr); d != nil {
			// A split VMware backup: the VMs of all its parts (C11).
			if pr.Batch != nil {
				for _, o := range s.store.batchRuns(r.Context(), *pr.Batch) {
					if od := vmDetails(o); o.ID != pr.ID && od != nil && (o.Status == api.StatusSuccess || o.Status == api.StatusWarning) {
						for _, g := range od.Guests {
							g.RunID = o.ID
							d.Guests = append(d.Guests, g)
						}
					}
				}
			}
			data["Protected"] = d
		}
		if d := sqlDetails(*pr); d != nil {
			data["ProtectedSQL"] = d
		}
	}
	// The yearly rule waits for the agent of the job to be updated (#77).
	if j.Retention.KeepYearly > 0 {
		if a, err := s.store.GetAgent(r.Context(), j.AgentID); err == nil && agentOlder(a, minYearlyAgent) {
			data["YearlyOldAgent"] = a
		}
	}
	if j.Kind == JobM365 {
		if data["M365Gone"], err = s.store.m365GoneList(r.Context(), j.ID); err != nil {
			s.serverError(w, err)
			return
		}
		rights, err := s.store.m365RightsOf(r.Context(), j)
		if err != nil {
			s.serverError(w, err)
			return
		}
		if rights != nil {
			data["M365Rights"] = m365RightsText(requestLanguage(r), rights.Rights, nil)
		}
	}
	s.render(w, r, "job", pageData{Title: j.Name, Nav: "jobs", User: user, Data: data})
}

// handleJobEditPage serves GET /jobs/{id}/edit. It is a page of its own so
// it does not reload while a run of the job is active.
func (s *Server) handleJobEditPage(w http.ResponseWriter, r *http.Request, user string) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	j, err := s.store.GetJob(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		s.serverError(w, err)
		return
	}
	if s.memberOfGroup(w, r, j) {
		return
	}
	data := map[string]any{"Job": j, "Form": s.jobForm(r, j, true, nil), "Guests": s.jobGuests(r.Context(), j)}
	if j.Kind == JobM365 {
		data["M365Ignored"], _ = s.store.M365Ignored(r.Context(), j.ID) // #182
	}
	if j.Kind == JobImage && j.ImageDisk != nil && *j.ImageDisk == imaging.AllDisks {
		a, _ := s.store.GetAgent(r.Context(), j.AgentID)
		data["ExcludeChoices"] = imageExcludeChoices(a, j.Options.ImageExclude) // #83
	}
	if v := s.jobDiskOf(r.Context(), j); v != nil {
		a, _ := s.store.GetAgent(r.Context(), j.AgentID)
		data["JobDisk"], data["DiskChoices"] = v, diskChoices(a, v) // #113
	}
	s.render(w, r, "jobedit", pageData{Title: j.Name, Nav: "jobs", User: user, Data: data})
}

func (s *Server) handleJobRun(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	back := fmt.Sprintf("/jobs/%d", id)
	queue, note := s.store.QueueBackup, ""
	if r.FormValue("chain") == "0" { // "Run this job only" (#165)
		queue, note = s.store.QueueBackupOnly, ", without the chained jobs"
	}
	rid, err := queue(r.Context(), id, "manual")
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.audit(r, "job.run", "job %d, run %d%s", id, rid, note) // as the API does (L-7)
	redirectMsg(w, r, back, "Backup queued. The agent picks it up on its next poll.")
}

func (s *Server) handleJobEnable(enabled bool) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, _ string) {
		id, _ := pathID(r)
		back := fmt.Sprintf("/jobs/%d", id)
		j, err := s.store.GetJob(r.Context(), id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		// A disabled job silently stops backing up.
		if !enabled && s.needsApproval(w, r, back, "job.disable", id, j.Name, nil) {
			return
		}
		if err := s.store.SetJobEnabled(r.Context(), id, enabled); err != nil {
			redirectErr(w, r, back, err)
			return
		}
		s.audit(r, map[bool]string{true: "job.enable", false: "job.disable"}[enabled], "job %d %s", id, j.Name)
		redirectMsg(w, r, back, map[bool]string{true: "Job enabled.", false: "Job disabled."}[enabled])
	}
}

func (s *Server) handleJobDelete(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	j, err := s.store.GetJob(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if s.memberOfGroup(w, r, j) {
		return
	}
	if s.needsApproval(w, r, fmt.Sprintf("/jobs/%d", id), "job.delete", id, j.Name, nil) {
		return
	}
	chained := s.store.chainedAfter(r.Context(), id)
	if err := s.store.DeleteJob(r.Context(), id); err != nil {
		redirectErr(w, r, "/jobs", err)
		return
	}
	if chained > 0 {
		// Jobs chained after it never start again: say so (LOW 2).
		s.audit(r, "job.delete", "job %d; %d jobs chained after it no longer start", id, chained)
		redirectMsg(w, r, "/jobs", "Job deleted. Existing backups remain on the storage target. Jobs that ran after it no longer start: choose another job for them (Needs attention on the dashboard lists them).")
		return
	}
	s.audit(r, "job.delete", "job %d", id)
	redirectMsg(w, r, "/jobs", "Job deleted. Existing backups remain on the storage target.")
}

// ---- runs

func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request, user string) {
	q, f := parseRunsQuery(r.URL.Query(), time.Local)
	f.Limit = runsPageSize + 1 // one more: is there an older page?
	runs, err := s.store.ListRuns(r.Context(), f)
	if err != nil {
		s.serverError(w, err)
		return
	}
	older, newer := "", ""
	if len(runs) > runsPageSize {
		runs, older = runs[:runsPageSize], q.URL(q.Page+1)
	}
	if q.Page > 1 {
		newer = q.URL(q.Page - 1)
	}
	jobs, err := s.store.ListJobs(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	agents, err := s.store.ListAgents(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.render(w, r, "runs", pageData{Title: "Activity", Nav: "runs", User: user, Data: map[string]any{"Runs": s.withProgress(r.Context(), runs), "Cancellable": cancellableRuns(runs),
		"Filter": q, "Jobs": jobs, "Agents": agents, "RunTypes": runTypes, "JobTypes": jobTypes, "Statuses": runStatuses, "Older": older, "Newer": newer}})
}

func (s *Server) handleRun(w http.ResponseWriter, r *http.Request, user string) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	run, err := s.store.GetRun(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		s.serverError(w, err)
		return
	}
	run = s.withProgress(r.Context(), []Run{run})[0]
	if !canCommands(r) {
		run = run.withoutCommandOutput() // like the commands, admin-only (S22)
	}
	var backupStats *repo.SnapshotStats
	var restoreStats *restorer.Stats
	var copyStats *CopyRunStats
	var testStats *restorer.SampleStats
	if len(run.Stats) > 0 {
		if isBackupKind(run.Kind) {
			backupStats = &repo.SnapshotStats{}
			_ = json.Unmarshal(run.Stats, backupStats)
		} else if run.Kind == api.KindVerify {
			testStats = &restorer.SampleStats{}
			_ = json.Unmarshal(run.Stats, testStats)
		} else if run.Kind == api.KindCopy {
			copyStats = &CopyRunStats{}
			_ = json.Unmarshal(run.Stats, copyStats)
		} else if run.Kind == api.KindRestore || run.Kind == api.KindImageFileRestore || run.Kind == api.KindM365Restore {
			restoreStats = &restorer.Stats{}
			_ = json.Unmarshal(run.Stats, restoreStats)
		}
	}
	data, err := s.restoreFormData(r.Context(), run)
	if err != nil {
		s.serverError(w, err)
		return
	}
	for k, v := range map[string]any{"BackupStats": backupStats, "RestoreStats": restoreStats, "CopyStats": copyStats, "TestStats": testStats,
		"CopyOfFiles": s.store.copyOfFiles(r.Context(), run), "CopyOfSystem": s.store.copyOfSystem(r.Context(), run), "Image": imageDetails(run),
		"VMRestore": vmRestoreOptions(run), "CrossSource": s.store.crossSource(r.Context(), run), "SystemRestore": systemRestoreOptions(run),
		"Instant": runInstant(run), "InstantStorage": s.instantStorage(r.Context(), run), "BootTests": bootTests(run),
		"Recover": s.recoverOffer(r.Context(), run), "RecoverRun": s.recoverRunData(r.Context(), run), "M365Errors": s.m365ErrorLines(r.Context(), run)} {
		data[k] = v
	}
	if data["Lock"], err = s.store.runLock(r.Context(), run); err != nil {
		s.serverError(w, err)
		return
	}
	data["CanLock"] = run.SnapshotID != "" && !run.Expired && run.TargetID != nil && (isBackupKind(run.Kind) || run.Kind == api.KindCopy || run.Kind == api.KindSQLLog)
	if run.Kind == api.KindM365Restore {
		data["M365Restore"], data["M365Restored"] = m365RestoreOptions(run), m365RestoreDetails(run)
		// The code for the sign-in is for those who may restore only.
		if me := currentUser(r); me.Can(string(PermRestore)) {
			data["M365SignIn"] = s.m365SignIn(run)
		}
	}
	// Deleted on immutable storage: hidden there until its lock ends (B2).
	if run.Expired {
		if until := s.store.hiddenUntil(r.Context(), run.ID); !until.IsZero() {
			data["HiddenUntil"] = until
		}
	}
	// A VM backup that a boot test showed booting (0.61): marked "verified".
	if run.Kind == api.KindVMBackup {
		if at := s.store.bootVerified(r.Context(), run.SnapshotID); !at.IsZero() {
			data["BootVerified"] = &at
		}
	}
	// The log may hold paths, host names and errors of the agent: only
	// those who may download it (the agents permission) see its tail.
	if me := currentUser(r); run.Kind == api.KindAgentLog && me.Can(string(PermAgents)) {
		if text, err := s.store.AgentLog(r.Context(), run.ID); err == nil && text != "" {
			data["AgentLog"] = logTail(text, 200)
		}
	}
	s.render(w, r, "run", pageData{Title: requestLanguage(r).T("Run #%d", run.ID), Nav: "runs", User: user, Data: data})
}

// restoreFormData is what the restore forms (templates/_restore.html) need.
func (s *Server) restoreFormData(ctx context.Context, run Run) (map[string]any, error) {
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		return nil, err
	}
	vm := vmDetails(run)
	var hosts []VMwareHost
	if vm.Platform() == "vmware" {
		all, err := s.store.ListVMwareHosts(ctx)
		if err != nil {
			return nil, err
		}
		for _, h := range all {
			if h.ProxyAgentID != nil {
				hosts = append(hosts, h)
			}
		}
	}
	return map[string]any{
		"Run": run, "Agents": agents, "Inventory": inventories(agents), "VMwareHosts": hosts, "Damaged": damagedPacks(run), "DamagedIndex": damagedIndexFiles(run),
		"Missing": s.store.stillMissing(ctx, run), "VM": vm, "PVEAgents": pveAgents(agents), "VMAgents": hypervisorAgents(agents, vm.Platform()), "VMPlatform": vm.Platform(),
		"System": s.store.runSystem(ctx, run), "LinuxAgents": linuxAgents(agents), "SelectedVMID": 0, "Browsable": s.browsableFileRun(ctx, run),
		"SQL": sqlDetails(run), "SQLPoints": s.store.sqlRestorePoints(ctx, run), "WindowsAgents": sqlRestoreAgents(agents, sqlDetails(run)),
		"SQLInstance": s.store.jobSQLInstance(ctx, run), "SelectedDB": "", "SQLRestore": sqlRestoreOptions(run),
		"M365": s.store.isM365Run(ctx, run), "Containers": containerFiles(run), "RestoreAgent": s.store.restoreAgent(ctx, run),
		"OriginalNote": s.store.originalNote(ctx, run), "CopyUnclear": s.store.copyUnclear(ctx, run), "StepUp": s.fileDownloadStepUp(ctx, run),
		"Cross": s.crossRestoreFormData(ctx, vm, agents),
	}, nil
}

func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	back := fmt.Sprintf("/runs/%d", id)
	// The restore wizard returns to its own page on errors.
	if b := r.FormValue("back"); strings.HasPrefix(b, "/restore?") {
		back = b
	}
	if k := r.FormValue("kind"); k != "vm" && k != "vm-cross" && k != "system" { // system: handleSystemRestore, for the agent it finds
		if err := s.checkRestoreDestination(r, id, formID(r, "agent_id")); err != nil {
			redirectErr(w, r, back, err)
			return
		}
	}
	if r.FormValue("kind") == "sql" {
		s.handleSQLRestore(w, r, id, back)
		return
	}
	if r.FormValue("kind") == "image" {
		s.handleImageRestore(w, r, id, back)
		return
	}
	if r.FormValue("kind") == "vm" {
		s.handleVMRestore(w, r, id, back)
		return
	}
	if r.FormValue("kind") == "vm-cross" {
		s.handleVMCrossRestore(w, r, id, back)
		return
	}
	if r.FormValue("kind") == "system" {
		s.handleSystemRestore(w, r, id, back)
		return
	}
	target := strings.TrimSpace(r.FormValue("target"))
	if r.FormValue("mode") == "original" {
		target = ""
	} else if target == "" {
		redirectErr(w, r, back, errors.New("enter a folder to restore into, or choose original location"))
		return
	}
	includes := lines(r.FormValue("includes"))
	if b, err := s.store.GetRun(r.Context(), id); err == nil {
		if err := s.confirmSystemFiles(r, b); err != nil {
			redirectErr(w, r, back, err)
			return
		}
		if err := s.checkConsoleConfigRestore(r, b, includes); err != nil {
			redirectErr(w, r, back, err)
			return
		}
	}
	rid, err := s.store.QueueRestore(r.Context(), id, formID(r, "agent_id"), target,
		includes, r.FormValue("verify") == "on")
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.audit(r, "restore.files", "run #%d from backup #%d to %q", rid, id, target)
	redirectMsg(w, r, fmt.Sprintf("/runs/%d", rid), "Restore queued.")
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

// Shutdown helper for graceful stop.
func Shutdown(srv *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

// kindTitleEN names a run kind for people (English).
func kindTitleEN(k string) string {
	return map[string]string{"backup": "Backup", "restore": "Restore", "image-backup": "Image backup", "image-restore": "Image restore", "image-file-restore": "File restore from image", "copy": "Backup copy", "verify": "Restore test", "vm-backup": "VM backup", "vm-restore": "VM restore", "agent-update": "Agent update", "agent-log": "Agent log", "agent-uninstall": "Agent uninstall", "repo-check": "Data check", "repo-repair": "Data repair", "repo-scan": "Find existing backups", "target-test": "Connection test", "system-backup": "System backup", "system-restore": "System restore", "vm-file-restore": "File restore from VM", "vm-instant": "Instant VM recovery", "vm-instant-finish": "Instant recovery finish", "vm-instant-discard": "Instant recovery discard", "vm-replica": "Replication", "vm-replica-start": "Replica start", "sql-backup": "Database backup", "sql-log": "Database log backup", "sql-restore": "Database restore", "m365-restore": "Restore into Microsoft 365", "leftover-cleanup": "Leftover clean-up", "recover": "Recovery of an interrupted backup"}[k]
}
