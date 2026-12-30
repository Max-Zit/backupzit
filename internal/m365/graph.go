// Package m365 backs up Microsoft 365 mailboxes (Exchange Online) and
// OneDrive through Microsoft Graph, with an app registration of the
// tenant (client credentials). Only reading permissions are needed:
// User.Read.All, Mail.Read and Files.Read.All.
package m365

import (
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Endpoints; tests point them at a local server.
var (
	LoginURL = "https://login.microsoftonline.com"
	GraphURL = "https://graph.microsoft.com/v1.0"
)

// Credentials of an app registration.
type Credentials struct {
	Tenant string // directory (tenant) ID or a domain of the tenant
	Client string // application (client) ID
	Secret string
}

// Client calls Microsoft Graph as the application.
type Client struct {
	cred Credentials
	http *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
	roles   []string

	// throttled counts answers that asked to slow down (429, 503) and
	// waited the time spent waiting for them.
	throttled int
	waited    time.Duration
	// pauses: until when a service is left alone (serviceOf).
	pauses map[string]time.Time
	held   atomic.Int64 // items of drive listings in memory (maxDriveItems)
}

// NewClient returns a client; nothing is sent before the first call.
func NewClient(c Credentials) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// Downloads may take long; an answer that does not start ends here.
	tr.ResponseHeaderTimeout = 2 * time.Minute
	// Several accounts and downloads at once: keep their connections (over HTTP/2
	// they share one anyway).
	tr.MaxIdleConnsPerHost = 32
	return &Client{cred: c, http: &http.Client{Transport: tr}}
}

// Error is an error answer of Microsoft Graph or of the sign-in.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s: %s (HTTP %d)", e.Code, e.Message, e.Status)
	}
	return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status)
}

// IsNotFound reports a missing mailbox, drive or item.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && (e.Status == http.StatusNotFound ||
		e.Code == "MailboxNotEnabledForRESTAPI" || e.Code == "MailboxNotHostedInExchangeOnline" || e.Code == "ResourceNotFound")
}

// IsLocked reports a OneDrive or SharePoint site that exists but is locked in
// Microsoft 365 (an account without a license for a while, or an
// administrator's lock): nothing can be read from it (#195).
func IsLocked(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusLocked
}

// Throttled reports how often Microsoft asked to slow down and how long
// the client waited.
func (c *Client) Throttled() (int, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.throttled, c.waited
}

// Roles are the application permissions in the current token.
func (c *Client) Roles(ctx context.Context) ([]string, error) {
	if _, err := c.accessToken(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.roles...), nil
}

func (c *Client) accessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Until(c.expires) > 5*time.Minute {
		return c.token, nil
	}
	form := url.Values{
		"client_id":     {c.cred.Client},
		"client_secret": {c.cred.Secret},
		"grant_type":    {"client_credentials"},
		"scope":         {"https://graph.microsoft.com/.default"},
	}
	u := LoginURL + "/" + url.PathEscape(c.cred.Tenant) + "/oauth2/v2.0/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("sign in to Microsoft 365: %w", err)
	}
	defer resp.Body.Close()
	var tr struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tr); err != nil {
		return "", fmt.Errorf("sign in to Microsoft 365: HTTP %d", resp.StatusCode)
	}
	if tr.AccessToken == "" {
		// Keep the explanation, not the trace and correlation IDs.
		msg, _, _ := strings.Cut(tr.Description, "\r\n")
		msg, _, _ = strings.Cut(msg, " Trace ID:")
		return "", &Error{Status: resp.StatusCode, Code: tr.Error, Message: "sign in to Microsoft 365: " + msg}
	}
	c.token = tr.AccessToken
	c.expires = time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second)
	c.roles = tokenRoles(tr.AccessToken)
	return c.token, nil
}

// tokenRoles reads the "roles" claim (application permissions).
func tokenRoles(tok string) []string {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return nil
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil
	}
	var claims struct {
		Roles []string `json:"roles"`
	}
	_ = json.Unmarshal(b, &claims)
	return claims.Roles
}

// maxTries bounds retries of throttled (429) and unavailable (5xx) calls.
const maxTries = 8

// retryWait is the pause before the next try; tests shorten it.
var retryWait = func(try int, retryAfter string) time.Duration {
	if s, err := strconv.Atoi(retryAfter); err == nil && s > 0 && s <= 300 {
		return time.Duration(s) * time.Second
	}
	return time.Duration(1<<min(try, 6)) * time.Second
}

// do sends a GET to Graph (path relative to GraphURL, or an absolute
// nextLink) and returns the response of a successful call. Throttling and
// temporary failures are retried.
func (c *Client) do(ctx context.Context, path string) (*http.Response, error) {
	u := path
	if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
		u = GraphURL + path
	}
	service := serviceOf(u)
	for try := 0; ; try++ {
		if err := c.waitFor(ctx, service); err != nil {
			return nil, err
		}
		tok, err := c.accessToken(ctx)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if p, ok := ctx.Value(preferKey{}).(string); ok {
			req.Header.Set("Prefer", p)
		}
		if ctx.Value(identityKey{}) != nil {
			req.Header.Set("Accept-Encoding", "identity")
		}
		resp, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil || try >= maxTries {
				// Without the address: a file is fetched from one that is
				// itself the right to read it.
				return nil, plainErr(err)
			}
			if err := sleep(ctx, retryWait(try, "")); err != nil {
				return nil, err
			}
			continue
		}
		if resp.StatusCode < 300 {
			return resp, nil
		}
		gerr := readError(resp)
		_ = resp.Body.Close()
		retry := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		if resp.StatusCode == http.StatusUnauthorized && try == 0 {
			c.mu.Lock()
			c.token = "" // expired early: sign in again
			c.mu.Unlock()
			retry = true
		}
		if !retry || try >= maxTries {
			return nil, gerr
		}
		wait := retryWait(try, resp.Header.Get("Retry-After"))
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			c.mu.Lock()
			c.throttled++
			c.waited += wait
			if until := time.Now().Add(wait); until.After(c.pauses[service]) {
				if c.pauses == nil {
					c.pauses = map[string]time.Time{}
				}
				c.pauses[service] = until
			}
			c.mu.Unlock()
		}
		if err := sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// serviceOf names what Microsoft counts requests by: a mailbox for Exchange
// Online, all drives and sites together for SharePoint and OneDrive.
func serviceOf(u string) string {
	p := strings.TrimPrefix(u, GraphURL)
	if rest, ok := strings.CutPrefix(p, "/users('"); ok { // as Microsoft may write it in a next link
		p = "/users/" + strings.Replace(rest, "')", "", 1)
	}
	if strings.HasPrefix(p, "/users/") {
		id, rest, _ := strings.Cut(p[len("/users/"):], "/")
		if !strings.HasPrefix(rest, "drive") {
			return "mailbox " + id
		}
	}
	return "files"
}

// waitFor waits while Microsoft asked to slow down: several requests run at
// once, and the others must not go on against the limit.
func (c *Client) waitFor(ctx context.Context, service string) error {
	for {
		c.mu.Lock()
		d := time.Until(c.pauses[service])
		c.mu.Unlock()
		if d <= 0 {
			return nil
		}
		if err := sleep(ctx, d); err != nil {
			return err
		}
	}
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

func readError(resp *http.Response) error {
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	_ = json.Unmarshal(b, &body)
	e := &Error{Status: resp.StatusCode, Code: body.Error.Code, Message: body.Error.Message}
	if e.Message == "" {
		e.Message = http.StatusText(resp.StatusCode)
	}
	return e
}

// download opens an item's content (#190). It asks for the bytes as they are:
// the backups that spun all read from the transparent gzip reader of Go's
// HTTP client, which is used only when the client asks for gzip itself. A
// server that compresses all the same is still understood.
func (c *Client) download(ctx context.Context, path string) (io.ReadCloser, error) {
	resp, err := c.do(context.WithValue(ctx, identityKey{}, true), path)
	if err != nil {
		return nil, err
	}
	switch enc := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))); enc {
	case "", "identity":
		return resp.Body, nil
	case "gzip":
		zr, err := gzip.NewReader(resp.Body)
		if err != nil {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("read the compressed answer of Microsoft 365: %w", err)
		}
		return &gzipBody{Reader: zr, body: resp.Body}, nil
	default:
		_ = resp.Body.Close()
		return nil, fmt.Errorf("the content Microsoft 365 sent has the unknown encoding %.40q", enc)
	}
}

// gzipBody closes the answer below its gzip reader.
type gzipBody struct {
	*gzip.Reader
	body io.Closer
}

func (g *gzipBody) Close() error {
	_ = g.Reader.Close()
	return g.body.Close()
}

// identityKey marks the requests of a context that ask for an uncompressed
// answer.
type identityKey struct{}

// preferKey carries a Prefer header for the requests of a context.
type preferKey struct{}

// withPrefer asks Graph for times in UTC and bodies as text (events).
func withPrefer(ctx context.Context) context.Context {
	return context.WithValue(ctx, preferKey{}, `outlook.timezone="UTC", outlook.body-content-type="text"`)
}

// getJSON decodes one answer. An answer that stops making progress is asked
// for once more: a list that spins or hangs would stop the backup as an
// item does (#190).
func (c *Client) getJSON(ctx context.Context, path string, v any) error {
	b, err := c.getBody(ctx, path)
	if (errors.Is(err, errNoProgress) || errors.Is(err, errCutOff)) && ctx.Err() == nil {
		b, err = c.getBody(ctx, path)
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// maxJSON bounds one answer (a page has at most 999 entries).
const maxJSON = 256 << 20

func (c *Client) getBody(ctx context.Context, path string) ([]byte, error) {
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	resp, err := c.do(dctx, path)
	if err != nil {
		return nil, err
	}
	g := guardDownload(dctx, cancel, resp.Body)
	defer g.Close()
	b, err := io.ReadAll(io.LimitReader(g, maxJSON+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxJSON {
		return nil, errors.New("an answer of Microsoft Graph is larger than 256 MiB; stopped")
	}
	return b, nil
}

// maxPages bounds the pages of one list (S8): a tenant's answers, or one
// that sends the same next page again, cannot keep a backup reading for
// ever. At the smallest page size used (100) that is 10 million items.
var maxPages = 100000 // a variable for tests

// checkNextLink accepts an @odata.nextLink only on the host of Graph and
// with its scheme (https outside tests) (S8): the backup sends its access
// token with the request, so a link to another host would hand it out.
func checkNextLink(next string) error {
	u, err := url.Parse(next)
	g, gerr := url.Parse(GraphURL)
	if err != nil || gerr != nil || u.Scheme != g.Scheme || !strings.EqualFold(u.Host, g.Host) || u.User != nil {
		return fmt.Errorf("the next page Microsoft Graph sent is on another address (%.100q); not followed", next)
	}
	return nil
}

// list follows @odata.nextLink and calls fn for each page's items.
func list[T any](ctx context.Context, c *Client, path string, fn func([]T) error) error {
	for pages := 0; path != ""; pages++ {
		if pages == maxPages {
			return fmt.Errorf("more than %d pages from Microsoft Graph for one list; stopped", maxPages)
		}
		var page struct {
			Value []T    `json:"value"`
			Next  string `json:"@odata.nextLink"`
		}
		if err := c.getJSON(ctx, path, &page); err != nil {
			return err
		}
		if err := fn(page.Value); err != nil {
			return err
		}
		if page.Next != "" {
			if err := checkNextLink(page.Next); err != nil {
				return err
			}
		}
		path = page.Next
	}
	return nil
}

// listAll collects all pages.
func listAll[T any](ctx context.Context, c *Client, path string) ([]T, error) {
	var out []T
	err := list(ctx, c, path, func(v []T) error { out = append(out, v...); return nil })
	return out, err
}

// User is an account of the tenant.
type User struct {
	ID                string `json:"id"`
	UserPrincipalName string `json:"userPrincipalName"`
	DisplayName       string `json:"displayName"`
	Mail              string `json:"mail"`
	// Licenses of the account (only licensed accounts have a mailbox or a
	// OneDrive).
	Licenses []struct {
		SkuID string `json:"skuId"`
	} `json:"assignedLicenses"`
}

// Users lists the accounts of the tenant.
func (c *Client) Users(ctx context.Context) ([]User, error) {
	return listAll[User](ctx, c, "/users?$select=id,userPrincipalName,displayName,mail,assignedLicenses&$top=999")
}

// User looks up one account by user principal name, address or ID.
func (c *Client) User(ctx context.Context, name string) (User, error) {
	var u User
	err := c.getJSON(ctx, "/users/"+url.PathEscape(name)+"?$select=id,userPrincipalName,displayName,mail", &u)
	return u, err
}

// Holder returns the ID of the account that has the address now, as its user
// principal name or as one of the addresses of its mailbox; "" when none has.
func (c *Client) Holder(ctx context.Context, address string) (string, error) {
	u, err := c.User(ctx, address)
	if err == nil || !IsNotFound(err) {
		return u.ID, err
	}
	q := "proxyAddresses/any(a:a eq 'smtp:" + strings.ReplaceAll(address, "'", "''") + "')"
	us, err := listAll[User](ctx, c, "/users?$select=id&$filter="+url.QueryEscape(q))
	if err != nil || len(us) == 0 {
		return "", err
	}
	return us[0].ID, nil
}

// MailFolder is a folder of a mailbox.
type MailFolder struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	ChildCount  int    `json:"childFolderCount"`
	TotalCount  int    `json:"totalItemCount"`
}

// Message is the listed part of a message.
type Message struct {
	ID           string    `json:"id"`
	Subject      string    `json:"subject"`
	Received     time.Time `json:"receivedDateTime"`
	Created      time.Time `json:"createdDateTime"`
	LastModified time.Time `json:"lastModifiedDateTime"`
}

func (c *Client) mailFolders(ctx context.Context, user, parent string) ([]MailFolder, error) {
	p := "/users/" + url.PathEscape(user) + "/mailFolders"
	if parent != "" {
		p += "/" + url.PathEscape(parent) + "/childFolders"
	}
	return listAll[MailFolder](ctx, c, p+"?$top=250&$select=id,displayName,childFolderCount,totalItemCount")
}

func (c *Client) messages(ctx context.Context, user, folder string, fn func([]Message) error) error {
	return list(ctx, c, "/users/"+url.PathEscape(user)+"/mailFolders/"+url.PathEscape(folder)+
		"/messages?$top=500&$select=id,subject,receivedDateTime,createdDateTime,lastModifiedDateTime", fn)
}

// MIME returns a message in MIME format (.eml).
func (c *Client) MIME(ctx context.Context, user, id string) (io.ReadCloser, error) {
	return c.download(ctx, "/users/"+url.PathEscape(user)+"/messages/"+url.PathEscape(id)+"/$value")
}

// DriveItem is a file or folder of a OneDrive.
type DriveItem struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Size         int64     `json:"size"`
	LastModified time.Time `json:"lastModifiedDateTime"`
	Folder       *struct {
		ChildCount int `json:"childCount"`
	} `json:"folder"`
	Package *struct {
		Type string `json:"type"`
	} `json:"package"`
	File *struct{} `json:"file"`
}

// Drive returns the ID of a user's OneDrive.
func (c *Client) Drive(ctx context.Context, user string) (string, error) {
	var d struct {
		ID string `json:"id"`
	}
	err := c.getJSON(ctx, "/users/"+url.PathEscape(user)+"/drive?$select=id", &d)
	return d.ID, err
}

func (c *Client) children(ctx context.Context, drive, item string) ([]DriveItem, error) {
	return listAll[DriveItem](ctx, c, "/drives/"+url.PathEscape(drive)+"/items/"+url.PathEscape(item)+
		"/children?$top=999&$select=id,name,size,lastModifiedDateTime,folder,package,file")
}

// Content returns the content of a drive file.
func (c *Client) Content(ctx context.Context, drive, item string) (io.ReadCloser, error) {
	return c.download(ctx, "/drives/"+url.PathEscape(drive)+"/items/"+url.PathEscape(item)+"/content")
}
