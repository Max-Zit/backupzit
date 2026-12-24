// Package gws backs up Google Workspace accounts (Gmail, Drive, Calendar,
// Contacts) and shared drives through Google's REST APIs, as a service
// account with domain-wide delegation. Backups ask for read-only scopes
// only; restores (restore.go) use another service account whose scopes only
// add.
//
// Everything Google sends is treated as untrusted: sizes, page counts and
// names are bounded before they are used, and no answer or key file chooses
// the host a request or a token goes to.
package gws

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Hosts of Google's APIs; tests replace them with a local server.
var (
	TokenURL     = "https://oauth2.googleapis.com/token" // #nosec G101 -- an address
	DirectoryURL = "https://admin.googleapis.com/admin/directory/v1"
	GmailURL     = "https://gmail.googleapis.com"
	DriveURL     = "https://www.googleapis.com"
	CalendarURL  = "https://www.googleapis.com/calendar/v3"
	PeopleURL    = "https://people.googleapis.com/v1"
)

// Scopes of a backup: they only read.
const (
	ScopeUsers    = "https://www.googleapis.com/auth/admin.directory.user.readonly"
	ScopeGmail    = "https://www.googleapis.com/auth/gmail.readonly"
	ScopeDrive    = "https://www.googleapis.com/auth/drive.readonly"
	ScopeCalendar = "https://www.googleapis.com/auth/calendar.readonly"
	ScopeContacts = "https://www.googleapis.com/auth/contacts.readonly"
)

// Scopes of a restore: they only add, or reach only what the restore's
// service account made itself. ScopeRestoreLabels is optional.
const (
	ScopeRestoreGmail    = "https://www.googleapis.com/auth/gmail.insert"
	ScopeRestoreLabels   = "https://www.googleapis.com/auth/gmail.labels"
	ScopeRestoreDrive    = "https://www.googleapis.com/auth/drive.file"
	ScopeRestoreCalendar = "https://www.googleapis.com/auth/calendar.app.created"
)

// Key is the part of a service account's JSON key a client needs.
type Key struct {
	Email    string // client_email, the issuer
	ClientID string // the numeric ID the domain administrator delegates to
	ID       string // private_key_id
	key      *rsa.PrivateKey
}

// maxKeyFile bounds a key file (real ones have about 2.4 KiB).
const maxKeyFile = 32 << 10

var (
	saEmailRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}@[a-z0-9][a-z0-9.:-]{0,200}\.gserviceaccount\.com$`)
	clientIDRE = regexp.MustCompile(`^[0-9]{5,40}$`)
	keyIDRE    = regexp.MustCompile(`^[0-9a-fA-F]{0,80}$`)
)

// ParseKey reads a service account key file (JSON). Its addresses
// (token_uri and others) are not used. The errors never hold parts of the
// file.
func ParseKey(b []byte) (*Key, error) {
	if len(b) > maxKeyFile {
		return nil, errors.New("this is not a service account key: the file is too large")
	}
	var f struct {
		Type       string `json:"type"`
		Email      string `json:"client_email"`
		ClientID   string `json:"client_id"`
		KeyID      string `json:"private_key_id"`
		PrivateKey string `json:"private_key"`
	}
	if json.Unmarshal(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")), &f) != nil {
		return nil, errors.New("this is not a service account key: paste the whole JSON file Google gave you")
	}
	if f.Type != "service_account" {
		return nil, errors.New("this is not the key of a service account (its type must be \"service_account\")")
	}
	if !saEmailRE.MatchString(f.Email) || !clientIDRE.MatchString(f.ClientID) || !keyIDRE.MatchString(f.KeyID) {
		return nil, errors.New("the service account key is incomplete: paste the whole JSON file Google gave you")
	}
	bad := errors.New("the private key in the service account key cannot be read: paste the whole JSON file Google gave you")
	p, _ := pem.Decode([]byte(f.PrivateKey))
	if p == nil {
		return nil, bad
	}
	k, err := x509.ParsePKCS8PrivateKey(p.Bytes)
	if err != nil {
		return nil, bad
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok || rk.N.BitLen() < 2048 {
		return nil, bad
	}
	return &Key{Email: f.Email, ClientID: f.ClientID, ID: f.KeyID, key: rk}, nil
}

// Error is an error answer of a Google API or of the sign-in.
type Error struct {
	Status  int
	Reason  string // e.g. "rateLimitExceeded", "unauthorized_client"
	Message string
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("%s (%s, HTTP %d)", e.Message, e.Reason, e.Status)
	}
	return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status)
}

// IsNotFound reports that the item or account does not exist.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

// IsNotDelegated reports that the domain administrator has not allowed the
// service account the scope that was asked for.
func IsNotDelegated(err error) bool {
	var e *Error
	return errors.As(err, &e) && (e.Reason == "unauthorized_client" || e.Reason == "access_denied")
}

// Client signs in as one service account.
type Client struct {
	key  *Key
	http *http.Client

	mu        sync.Mutex
	pacers    map[string]*pacer
	throttled int
	waited    time.Duration
}

// NewClient returns a client; nothing is sent before the first call.
func NewClient(k *Key) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 2 * time.Minute
	tr.MaxIdleConnsPerHost = 32
	return &Client{key: k, pacers: map[string]*pacer{}, http: &http.Client{Transport: tr, CheckRedirect: sameHostOnly}}
}

// sameHostOnly refuses a redirect to another host or to plain HTTP: the
// request carries an access token.
func sameHostOnly(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("too many redirects")
	}
	if first := via[0].URL; req.URL.Scheme != first.Scheme || req.URL.Host != first.Host {
		return errors.New("Google sent the request on to another address; not followed")
	}
	return nil
}

// Throttled tells how often Google asked to slow down and how long the
// client waited for it.
func (c *Client) Throttled() (int, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.throttled, c.waited
}

// Session calls Google's APIs as one account of the domain with some
// scopes. A session is safe for use by several goroutines.
type Session struct {
	c      *Client
	User   string
	scopes string

	mu      sync.Mutex
	token   string
	expires time.Time
}

// As returns a session as user with the given scopes. Ask for each API's
// scope in a session of its own: Google refuses the whole sign-in when one
// scope is not delegated.
func (c *Client) As(user string, scopes ...string) *Session {
	return &Session{c: c, User: user, scopes: strings.Join(scopes, " ")}
}

// Check signs in and tells whether the scopes are delegated.
func (s *Session) Check(ctx context.Context) error {
	_, err := s.accessToken(ctx)
	return err
}

func (s *Session) accessToken(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" && time.Until(s.expires) > 5*time.Minute {
		return s.token, nil
	}
	for try := 0; ; try++ {
		wait, err := s.signIn(ctx)
		if err == nil {
			return s.token, nil
		}
		var e *Error
		temporary := !errors.As(err, &e) || e.Status == http.StatusTooManyRequests || e.Status >= 500
		if !temporary || try >= maxTries || ctx.Err() != nil {
			return "", err
		}
		if err := sleep(ctx, retryWait(try, wait)); err != nil {
			return "", err
		}
	}
}

func (s *Session) signIn(ctx context.Context) (retryAfter string, _ error) {
	assertion, err := s.c.key.assertion(s.User, s.scopes, time.Now())
	if err != nil {
		return "", err
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {assertion}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("sign in to Google: %w", err)
	}
	defer resp.Body.Close()
	var tr struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tr); err != nil {
		return resp.Header.Get("Retry-After"), &Error{Status: resp.StatusCode, Message: "sign in to Google: " + http.StatusText(resp.StatusCode)}
	}
	if resp.StatusCode != http.StatusOK || tr.AccessToken == "" {
		return resp.Header.Get("Retry-After"), &Error{Status: resp.StatusCode, Reason: clip(tr.Error), Message: "sign in to Google as " + s.User + ": " + clip(tr.Description)}
	}
	s.token = tr.AccessToken
	s.expires = time.Now().Add(time.Duration(min(max(tr.ExpiresIn, 0), 3600)) * time.Second)
	return "", nil
}

// assertion is the signed JWT a sign-in sends.
func (k *Key) assertion(user, scopes string, now time.Time) (string, error) {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	head := map[string]string{"alg": "RS256", "typ": "JWT"}
	if k.ID != "" {
		head["kid"] = k.ID
	}
	// A minute back: the clock of the agent may be a little ahead.
	claims := map[string]any{"iss": k.Email, "scope": scopes, "aud": "https://oauth2.googleapis.com/token",
		"iat": now.Add(-time.Minute).Unix(), "exp": now.Add(50 * time.Minute).Unix(), "sub": user}
	msg := enc(head) + "." + enc(claims)
	sum := sha256.Sum256([]byte(msg))
	sig, err := rsa.SignPKCS1v15(rand.Reader, k.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", errors.New("the service account key cannot sign")
	}
	return msg + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// clip shortens a text of an error answer to one line.
func clip(s string) string {
	s = strings.Join(strings.Fields(strings.ToValidUTF8(s, "?")), " ")
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "…"
	}
	return s
}

// pacer spreads the calls of one account over time so that they stay below
// Google's quota units per minute; several goroutines share it.
type pacer struct {
	mu   sync.Mutex
	rate float64 // units per second
	next time.Time
}

func (p *pacer) wait(ctx context.Context, units int) error {
	p.mu.Lock()
	now := time.Now()
	// Up to five seconds' worth may go at once after a pause.
	if floor := now.Add(-5 * time.Second); p.next.Before(floor) {
		p.next = floor
	}
	p.next = p.next.Add(time.Duration(float64(units) / p.rate * float64(time.Second)))
	d := p.next.Sub(now)
	p.mu.Unlock()
	if d <= 0 {
		return ctx.Err()
	}
	return sleep(ctx, d)
}

// gmailUnits is what a backup uses of Gmail's 6,000 quota units per minute
// and account; the rest is left to other programs of the same project. A
// variable for tests.
var gmailUnits = 5400.0

// pace waits until the account may use units of Gmail's quota.
func (s *Session) pace(ctx context.Context, units int) error {
	s.c.mu.Lock()
	k := strings.ToLower(s.User)
	p := s.c.pacers[k]
	if p == nil {
		p = &pacer{rate: gmailUnits / 60}
		s.c.pacers[k] = p
	}
	s.c.mu.Unlock()
	return p.wait(ctx, units)
}

// maxTries bounds the retries of throttled and unavailable calls.
const maxTries = 8

// retryWait is the pause before the next try; tests shorten it.
var retryWait = func(try int, retryAfter string) time.Duration {
	if s, err := strconv.Atoi(retryAfter); err == nil && s > 0 && s <= 300 {
		return time.Duration(s) * time.Second
	}
	return time.Duration(1<<min(try, 6))*time.Second + time.Duration(time.Now().UnixNano()%int64(time.Second))
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// do sends a request built by mk (again for each try, so that a body can be
// sent again) and returns the response of a successful call. Throttling and
// temporary failures are retried.
func (s *Session) do(ctx context.Context, mk func() (*http.Request, error)) (*http.Response, error) {
	for try := 0; ; try++ {
		tok, err := s.accessToken(ctx)
		if err != nil {
			return nil, err
		}
		req, err := mk()
		if err != nil {
			return nil, err
		}
		if !ownHost(req.URL) {
			return nil, errors.New("refused to send the sign-in to an address that is not Google's")
		}
		req = req.WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := s.c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil || try >= maxTries {
				return nil, err
			}
			if err := sleep(ctx, retryWait(try, "")); err != nil {
				return nil, err
			}
			continue
		}
		if resp.StatusCode < 300 || resp.StatusCode == http.StatusPermanentRedirect {
			return resp, nil // 308: "resume incomplete" of an upload
		}
		gerr := readError(resp)
		_ = resp.Body.Close()
		slow := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden && rateReason(gerr.Reason)
		retry := slow || resp.StatusCode >= 500
		if resp.StatusCode == http.StatusUnauthorized && try == 0 {
			s.mu.Lock()
			s.token = "" // expired early: sign in again
			s.mu.Unlock()
			retry = true
		}
		if !retry || try >= maxTries {
			return nil, gerr
		}
		wait := retryWait(try, resp.Header.Get("Retry-After"))
		if slow || resp.StatusCode == http.StatusServiceUnavailable {
			s.c.mu.Lock()
			s.c.throttled++
			s.c.waited += wait
			s.c.mu.Unlock()
		}
		if err := sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// ownHost accepts only the hosts above: the request carries an access token.
func ownHost(u *url.URL) bool {
	for _, base := range []string{DirectoryURL, GmailURL, DriveURL, CalendarURL, PeopleURL} {
		if b, err := url.Parse(base); err == nil && u.Scheme == b.Scheme && strings.EqualFold(u.Host, b.Host) && u.User == nil {
			return true
		}
	}
	return false
}

func rateReason(r string) bool {
	return r == "rateLimitExceeded" || r == "userRateLimitExceeded" || r == "RATE_LIMIT_EXCEEDED"
}

func readError(resp *http.Response) *Error {
	var body struct {
		Error struct {
			Message string `json:"message"`
			Status  string `json:"status"`
			Errors  []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
			Details []struct {
				Reason string `json:"reason"`
			} `json:"details"`
		} `json:"error"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	_ = json.Unmarshal(b, &body)
	e := &Error{Status: resp.StatusCode, Message: clip(body.Error.Message)}
	switch {
	case len(body.Error.Errors) > 0 && body.Error.Errors[0].Reason != "":
		e.Reason = clip(body.Error.Errors[0].Reason)
	case len(body.Error.Details) > 0 && body.Error.Details[0].Reason != "":
		e.Reason = clip(body.Error.Details[0].Reason)
	default:
		e.Reason = clip(body.Error.Status)
	}
	if e.Message == "" {
		e.Message = http.StatusText(resp.StatusCode)
	}
	return e
}

// open starts a GET and returns the body, uncompressed on the way.
func (s *Session) open(ctx context.Context, u string) (io.ReadCloser, error) {
	resp, err := s.do(ctx, func() (*http.Request, error) {
		req, err := http.NewRequest(http.MethodGet, u, nil)
		if err == nil {
			req.Header.Set("Accept-Encoding", "identity")
		}
		return req, err
	})
	if err != nil {
		return nil, err
	}
	if enc := strings.TrimSpace(resp.Header.Get("Content-Encoding")); enc != "" && !strings.EqualFold(enc, "identity") {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("the content Google sent has the unknown encoding %.40q", enc)
	}
	return resp.Body, nil
}

// maxJSON bounds one answer (a raw message is read by its own reader).
const maxJSON = 64 << 20

// getJSON decodes one answer; one that stops making progress is asked for
// once more.
func (s *Session) getJSON(ctx context.Context, u string, v any) error {
	b, err := s.getBody(ctx, u)
	if errors.Is(err, errNoProgress) && ctx.Err() == nil {
		b, err = s.getBody(ctx, u)
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return errors.New("Google sent an answer that cannot be read")
	}
	return nil
}

func (s *Session) getBody(ctx context.Context, u string) ([]byte, error) {
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rc, err := s.open(dctx, u)
	if err != nil {
		return nil, err
	}
	g := guardDownload(dctx, cancel, rc)
	defer g.Close()
	b, err := io.ReadAll(io.LimitReader(g, maxJSON+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxJSON {
		return nil, errors.New("an answer of Google is larger than 64 MiB; stopped")
	}
	return b, nil
}

// maxPages bounds the pages of one list. A variable for tests.
var maxPages = 100000

// pages reads a list page by page: field is the name of the items in the
// answer, base the address with its parameters (without pageToken). units is
// what one page costs of Gmail's quota (0: another API).
func pages[T any](ctx context.Context, s *Session, base, field string, units int, fn func([]T) error) error {
	return rawPages(ctx, s, base, units, func(page map[string]json.RawMessage) error {
		var items []T
		if raw := page[field]; len(raw) > 0 {
			if err := json.Unmarshal(raw, &items); err != nil {
				return errors.New("Google sent a list that cannot be read")
			}
		}
		return fn(items)
	})
}

// rawPages is pages for lists of which more than the items is needed.
func rawPages(ctx context.Context, s *Session, base string, units int, fn func(map[string]json.RawMessage) error) error {
	u, err := url.Parse(base)
	if err != nil {
		return err
	}
	q := u.Query()
	last := ""
	for n := 0; ; n++ {
		if n == maxPages {
			return fmt.Errorf("more than %d pages from Google for one list; stopped", maxPages)
		}
		if units > 0 {
			if err := s.pace(ctx, units); err != nil {
				return err
			}
		}
		u.RawQuery = q.Encode()
		var page map[string]json.RawMessage
		if err := s.getJSON(ctx, u.String(), &page); err != nil {
			return err
		}
		if err := fn(page); err != nil {
			return err
		}
		next := ""
		if raw := page["nextPageToken"]; len(raw) > 0 {
			_ = json.Unmarshal(raw, &next)
		}
		if next == "" {
			return nil
		}
		if next == last {
			return errors.New("Google sent the same page of a list again; stopped")
		}
		last = next
		q.Set("pageToken", next)
	}
}

// User is an account of the domain.
type User struct {
	ID        string `json:"id"`
	Email     string `json:"primaryEmail"`
	Suspended bool   `json:"suspended"`
	Archived  bool   `json:"archived"`
	Mailbox   bool   `json:"isMailboxSetup"`
	Name      struct {
		Full string `json:"fullName"`
	} `json:"name"`
}

const userFields = "id,primaryEmail,suspended,archived,isMailboxSetup,name/fullName"

// Users lists the accounts of the domain; admin is an account that may read
// the users in Google's admin console.
func (c *Client) Users(ctx context.Context, admin string) ([]User, error) {
	var out []User
	q := url.Values{"customer": {"my_customer"}, "maxResults": {"500"}, "orderBy": {"email"}, "fields": {"nextPageToken,users(" + userFields + ")"}}
	err := pages(ctx, c.As(admin, ScopeUsers), DirectoryURL+"/users?"+q.Encode(), "users", 0, func(us []User) error {
		out = append(out, us...)
		return nil
	})
	return out, err
}

// User reads one account by its address.
func (c *Client) User(ctx context.Context, admin, email string) (User, error) {
	var u User
	err := c.As(admin, ScopeUsers).getJSON(ctx, DirectoryURL+"/users/"+url.PathEscape(email)+"?fields="+url.QueryEscape(userFields), &u)
	return u, err
}

// SharedDrive is a shared drive of the domain.
type SharedDrive struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// SharedDrives lists the shared drives of the domain as an administrator.
func (c *Client) SharedDrives(ctx context.Context, admin string) ([]SharedDrive, error) {
	var out []SharedDrive
	q := url.Values{"pageSize": {"100"}, "useDomainAdminAccess": {"true"}, "fields": {"nextPageToken,drives(id,name)"}}
	err := pages(ctx, c.As(admin, ScopeDrive), DriveURL+"/drive/v3/drives?"+q.Encode(), "drives", 0, func(ds []SharedDrive) error {
		out = append(out, ds...)
		return nil
	})
	return out, err
}
