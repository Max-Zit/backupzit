package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// Brute-force protection of the sign-in. Failed sign-ins (password, second
// factor, API tokens) are counted per client address and per username in
// memory. An address that reaches the limit is blocked in the database, so
// a restart does not release it; repeated offenders are blocked for twice
// as long each time. A username that fails too often from many addresses
// is only throttled for the window, so a guesser cannot lock out the
// administrator for long.

const settingLoginProtection = "login_protection"

// LoginProtection are the brute-force settings (Settings → Sign-in & security).
type LoginProtection struct {
	// MaxAttempts failed sign-ins from one address within WindowMinutes
	// block that address for BlockMinutes.
	MaxAttempts   int `json:"max_attempts"`
	WindowMinutes int `json:"window_minutes"`
	BlockMinutes  int `json:"block_minutes"`
	// Progressive doubles the block for every repeated block within a day,
	// up to maxBlock.
	Progressive bool `json:"progressive"`
	// MaxUserAttempts failed sign-ins for one username (from any address)
	// within the window refuse further attempts for it until the window passes.
	MaxUserAttempts int `json:"max_user_attempts"`
	// TrustedNetworks are never blocked (CIDRs or single addresses).
	TrustedNetworks []string `json:"trusted_networks,omitempty"`
	// TrustedProxies are reverse proxies whose X-Forwarded-For header
	// names the real client address.
	TrustedProxies []string `json:"trusted_proxies,omitempty"`
	// Notify sends an email when an address is blocked.
	Notify bool `json:"notify"`
}

var defaultLoginProtection = LoginProtection{MaxAttempts: 5, WindowMinutes: 15, BlockMinutes: 30, Progressive: true, MaxUserAttempts: 20, Notify: true}

const maxBlock = 7 * 24 * time.Hour

func (x LoginProtection) Validate() error {
	switch {
	case x.MaxAttempts < 3 || x.MaxAttempts > 100:
		return errors.New("failed attempts per address must be between 3 and 100")
	case x.WindowMinutes < 1 || x.WindowMinutes > 1440:
		return errors.New("the counting period must be between 1 minute and 24 hours")
	case x.BlockMinutes < 1 || x.BlockMinutes > 10080:
		return errors.New("the block must last between 1 minute and 7 days")
	case x.MaxUserAttempts < x.MaxAttempts || x.MaxUserAttempts > 1000:
		return errors.New("failed attempts per username must be between the per-address limit and 1000")
	}
	for _, list := range [][]string{x.TrustedNetworks, x.TrustedProxies} {
		if len(list) > 50 {
			return errors.New("at most 50 trusted networks or proxies")
		}
		for _, n := range list {
			if _, err := parsePrefix(n); err != nil {
				return fmt.Errorf("%q is not an IP address or network (e.g. 192.168.1.0/24)", n)
			}
		}
	}
	return nil
}

func (x LoginProtection) Window() time.Duration { return time.Duration(x.WindowMinutes) * time.Minute }

// blockFor is the length of the strikes-th block of an address.
func (x LoginProtection) blockFor(strikes int) time.Duration {
	d := time.Duration(x.BlockMinutes) * time.Minute
	if x.Progressive {
		for i := 1; i < strikes && d < maxBlock; i++ {
			d *= 2
		}
	}
	return min(d, maxBlock)
}

// parsePrefix accepts "10.0.0.0/8", "192.168.1.5" and IPv6 forms.
func parsePrefix(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		return p.Masked(), err
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	return netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()), nil
}

func inPrefixes(ip string, list []string) bool {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	a = a.Unmap()
	for _, n := range list {
		if p, err := parsePrefix(n); err == nil && p.Contains(a) {
			return true
		}
	}
	return false
}

// splitNetworks reads a textarea of networks (one per line or comma separated).
func splitNetworks(s string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == ',' || r == ' ' || r == '\r' || r == '\t' }) {
		out = append(out, f)
	}
	return out
}

// loginGuard counts failures and blocks addresses.
type loginGuard struct {
	store *Store
	now   func() time.Time

	mu         sync.Mutex
	fails      map[string][]time.Time
	blockMails []time.Time // when emails about blocks went out
	// slots serialize the checks per address and username (Begin).
	slots map[string]*slot
	// cached settings
	cfg   LoginProtection
	cfgAt time.Time
	// cfgKnown: cfg was read from the database.
	cfgKnown bool

	// onBlock is called (asynchronously) when an address is blocked.
	onBlock func(ip string, until time.Time, strikes int, reason string)
}

func newLoginGuard(store *Store, now func() time.Time) *loginGuard {
	return &loginGuard{store: store, now: now, fails: map[string][]time.Time{}}
}

func (g *loginGuard) settings(ctx context.Context) LoginProtection {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.settingsLocked(ctx)
}

func (g *loginGuard) settingsLocked(ctx context.Context) LoginProtection {
	if time.Since(g.cfgAt) < 30*time.Second {
		return g.cfg
	}
	if g.store == nil {
		return defaultLoginProtection
	}
	x := defaultLoginProtection
	if err := g.store.protectionSetting(ctx, settingLoginProtection, &x); err != nil {
		// The last limits and trusted proxies stay in force.
		slog.Error("read the sign-in protection settings", "err", err)
		if !g.cfgKnown {
			return defaultLoginProtection
		}
		g.cfgAt = time.Now().Add(settingRetry - 30*time.Second)
		return g.cfg
	}
	if x.Validate() != nil {
		x = defaultLoginProtection
	}
	g.cfg, g.cfgAt, g.cfgKnown = x, time.Now(), true
	return x
}

func (g *loginGuard) reload() {
	g.mu.Lock()
	g.cfgAt = time.Time{}
	g.mu.Unlock()
}

// ClientIP is the address of the browser: the connection's address, or for
// a trusted reverse proxy the last address in X-Forwarded-For that is not
// itself a trusted proxy.
func (g *loginGuard) ClientIP(r *http.Request) string {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	if a, err := netip.ParseAddr(ip); err == nil {
		ip = a.Unmap().String()
	}
	cfg := g.settings(r.Context())
	if len(cfg.TrustedProxies) == 0 || !inPrefixes(ip, cfg.TrustedProxies) {
		return ip
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		h := strings.TrimSpace(hops[i])
		a, err := netip.ParseAddr(h)
		if err != nil {
			break
		}
		ip = a.Unmap().String()
		if !inPrefixes(ip, cfg.TrustedProxies) {
			break
		}
	}
	return ip
}

func userKey(username string) string { return "user:" + strings.ToLower(strings.TrimSpace(username)) }

// recent drops failures older than the window and returns the rest.
func (g *loginGuard) recent(key string, window time.Duration) []time.Time {
	cut := g.now().Add(-window)
	f := g.fails[key]
	i := 0
	for i < len(f) && f[i].Before(cut) {
		i++
	}
	f = f[i:]
	if len(f) == 0 {
		delete(g.fails, key)
		return nil
	}
	g.fails[key] = f
	return f
}

// beginWait bounds how long an attempt waits for the one before it from the
// same address or for the same username.
const beginWait = 20 * time.Second

// slot lets one password or code check at a time run per address and per
// username; n counts the requests holding or waiting for it.
type slot struct {
	ch chan struct{}
	n  int
}

func (g *loginGuard) enter(ctx context.Context, key string) (*slot, bool) {
	g.mu.Lock()
	if g.slots == nil {
		g.slots = map[string]*slot{}
	}
	s := g.slots[key]
	if s == nil {
		s = &slot{ch: make(chan struct{}, 1)}
		g.slots[key] = s
	}
	s.n++
	g.mu.Unlock()
	select {
	case s.ch <- struct{}{}:
		return s, true
	case <-ctx.Done():
		g.unref(key, s)
		return nil, false
	}
}

func (g *loginGuard) unref(key string, s *slot) {
	g.mu.Lock()
	s.n--
	if s.n == 0 && g.slots[key] == s {
		delete(g.slots, key)
	}
	g.mu.Unlock()
}

// Begin starts a password or code check: it waits until the checks before
// it from the same address and for the same username have finished (and
// recorded their failures), then returns how long the sign-in has to wait
// as Blocked does. Without it, many parallel requests all pass Blocked
// before the first failure is counted and get many guesses. Waiting is
// preferred over refusing, so users behind one NAT address are only
// delayed. release must be called when the check has been recorded (Fail
// or Success); calling it again does nothing. Addresses in the trusted
// networks only wait per username.
func (g *loginGuard) Begin(r *http.Request, username string) (release func(), wait time.Duration) {
	// The form is read before the place in the queue is taken: a body that
	// trickles in must not hold up the others of the address (L5).
	_ = r.ParseForm()
	ctx, cancel := context.WithTimeout(r.Context(), beginWait)
	defer cancel()
	ip := g.ClientIP(r)
	var keys []string
	if !inPrefixes(ip, g.settings(r.Context()).TrustedNetworks) {
		keys = append(keys, "ip:"+guardAddr(ip))
	}
	if username != "" {
		keys = append(keys, userKey(username))
	}
	type held struct {
		key string
		s   *slot
	}
	var hs []held
	var once sync.Once
	release = func() {
		once.Do(func() {
			for i := len(hs) - 1; i >= 0; i-- {
				<-hs[i].s.ch
				g.unref(hs[i].key, hs[i].s)
			}
		})
	}
	for _, k := range keys {
		s, ok := g.enter(ctx, k)
		if !ok {
			release()
			return func() {}, time.Minute // too many checks at once: try again shortly
		}
		hs = append(hs, held{k, s})
	}
	return release, g.Blocked(r, username)
}

// guardAddr is what the failed sign-ins of an address are counted under: an
// IPv6 address of the internet counts with its whole /64, which one computer
// has to itself and can change its address in for every try. IPv4, private
// (fd00::/8) and link-local addresses count one by one: there a /64 is a
// whole office.
func guardAddr(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil || !a.Is6() || a.Is4In6() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLoopback() {
		return ip
	}
	p, err := a.WithZone("").Prefix(64)
	if err != nil {
		return ip
	}
	return p.String()
}

// Blocked returns how long a sign-in from r for username has to wait, or 0.
// An empty username checks only the address.
func (g *loginGuard) Blocked(r *http.Request, username string) time.Duration {
	ctx := r.Context()
	ip := g.ClientIP(r)
	cfg := g.settings(ctx)
	var wait time.Duration
	if !inPrefixes(ip, cfg.TrustedNetworks) && g.store != nil {
		var until time.Time
		err := g.store.db.QueryRow(ctx, `SELECT until FROM login_blocks WHERE ip=$1`, guardAddr(ip)).Scan(&until)
		if err == nil && until.After(g.now()) {
			wait = until.Sub(g.now())
		}
	}
	if username != "" {
		g.mu.Lock()
		if f := g.recent(userKey(username), cfg.Window()); len(f) >= cfg.MaxUserAttempts {
			if w := f[len(f)-cfg.MaxUserAttempts].Add(cfg.Window()).Sub(g.now()); w > wait {
				wait = w
			}
		}
		g.mu.Unlock()
	}
	return wait
}

// Fail records a failed sign-in and blocks the address when it reached the limit.
func (g *loginGuard) Fail(r *http.Request, username, what string) {
	ctx := r.Context()
	ip := g.ClientIP(r)
	cfg := g.settings(ctx)
	g.mu.Lock()
	if len(g.fails) > 10000 { // bound memory under a distributed attack
		for k := range g.fails {
			g.recent(k, cfg.Window())
		}
	}
	now := g.now()
	if username != "" {
		k := userKey(username)
		g.fails[k] = append(g.recent(k, cfg.Window()), now)
	}
	block := false
	if !inPrefixes(ip, cfg.TrustedNetworks) {
		k := "ip:" + guardAddr(ip)
		g.fails[k] = append(g.recent(k, cfg.Window()), now)
		if len(g.fails[k]) >= cfg.MaxAttempts {
			block = true
			delete(g.fails, k)
		}
	}
	g.mu.Unlock()
	if !block || g.store == nil {
		return
	}
	reason := fmt.Sprintf("%d failed %s", cfg.MaxAttempts, what)
	if username != "" {
		reason += fmt.Sprintf(", last as %q", clip(username, 64))
	}
	until, strikes, err := g.store.blockAddress(ctx, guardAddr(ip), cfg, now, reason)
	if err != nil {
		return
	}
	if g.onBlock != nil {
		go g.onBlock(guardAddr(ip), until, strikes, reason)
	}
}

// Success clears the failures of the username. The address keeps its
// count until the window ends: otherwise one valid account would let an
// address reset its counter between guesses at many other usernames.
func (g *loginGuard) Success(_ *http.Request, username string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.fails, userKey(username))
}

// LoginBlock is a blocked address.
type LoginBlock struct {
	IP        string
	Until     time.Time
	Strikes   int
	Reason    string
	BlockedAt time.Time
}

// blockAddress blocks ip; an address blocked again within a day of its last
// block counts one more strike.
func (s *Store) blockAddress(ctx context.Context, ip string, cfg LoginProtection, now time.Time, reason string) (time.Time, int, error) {
	strikes := 1
	var prevUntil time.Time
	var prev int
	err := s.db.QueryRow(ctx, `SELECT until, strikes FROM login_blocks WHERE ip=$1`, ip).Scan(&prevUntil, &prev)
	if err == nil && now.Sub(prevUntil) < 24*time.Hour {
		strikes = prev + 1
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, 0, err
	}
	until := now.Add(cfg.blockFor(strikes))
	_, err = s.db.Exec(ctx, `INSERT INTO login_blocks(ip, until, strikes, reason, blocked_at) VALUES($1,$2,$3,$4,$5)
		ON CONFLICT (ip) DO UPDATE SET until=$2, strikes=$3, reason=$4, blocked_at=$5`, ip, until, strikes, clip(reason, 300), now)
	return until, strikes, err
}

// ListLoginBlocks returns the addresses blocked now and forgets blocks that
// ended more than a day ago (their strikes no longer count).
func (s *Store) ListLoginBlocks(ctx context.Context, now time.Time) ([]LoginBlock, error) {
	if _, err := s.db.Exec(ctx, `DELETE FROM login_blocks WHERE until < $1`, now.Add(-24*time.Hour)); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `SELECT ip, until, strikes, reason, blocked_at FROM login_blocks WHERE until > $1 ORDER BY blocked_at DESC`, now)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (LoginBlock, error) {
		var b LoginBlock
		err := r.Scan(&b.IP, &b.Until, &b.Strikes, &b.Reason, &b.BlockedAt)
		return b, err
	})
}

// UnblockAddress lifts the block of ip ("all" lifts every block) and forgets its strikes.
func (s *Store) UnblockAddress(ctx context.Context, ip string) (int64, error) {
	var tag interface{ RowsAffected() int64 }
	var err error
	if ip == "all" {
		tag, err = s.db.Exec(ctx, `DELETE FROM login_blocks`)
	} else {
		tag, err = s.db.Exec(ctx, `DELETE FROM login_blocks WHERE ip=$1 OR ip=$2`, ip, guardAddr(ip))
	}
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// maxBlockMails is how many emails about blocked addresses go out in an hour:
// an attack from many addresses must not flood the mailboxes.
const maxBlockMails = 10

// mailBlock tells whether an email about one more block may be sent, and
// whether it is the last one for now.
func (g *loginGuard) mailBlock() (ok, last bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	kept := g.blockMails[:0]
	for _, t := range g.blockMails {
		if now.Sub(t) < time.Hour {
			kept = append(kept, t)
		}
	}
	g.blockMails = kept
	if len(kept) >= maxBlockMails {
		return false, false
	}
	g.blockMails = append(g.blockMails, now)
	return true, len(g.blockMails) == maxBlockMails
}

// notifyBlock writes the audit log and, if enabled, emails the administrators.
func (s *Server) notifyBlock(ip string, until time.Time, strikes int, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	detail := fmt.Sprintf("%s blocked until %s (block %d): %s", ip, until.Local().Format("2006-01-02 15:04"), strikes, reason)
	if _, err := s.store.AppendAudit(ctx, "", "security.ip_blocked", detail, ip); err != nil {
		s.log.Error("audit log", "err", err)
	}
	s.log.Warn("address blocked after failed sign-ins", "ip", ip, "until", until, "strikes", strikes, "reason", reason)
	if !s.guard.settings(ctx).Notify {
		return
	}
	mail, last := s.guard.mailBlock()
	if !mail {
		return // in the audit log and under Settings
	}
	more := func(l *language) string {
		if !last {
			return ""
		}
		return l.T("Many addresses were blocked within an hour. No more emails about blocks are sent for now; all of them are listed under Settings → Sign-in & security and in the audit log.") + "\n\n"
	}
	s.mailAdmins(ctx, func(l *language) (string, string) {
		return "[BackupZit] " + l.T("Sign-in blocked for %s", ip),
			l.T("BackupZit blocked the address %s after repeated failed sign-ins to the console.", ip) + "\n\n" +
				l.T("Reason:") + " " + reason + "\n" +
				l.T("Blocked until:") + " " + until.Local().Format("2006-01-02 15:04:05") + "\n" +
				l.T("Block number: %d (repeated blocks last longer)", strikes) + "\n\n" + more(l) +
				l.T("If this was you or a colleague, lift the block under Settings → Sign-in & security.") + "\n" +
				l.T("That does not work from the blocked address itself: use another one, or run this on the server: %s", "backupzit-server --unblock-ip "+ip) + "\n" +
				l.T("Otherwise someone is trying to guess passwords: make sure the console is not reachable from the internet and that every account has a strong password and two-factor authentication.") + "\n"
	})
}

func (s *Server) handleSettingsLoginProtection(w http.ResponseWriter, r *http.Request, user string) {
	// The limits and the trusted networks and proxies decide who can guess
	// passwords at will: a stolen session could lift them (M-41).
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, "/settings/security", err)
		return
	}
	num := func(name string) (int, error) { return strconv.Atoi(strings.TrimSpace(r.FormValue(name))) }
	var x LoginProtection
	var errs [4]error
	x.MaxAttempts, errs[0] = num("max_attempts")
	x.WindowMinutes, errs[1] = num("window_minutes")
	x.BlockMinutes, errs[2] = num("block_minutes")
	x.MaxUserAttempts, errs[3] = num("max_user_attempts")
	for _, err := range errs {
		if err != nil {
			redirectErr(w, r, "/settings/security", errors.New("enter whole numbers"))
			return
		}
	}
	x.Progressive = r.FormValue("progressive") == "on"
	x.Notify = r.FormValue("notify") == "on"
	x.TrustedNetworks = splitNetworks(r.FormValue("trusted_networks"))
	x.TrustedProxies = splitNetworks(r.FormValue("trusted_proxies"))
	if err := x.Validate(); err != nil {
		redirectErr(w, r, "/settings/security", err)
		return
	}
	if err := s.store.SetSetting(r.Context(), settingLoginProtection, x); err != nil {
		s.serverError(w, err)
		return
	}
	s.guard.reload()
	s.audit(r, "settings.login_protection", "%d attempts / %d min, block %d min (progressive %v), %d per username, trusted %v, proxies %v",
		x.MaxAttempts, x.WindowMinutes, x.BlockMinutes, x.Progressive, x.MaxUserAttempts, x.TrustedNetworks, x.TrustedProxies)
	redirectMsg(w, r, "/settings/security", "Brute-force protection saved.")
}

var errOwnAddressBlocked = errors.New("Your own address is blocked, so nothing can be confirmed from it. Lift the block from another address, or on the server with: backupzit-server --unblock-ip all")

func (s *Server) handleUnblockAddress(w http.ResponseWriter, r *http.Request, user string) {
	ip := strings.TrimSpace(r.FormValue("ip"))
	l := requestLanguage(r)
	text := l.T("Lift all blocks?")
	if ip != "all" {
		// A block of an IPv6 address is one of its /64 network (guardAddr).
		if _, err := parsePrefix(ip); err != nil {
			redirectErr(w, r, "/settings/security", errors.New("invalid address"))
			return
		}
		text = l.T("Lift the block of %v?", ip)
	}
	// A stolen session could otherwise go on guessing the password or the
	// code that the confirmations ask for. So nobody confirms from a blocked
	// address, its owner neither.
	if s.guard.Blocked(r, "") > 0 {
		redirectErr(w, r, "/settings/security", errOwnAddressBlocked)
		return
	}
	if !s.stepUp(w, r, user, "Unblock", text, "/settings/security", "ip") {
		return
	}
	n, err := s.store.UnblockAddress(r.Context(), ip)
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r, "security.ip_unblocked", "%s", ip)
	redirectMsg(w, r, "/settings/security", fmt.Sprintf("%d address(es) unblocked.", n))
}

// Secure tells whether the browser reached the console over HTTPS: directly,
// or through a trusted reverse proxy that says so in X-Forwarded-Proto.
// Cookies of such requests are marked Secure.
func (g *loginGuard) Secure(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	if a, err := netip.ParseAddr(ip); err == nil {
		ip = a.Unmap().String()
	}
	cfg := g.settings(r.Context())
	return len(cfg.TrustedProxies) > 0 && inPrefixes(ip, cfg.TrustedProxies) &&
		strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}
