package m365

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The sign-in of a restore: the OAuth 2.0 device code flow with an app
// registration that has delegated permissions only and no secret. The
// tokens exist in the memory of this struct for one run: nothing here writes
// them anywhere, and scrub removes them from every text that leaves it.

// SignIn is what a person needs to sign in for a restore.
type SignIn struct {
	Code  string
	URL   string
	Until time.Time
}

// The permissions a restore asks for, per resource: a token is for one of
// them, the refresh token gets the other's.
const (
	graphScope = "https://graph.microsoft.com/"
	imapScope  = "https://outlook.office.com/IMAP.AccessAsUser.All"
)

// maxSignIn bounds the wait for the sign-in (Microsoft's codes live 15
// minutes).
const maxSignIn = 15 * time.Minute

// pollUnit is a second of the polling interval; tests shorten it.
var pollUnit = time.Second

// errSignInLost ends a restore: Microsoft no longer renews the sign-in.
var errSignInLost = errors.New("Microsoft 365 no longer accepts the sign-in of this restore; start the restore again for what is missing")

type session struct {
	tenant string // GUID or domain, as in the backup
	client string
	http   *http.Client

	// renew lets one goroutine renew a token at a time.
	renew sync.Mutex

	mu      sync.Mutex
	refresh string
	tokens  map[string]accessToken // by scope
	secrets []string               // for scrub

	// Who signed in, from the ID token.
	account, tenantID string

	throttled int
	waited    time.Duration
}

type accessToken struct {
	value   string
	expires time.Time
}

// tokenAnswer is an answer of the device code or token endpoint.
type tokenAnswer struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	ExpiresIn    int    `json:"expires_in"`
	Error        string `json:"error"`
	Description  string `json:"error_description"`

	DeviceCode string `json:"device_code"`
	UserCode   string `json:"user_code"`
	URI        string `json:"verification_uri"`
	Interval   int    `json:"interval"`
}

// wipe forgets the tokens; the session is of no use afterwards.
func (s *session) wipe() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh, s.tokens = "", nil
	clear(s.secrets)
	s.secrets = nil
	s.http.CloseIdleConnections()
}

func (s *session) keepSecret(vals ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range vals {
		if v != "" {
			s.secrets = append(s.secrets, v)
		}
	}
}

// scrub takes the session's secrets out of a text. No error text holds one
// today; a server that echoes a request must not change that.
func (s *session) scrub(text string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.secrets {
		text = strings.ReplaceAll(text, v, "***")
	}
	return text
}

// plainErr drops the address from an error of the HTTP client: the one of
// an upload session is itself a right to write.
func plainErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func (s *session) post(ctx context.Context, endpoint string, form url.Values) (tokenAnswer, int, error) {
	var a tokenAnswer
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	u := LoginURL + "/" + url.PathEscape(s.tenant) + "/oauth2/v2.0/" + endpoint
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return a, 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.http.Do(req)
	if err != nil {
		return a, 0, plainErr(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&a); err != nil {
		return tokenAnswer{}, resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	s.keepSecret(a.AccessToken, a.RefreshToken, a.IDToken, a.DeviceCode)
	return a, resp.StatusCode, nil
}

// err is the refusal in an answer, with what to do about the usual ones.
func (a tokenAnswer) err(status int) error {
	msg, _, _ := strings.Cut(a.Description, "\r\n")
	msg, _, _ = strings.Cut(msg, " Trace ID:")
	hint := ""
	for code, h := range map[string]string{
		"AADSTS7000218": "allow public client flows in the restore app registration (Authentication)",
		"AADSTS700016":  "there is no app with this application (client) ID in the tenant",
		"AADSTS65001":   "grant admin consent for the delegated permissions of the restore app registration, IMAP.AccessAsUser.All of Office 365 Exchange Online included",
		"AADSTS50105":   "assign the restore account to the restore app (Enterprise applications, Users and groups)",
		"AADSTS53003":   "a Conditional Access policy blocks this sign-in (device code flow)",
	} {
		if strings.Contains(a.Description, code) {
			hint = " — " + h
		}
	}
	return &Error{Status: status, Code: a.Error, Message: "sign in to Microsoft 365: " + msg + hint}
}

var guid = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// wantTenant is the ID of the backup's tenant; for one named by a domain
// Microsoft tells it.
func (s *session) wantTenant(ctx context.Context) (string, error) {
	if guid.FindString(s.tenant) == s.tenant {
		return strings.ToLower(s.tenant), nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, LoginURL+"/"+url.PathEscape(s.tenant)+"/v2.0/.well-known/openid-configuration", nil)
	if err != nil {
		return "", err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("look up the tenant %s: %w", s.tenant, plainErr(err))
	}
	defer resp.Body.Close()
	var a struct {
		Issuer string `json:"issuer"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&a)
	id := guid.FindString(a.Issuer)
	if id == "" {
		return "", fmt.Errorf("look up the tenant %s: Microsoft does not know it (HTTP %d)", s.tenant, resp.StatusCode)
	}
	return strings.ToLower(id), nil
}

// signIn runs the device code flow for scope: show gets the code, then it
// waits until the person has signed in, declined or let the code expire.
func (s *session) signIn(ctx context.Context, scope string, show func(SignIn)) error {
	want, err := s.wantTenant(ctx)
	if err != nil {
		return err
	}
	a, status, err := s.post(ctx, "devicecode", url.Values{"client_id": {s.client}, "scope": {scope + " openid profile offline_access"}})
	if err != nil {
		return fmt.Errorf("sign in to Microsoft 365: %w", err)
	}
	if a.DeviceCode == "" || a.UserCode == "" {
		return a.err(status)
	}
	life := time.Duration(a.ExpiresIn) * pollUnit
	if life <= 0 || life > maxSignIn {
		life = maxSignIn
	}
	until := time.Now().Add(life)
	show(SignIn{Code: a.UserCode, URL: a.URI, Until: until})
	interval := time.Duration(min(max(a.Interval, 1), 60)) * pollUnit
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "client_id": {s.client}, "device_code": {a.DeviceCode}}
	for {
		if err := sleep(ctx, interval); err != nil {
			return err
		}
		if time.Now().After(until) {
			return errors.New("nobody signed in to Microsoft 365 in time; nothing was restored. Start the restore again")
		}
		t, status, err := s.post(ctx, "token", form)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || status >= 500 || status == http.StatusTooManyRequests {
			interval = min(interval+pollUnit, 60*pollUnit)
			continue // a connection problem: the code stays valid
		}
		switch t.Error {
		case "":
			return s.accept(t, scope, want)
		case "authorization_pending":
		case "slow_down": // RFC 8628 3.5
			interval += 5 * pollUnit
		case "authorization_declined", "access_denied":
			return errors.New("the sign-in to Microsoft 365 was declined; nothing was restored")
		case "expired_token", "code_expired":
			return errors.New("nobody signed in to Microsoft 365 in time; nothing was restored. Start the restore again")
		default:
			return t.err(status)
		}
	}
}

// accept checks who signed in, and where, before a token is used. The ID
// token came straight from Microsoft over TLS, so its signature needs no
// check (OpenID Connect Core 3.1.3.7).
func (s *session) accept(t tokenAnswer, scope, want string) error {
	if t.AccessToken == "" || t.RefreshToken == "" {
		return errors.New("sign in to Microsoft 365: the answer holds no tokens")
	}
	var c struct {
		Aud  string `json:"aud"`
		TID  string `json:"tid"`
		OID  string `json:"oid"`
		Name string `json:"preferred_username"`
	}
	if parts := strings.Split(t.IDToken, "."); len(parts) == 3 {
		if b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "=")); err == nil {
			_ = json.Unmarshal(b, &c)
		}
	}
	if !strings.EqualFold(c.Aud, s.client) || c.TID == "" {
		return errors.New("sign in to Microsoft 365: the answer does not say who signed in; nothing was restored")
	}
	if !strings.EqualFold(c.TID, want) {
		return fmt.Errorf("the account that signed in belongs to another tenant (%.40q) than the backup (%s); nothing was restored", c.TID, want)
	}
	if c.Name == "" {
		c.Name = "account " + c.OID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.account, s.tenantID = c.Name, strings.ToLower(c.TID)
	s.refresh = t.RefreshToken
	s.tokens = map[string]accessToken{scope: {t.AccessToken, time.Now().Add(time.Duration(t.ExpiresIn) * time.Second)}}
	return nil
}

// token is a valid access token for scope, renewed when it ends soon or is
// the one just refused (old).
func (s *session) token(ctx context.Context, scope, old string) (string, error) {
	s.renew.Lock()
	defer s.renew.Unlock()
	s.mu.Lock()
	t, refresh := s.tokens[scope], s.refresh
	s.mu.Unlock()
	if t.value != "" && t.value != old && time.Until(t.expires) > 5*time.Minute {
		return t.value, nil
	}
	if refresh == "" {
		return "", errSignInLost
	}
	for try := 0; ; try++ {
		a, status, err := s.post(ctx, "token", url.Values{"grant_type": {"refresh_token"}, "client_id": {s.client},
			"refresh_token": {refresh}, "scope": {scope + " offline_access"}})
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err == nil && a.AccessToken != "" {
			s.mu.Lock()
			if a.RefreshToken != "" {
				s.refresh = a.RefreshToken
			}
			s.tokens[scope] = accessToken{a.AccessToken, time.Now().Add(time.Duration(a.ExpiresIn) * time.Second)}
			s.mu.Unlock()
			return a.AccessToken, nil
		}
		if err == nil && status < 500 && status != http.StatusTooManyRequests {
			return "", fmt.Errorf("%w (%w)", errSignInLost, a.err(status))
		}
		if try >= maxTries {
			if err == nil {
				err = a.err(status)
			}
			return "", fmt.Errorf("%w (%w)", errSignInLost, err)
		}
		if err := sleep(ctx, retryWait(try, "")); err != nil {
			return "", err
		}
	}
}

func (s *session) slowed(d time.Duration) {
	s.mu.Lock()
	s.throttled++
	s.waited += d
	s.mu.Unlock()
}

// apiTimeout bounds one call of Graph, uploadTimeout one part of a file.
const (
	apiTimeout    = 3 * time.Minute
	uploadTimeout = 15 * time.Minute
	// maxItemJSON bounds what a call sends and gets (an event with a long
	// text).
	maxItemJSON = 64 << 20
)

// call sends one request to Graph (path below GraphURL, or a next page) with
// body as JSON (nil: none) and decodes the answer into out. Throttling and
// temporary failures are retried.
func (s *session) call(ctx context.Context, scope, method, path string, body, out any) error {
	var data []byte
	if body != nil {
		var err error
		if data, err = json.Marshal(body); err != nil {
			return err
		}
	}
	u := path
	if strings.HasPrefix(path, "/") {
		u = GraphURL + path
	}
	refused := ""
	for try := 0; ; try++ {
		tok, err := s.token(ctx, scope, refused)
		if err != nil {
			return err
		}
		status, after, err := s.once(ctx, tok, method, u, data, body != nil, out)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errGate) || try >= maxTries {
			return err
		}
		switch {
		case status == http.StatusUnauthorized && refused == "":
			refused = tok // ended early: once more with a new one
			continue
		case status == 0, status == http.StatusTooManyRequests, status >= 500 && status != http.StatusInsufficientStorage:
		default:
			return err
		}
		wait := retryWait(try, after)
		if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
			s.slowed(wait)
		}
		if err := sleep(ctx, wait); err != nil {
			return err
		}
	}
}

// once is one try of call; status is 0 without an answer.
func (s *session) once(ctx context.Context, tok, method, u string, data []byte, isJSON bool, out any) (status int, after string, err error) {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(data))
	if err != nil {
		return 0, "", plainErr(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if isJSON {
		req.Header.Set("Content-Type", "application/json")
	} else if method == http.MethodPut {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return 0, "", plainErr(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return resp.StatusCode, resp.Header.Get("Retry-After"), readError(resp)
	}
	if out == nil {
		return resp.StatusCode, "", nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxItemJSON)).Decode(out); err != nil {
		// Not tried again: what the call adds exists already.
		return resp.StatusCode, "", fmt.Errorf("read the answer of Microsoft Graph: %w", err)
	}
	return resp.StatusCode, "", nil
}

// newSession returns a session whose requests all pass the gate and never
// follow a redirect (none of the calls answers with one).
func newSession(tenant, client string) (*session, *restoreGate) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 5 * time.Minute // the last part of a large file takes long
	g := &restoreGate{next: tr}
	return &session{tenant: tenant, client: client, http: &http.Client{Transport: g,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, g
}
