package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/crewjam/saml"
	"golang.org/x/oauth2"
)

// Single sign-on with an identity provider: OpenID Connect (Microsoft
// Entra ID, Google, Okta, Keycloak…) or SAML 2.0 (ADFS, Entra ID, Okta…).
// Users are created at their first sign-in with the source "sso"; their
// role follows their groups at every sign-in, like LDAP users. Local
// accounts keep working, so an administrator can always sign in.

const settingSSO = "sso"

// SSOSettings configure single sign-on.
type SSOSettings struct {
	// Protocol is "" (off), "oidc" or "saml".
	Protocol string `json:"protocol"`
	// Label is the text of the sign-in button.
	Label string `json:"label,omitempty"`
	// OpenID Connect.
	Issuer       string `json:"issuer,omitempty"`
	ClientID     string `json:"client_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
	// Scopes are requested in addition to openid, profile, email (and
	// groups when the provider offers it), separated by spaces.
	Scopes string `json:"scopes,omitempty"`
	// SAML: the identity provider's metadata, by URL or pasted.
	MetadataURL string `json:"metadata_url,omitempty"`
	MetadataXML string `json:"metadata_xml,omitempty"`
	// CACert (PEM) is trusted for the identity provider's HTTPS, for one
	// with an internal CA or a self-signed certificate.
	CACert string `json:"ca_cert,omitempty"`
	// The console's SAML key and certificate (created once).
	SPKey  string `json:"sp_key,omitempty"`
	SPCert string `json:"sp_cert,omitempty"`
	// SPBaseURL is the console's address as the identity provider knows it
	// (https://host[:port]); the SAML entity ID and reply address are made
	// from it, not from the Host header of each request (S28). Set when
	// SAML is saved; set-ups from before take it from the first answer the
	// identity provider sends that the console accepts.
	SPBaseURL string `json:"sp_base_url,omitempty"`
	// Claims or attributes: the user name and the groups.
	UsernameClaim string `json:"username_claim,omitempty"`
	GroupsClaim   string `json:"groups_claim,omitempty"`
	// Group names (or IDs) per role, highest role wins; DefaultRole for
	// users in none of them ("" = they cannot sign in).
	AdminGroup    string `json:"admin_group,omitempty"`
	OperatorGroup string `json:"operator_group,omitempty"`
	RestoreGroup  string `json:"restore_group,omitempty"`
	ViewerGroup   string `json:"viewer_group,omitempty"`
	DefaultRole   string `json:"default_role,omitempty"`
}

func (c SSOSettings) label() string {
	if c.Label != "" {
		return c.Label
	}
	return "Single sign-on"
}

func (c *SSOSettings) Validate() error {
	if c.CACert != "" && !x509.NewCertPool().AppendCertsFromPEM([]byte(c.CACert)) {
		return errors.New("the CA certificate must be in PEM format (-----BEGIN CERTIFICATE-----)")
	}
	switch c.Protocol {
	case "":
		return nil
	case "oidc":
		u, err := url.Parse(c.Issuer)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return errors.New("the issuer must be an https:// address, e.g. https://login.microsoftonline.com/<tenant>/v2.0")
		}
		if c.ClientID == "" || c.ClientSecret == "" {
			return errors.New("enter the client ID and the client secret of the application registered at the identity provider")
		}
	case "saml":
		if c.MetadataURL == "" && c.MetadataXML == "" {
			return errors.New("enter the identity provider's metadata URL or paste its metadata XML")
		}
		if c.MetadataURL != "" {
			if u, err := url.Parse(c.MetadataURL); err != nil || u.Scheme != "https" || u.Host == "" {
				return errors.New("the metadata URL must be an https:// address")
			}
		}
	default:
		return errors.New("unknown single sign-on protocol")
	}
	switch c.DefaultRole {
	case "", "admin", "operator", "restore", "viewer":
	default:
		return errors.New("unknown default role")
	}
	if c.AdminGroup == "" && c.OperatorGroup == "" && c.RestoreGroup == "" && c.ViewerGroup == "" && c.DefaultRole == "" {
		return errors.New("map at least one group to a role, or choose a role for all users of the identity provider")
	}
	return nil
}

// role maps the user's groups to a role.
func (c SSOSettings) usesGroups() bool {
	return strings.TrimSpace(c.AdminGroup+c.OperatorGroup+c.RestoreGroup+c.ViewerGroup) != ""
}

func (c SSOSettings) role(groups []string) (string, error) {
	in := func(g string) bool {
		if g == "" {
			return false
		}
		for _, x := range groups {
			if strings.EqualFold(strings.TrimSpace(x), strings.TrimSpace(g)) {
				return true
			}
		}
		return false
	}
	switch {
	case in(c.AdminGroup):
		return "admin", nil
	case in(c.OperatorGroup):
		return "operator", nil
	case in(c.RestoreGroup):
		return "restore", nil
	case in(c.ViewerGroup):
		return "viewer", nil
	case c.DefaultRole != "":
		return c.DefaultRole, nil
	}
	return "", errNoRole
}

func (s *Server) ssoSettings(ctx context.Context) SSOSettings {
	var c SSOSettings
	if s.store == nil {
		return c
	}
	_ = s.store.GetSetting(ctx, settingSSO, &c)
	return c
}

// baseURL is the console's address as the browser uses it (for redirect
// and SAML addresses, which the identity provider must know).
func (s *Server) baseURL(r *http.Request) string {
	scheme := "http"
	if s.guard.Secure(r) {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// samlBase is the console's address for SAML: the stored one, else (a
// set-up from before it was stored) the one of the request.
func (s *Server) samlBase(c SSOSettings, r *http.Request) string {
	if c.SPBaseURL != "" {
		return c.SPBaseURL
	}
	return s.baseURL(r)
}

// cleanSPBaseURL checks a console address for SAML and returns it without
// a trailing slash: http(s), a host, nothing else.
func cleanSPBaseURL(v string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(v))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("the console address for single sign-on must be like https://backup.example.com or https://backup.example.com:8443, without a path")
	}
	return u.Scheme + "://" + u.Host, nil
}

// sameHost tells whether two console addresses name the same host and
// port (the scheme aside: behind a proxy the request may look like http).
func sameHost(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && strings.EqualFold(ua.Host, ub.Host)
}

// knownConsoleAddress tells whether base names the host (and port) of an
// address the console knows as its own: the web address with the trusted
// certificate, --public-url, or the address signed-in users opened it
// with (remembered for links).
func (s *Server) knownConsoleAddress(ctx context.Context, base string) bool {
	var known []string
	if s.web != nil {
		known = append(known, s.web.WebAddress())
	}
	known = append(known, s.PublicURL, s.ConsoleURL())
	var seen string
	if s.store != nil && s.store.GetSetting(ctx, settingConsoleURL, &seen) == nil {
		known = append(known, seen)
	}
	for _, k := range known {
		if k != "" && sameHost(k, base) {
			return true
		}
	}
	return false
}

// learnSAMLBase stores the address of an accepted SAML answer for a set-up
// from before the address was stored (S28): the identity provider knows
// the console by it, so nothing that works now breaks.
func (s *Server) learnSAMLBase(ctx context.Context, base string) {
	c := s.ssoSettings(ctx)
	if c.Protocol != "saml" || c.SPBaseURL != "" {
		return
	}
	clean, err := cleanSPBaseURL(base)
	if err != nil {
		return
	}
	// The address comes from the request's Host header: it is stored only
	// when it is an address the console already knows as its own, so a
	// sign-in through a forged Host cannot pin the entity ID and reply
	// address to another name (0.75 review S6). Otherwise the
	// administrator saves the address under Settings → Single sign-on.
	if !s.knownConsoleAddress(ctx, clean) {
		s.log.Warn("SAML: the console address of this sign-in is not stored, it is not the console's known address; save it under Settings → Single sign-on", "address", clean)
		return
	}
	c.SPBaseURL = clean
	if err := s.store.SetSetting(ctx, settingSSO, c); err != nil {
		s.log.Error("store the console address for SAML", "err", err)
		return
	}
	_, _ = s.store.AppendAudit(ctx, "", "settings.sso", "console address for SAML taken from the first accepted sign-in: "+clean, "")
}

// ---- state cookie

const ssoCookie = "bz_sso"

// ssoState signs what the callback must find again (state, nonce, PKCE
// verifier or SAML request ID) for 10 minutes.
func ssoState(values ...string) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(strings.Join(append(values, strconv.FormatInt(time.Now().Add(10*time.Minute).Unix(), 10)), "\n")))
	m := hmac.New(sha256.New, flashKey)
	m.Write([]byte("sso:" + payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func parseSSOState(tok string) ([]string, bool) {
	payload, sig, ok := strings.Cut(tok, ".")
	if !ok {
		return nil, false
	}
	m := hmac.New(sha256.New, flashKey)
	m.Write([]byte("sso:" + payload))
	if !hmac.Equal([]byte(sig), []byte(base64.RawURLEncoding.EncodeToString(m.Sum(nil)))) {
		return nil, false
	}
	b, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, false
	}
	v := strings.Split(string(b), "\n")
	exp, err := strconv.ParseInt(v[len(v)-1], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return nil, false
	}
	return v[:len(v)-1], true
}

func (s *Server) setSSOCookie(w http.ResponseWriter, r *http.Request, v string) {
	// The SAML answer arrives as a POST from the identity provider's site:
	// browsers send the cookie then only with SameSite=None, which needs
	// HTTPS. Without HTTPS (development) Lax still works for OpenID Connect.
	ss := http.SameSiteLaxMode
	if s.guard.Secure(r) {
		ss = http.SameSiteNoneMode
	}
	http.SetCookie(w, &http.Cookie{Name: ssoCookie, Value: v, Path: "/login/sso", MaxAge: 600, HttpOnly: true, // #nosec G124 -- Secure is set when the console is reached over HTTPS (guard.Secure); HttpOnly and SameSite are set
		Secure: s.guard.Secure(r), SameSite: ss})
}

func randomString() string {
	b := make([]byte, 24)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// ---- providers (cached per configuration)

type ssoCache struct {
	mu       sync.Mutex
	key      string
	provider *oidc.Provider
	idp      *saml.EntityDescriptor
	idpAt    time.Time // when idp was read
}

var ssoProviders ssoCache

// forget makes the next use ask the identity provider again.
func (sc *ssoCache) forget() {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.key, sc.provider, sc.idp = "", nil, nil
}

// idpMaxAge is how long the metadata of a SAML identity provider is used
// before it is read again: providers change their signing certificate.
const idpMaxAge = time.Hour

func (c SSOSettings) cacheKey() string {
	return c.Protocol + "\n" + c.Issuer + "\n" + c.MetadataURL + "\n" + c.MetadataXML + "\n" + c.CACert
}

func (s *Server) oidcConfig(ctx context.Context, c SSOSettings, r *http.Request) (*oauth2.Config, *oidc.IDTokenVerifier, error) {
	oc, v, _, err := s.oidcProvider(ctx, c, r)
	return oc, v, err
}

// oidcProvider is oidcConfig that also returns the provider (for its
// userinfo endpoint).
func (s *Server) oidcProvider(ctx context.Context, c SSOSettings, r *http.Request) (*oauth2.Config, *oidc.IDTokenVerifier, *oidc.Provider, error) {
	ssoProviders.mu.Lock()
	defer ssoProviders.mu.Unlock()
	if ssoProviders.key != c.cacheKey() || ssoProviders.provider == nil {
		pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		p, err := oidc.NewProvider(oidc.ClientContext(pctx, c.httpClient()), strings.TrimRight(c.Issuer, "/"))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("identity provider %s: %w", c.Issuer, err)
		}
		ssoProviders.key, ssoProviders.provider = c.cacheKey(), p
	}
	p := ssoProviders.provider
	var disc struct {
		Scopes []string `json:"scopes_supported"`
	}
	_ = p.Claims(&disc)
	return &oauth2.Config{ClientID: c.ClientID, ClientSecret: c.ClientSecret, Endpoint: p.Endpoint(),
			RedirectURL: s.baseURL(r) + "/login/sso/callback", Scopes: oidcScopes(c, disc.Scopes)},
		p.Verifier(&oidc.Config{ClientID: c.ClientID}), p, nil
}

// oidcScopes are the scopes a sign-in requests: openid, profile and email,
// "groups" when the provider lists it in scopes_supported (Authelia,
// Keycloak, authentik and others send group claims only for it; providers
// such as Entra ID can refuse an unknown scope, so it is not requested
// blindly), and the configured additional scopes.
func oidcScopes(c SSOSettings, supported []string) []string {
	scopes := []string{oidc.ScopeOpenID, "profile", "email"}
	add := func(sc string) {
		if sc != "" && !slices.Contains(scopes, sc) {
			scopes = append(scopes, sc)
		}
	}
	if slices.Contains(supported, "groups") {
		add("groups")
	}
	for _, sc := range strings.Fields(c.Scopes) {
		add(sc)
	}
	return scopes
}

// serviceProvider is the console as a SAML service provider.
func (s *Server) serviceProvider(ctx context.Context, c SSOSettings, r *http.Request) (*saml.ServiceProvider, error) {
	ssoProviders.mu.Lock()
	idp := ssoProviders.idp
	known := ssoProviders.key == c.cacheKey() && idp != nil
	if !known || c.MetadataXML == "" && time.Since(ssoProviders.idpAt) > idpMaxAge {
		old := idp
		var err error
		if c.MetadataXML != "" {
			idp, err = parseIdPMetadata([]byte(c.MetadataXML))
		} else {
			fctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			idp, err = fetchIdPMetadata(fctx, c.httpClient(), c.MetadataURL)
			cancel()
		}
		at := time.Now()
		if err != nil && known {
			// The provider does not answer now: what is known goes on, and it is
			// asked again in five minutes.
			s.log.Warn("single sign-on: metadata of the identity provider not read again", "err", err)
			idp, err, at = old, nil, at.Add(5*time.Minute-idpMaxAge)
		}
		if err != nil {
			ssoProviders.mu.Unlock()
			return nil, fmt.Errorf("identity provider metadata: %w", err)
		}
		ssoProviders.key, ssoProviders.idp, ssoProviders.idpAt = c.cacheKey(), idp, at
	}
	ssoProviders.mu.Unlock()
	pair, err := tls.X509KeyPair([]byte(c.SPCert), []byte(c.SPKey))
	if err != nil {
		return nil, fmt.Errorf("the console's SAML key: %w", err)
	}
	cert, _ := x509.ParseCertificate(pair.Certificate[0])
	base := s.samlBase(c, r)
	meta, _ := url.Parse(base + "/login/sso/metadata")
	acs, _ := url.Parse(base + "/login/sso/acs")
	return &saml.ServiceProvider{EntityID: meta.String(), Key: pair.PrivateKey.(*rsa.PrivateKey), Certificate: cert,
		MetadataURL: *meta, AcsURL: *acs, IDPMetadata: idp, AuthnNameIDFormat: saml.UnspecifiedNameIDFormat,
		// An identity provider may name the address it saw the browser under.
		// That is often another one than the console sees (NAT, a provider on
		// the internet and a console in the LAN, a reverse proxy), so it is
		// not compared.
		ClientAddress: func(*http.Request) string { return "" }}, nil
}

// newSPKey creates the console's SAML signing key and certificate.
func newSPKey() (keyPEM, certPEM string, err error) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", "", err
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "BackupZit console SAML"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0), KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		return "", "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})),
		string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), nil
}

// ---- sign-in

func (s *Server) handleSSOStart(w http.ResponseWriter, r *http.Request) {
	c := s.ssoSettings(r.Context())
	next := safeNext(r.FormValue("next"))
	if c.Protocol != "oidc" && c.Protocol != "saml" {
		http.NotFound(w, r)
		return
	}
	// Started under another address than the one the identity provider
	// knows: continue there, so the sign-in cookie is where its answer
	// arrives.
	if c.Protocol == "saml" && c.SPBaseURL != "" && !sameHost(c.SPBaseURL, s.baseURL(r)) {
		to := c.SPBaseURL + "/login/sso"
		if next != "" {
			to += "?" + url.Values{"next": {next}}.Encode()
		}
		http.Redirect(w, r, to, http.StatusSeeOther) // #nosec G710 -- the address an administrator stored
		return
	}
	to, err := s.ssoBegin(w, r, c, next, nil)
	if err != nil {
		s.ssoFailed(w, r, err)
		return
	}
	http.Redirect(w, r, to, http.StatusSeeOther) // #nosec G710 -- the identity provider an administrator set up
}

// ssoBegin sets the cookies of a sign-in at the identity provider and returns
// the address to send the browser to. For a confirmation the provider is asked
// to make the user sign in anew.
func (s *Server) ssoBegin(w http.ResponseWriter, r *http.Request, c SSOSettings, next string, confirm *ssoConfirmation) (string, error) {
	var to string
	var state []string
	if c.Protocol == "oidc" {
		oc, _, provider, err := s.oidcProvider(r.Context(), c, r)
		if err != nil {
			return "", err
		}
		state = []string{randomString(), randomString(), oauth2.GenerateVerifier()}
		opts := []oauth2.AuthCodeOption{oidc.Nonce(state[1]), oauth2.S256ChallengeOption(state[2])}
		if confirm != nil {
			var disc struct {
				ClaimsParameter bool `json:"claims_parameter_supported"`
			}
			_ = provider.Claims(&disc)
			opts = append(opts, c.confirmOptions(disc.ClaimsParameter)...)
		}
		to = oc.AuthCodeURL(state[0], opts...)
	} else {
		sp, err := s.serviceProvider(r.Context(), c, r)
		if err != nil {
			return "", err
		}
		if confirm != nil {
			force := true
			sp.ForceAuthn = &force
		}
		req, err := sp.MakeAuthenticationRequest(sp.GetSSOBindingLocation(saml.HTTPRedirectBinding), saml.HTTPRedirectBinding, saml.HTTPPostBinding)
		if err != nil {
			return "", err
		}
		state = []string{req.ID, randomString()}
		u, err := req.Redirect(state[1], sp)
		if err != nil {
			return "", err
		}
		to = u.String()
	}
	s.setSSOCookie(w, r, ssoState(append(state, confirm.state()...)...))
	s.setNextCookie(w, r, next)
	return to, nil
}

func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	c := s.ssoSettings(r.Context())
	ck, err := r.Cookie(ssoCookie)
	if c.Protocol != "oidc" || err != nil {
		s.ssoFailed(w, r, errors.New("the sign-in took too long or was started elsewhere; try again"))
		return
	}
	st, ok := parseSSOState(ck.Value)
	var confirm *ssoConfirmation
	if ok {
		st, confirm, ok = splitSSOState(st, 3)
	}
	if ok && !firstUse("oidc:"+st[0]) {
		s.ssoFailed(w, r, errors.New("this sign-in was already used; start again"))
		return
	}
	if !ok || r.FormValue("state") != st[0] {
		s.ssoFailed(w, r, errors.New("the sign-in took too long or was started elsewhere; try again"))
		return
	}
	if e := r.FormValue("error"); e != "" {
		s.ssoFailed(w, r, fmt.Errorf("the identity provider refused the sign-in: %s %s", e, r.FormValue("error_description")))
		return
	}
	oc, verifier, provider, err := s.oidcProvider(r.Context(), c, r)
	if err != nil {
		s.ssoFailed(w, r, err)
		return
	}
	tok, err := oc.Exchange(context.WithValue(r.Context(), oauth2.HTTPClient, c.httpClient()), r.FormValue("code"), oauth2.VerifierOption(st[2]))
	if err != nil {
		s.ssoFailed(w, r, fmt.Errorf("token exchange: %w", err))
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	idt, err := verifier.Verify(r.Context(), raw)
	if err != nil {
		s.ssoFailed(w, r, fmt.Errorf("ID token: %w", err))
		return
	}
	if idt.Nonce != st[1] {
		s.ssoFailed(w, r, errors.New("ID token: wrong nonce"))
		return
	}
	var claims map[string]any
	if err := idt.Claims(&claims); err != nil {
		s.ssoFailed(w, r, err)
		return
	}
	name := firstString(claims, c.UsernameClaim, "preferred_username", "upn", "email", "sub")
	groupsClaim := orDefault(c.GroupsClaim, "groups")
	groups := stringList(claims[groupsClaim])
	if _, inToken := claims[groupsClaim]; !inToken && c.usesGroups() && provider.UserInfoEndpoint() != "" {
		// Providers such as Authelia put the groups only into the userinfo
		// response by default.
		if groups, err = s.oidcUserInfoGroups(r.Context(), c, provider, tok, idt.Subject, groupsClaim); err != nil {
			s.ssoFailed(w, r, err)
			return
		}
	}
	p := ssoPerson{ID: oidcPersonID(idt.Issuer, c.ClientID, idt.Subject), Name: name, Display: firstString(claims, "name"), Email: firstString(claims, "email"), Groups: groups}
	if confirm != nil && !c.isGoogle() {
		if p.At, err = oidcAuthTime(claims); err != nil {
			s.ssoFailed(w, r, err)
			return
		}
	}
	s.ssoSignIn(w, r, c, p, confirm)
}

// userInfoRefused tells whether the provider answered, without the claims: with
// a 4xx status ("403 Forbidden: ...") that will be the same the next time, or
// with something else than claims.
func userInfoRefused(err error) bool {
	s := err.Error()
	return strings.HasPrefix(s, "oidc:") && !strings.HasPrefix(s, "oidc: get access token") ||
		strings.HasPrefix(s, "4") && !strings.HasPrefix(s, "408") && !strings.HasPrefix(s, "429")
}

// oidcUserInfoGroups reads the groups claim from the userinfo endpoint. The
// response must be about the same subject as the ID token (OpenID Connect
// Core 5.3.2). An answer without groups leaves the user
// without them (the default role, if any, then applies) and is logged. No
// answer at all is an error: a short failure must not take a role away.
func (s *Server) oidcUserInfoGroups(ctx context.Context, c SSOSettings, p *oidc.Provider, tok *oauth2.Token, sub, claim string) ([]string, error) {
	ctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, c.httpClient()), 15*time.Second)
	defer cancel()
	ui, err := p.UserInfo(ctx, oauth2.StaticTokenSource(tok))
	if err != nil {
		s.log.Warn("single sign-on: userinfo request failed", "err", err)
		if userInfoRefused(err) {
			return nil, nil
		}
		return nil, errors.New("the identity provider did not answer; try again")
	}
	if ui.Subject != sub {
		s.log.Warn("single sign-on: userinfo is about another subject; groups ignored")
		return nil, nil
	}
	var claims map[string]any
	if err := ui.Claims(&claims); err != nil {
		s.log.Warn("single sign-on: userinfo claims", "err", err)
		return nil, nil
	}
	return stringList(claims[claim]), nil
}

func (s *Server) handleSAMLACS(w http.ResponseWriter, r *http.Request) {
	c := s.ssoSettings(r.Context())
	ck, err := r.Cookie(ssoCookie)
	if c.Protocol != "saml" || err != nil {
		s.ssoFailed(w, r, errors.New("the sign-in took too long or was started elsewhere; try again"))
		return
	}
	st, ok := parseSSOState(ck.Value)
	var confirm *ssoConfirmation
	if ok {
		st, confirm, ok = splitSSOState(st, 2)
	}
	if !ok {
		s.ssoFailed(w, r, errors.New("the sign-in took too long or was started elsewhere; try again"))
		return
	}
	if !firstUse("saml:" + st[0]) {
		s.ssoFailed(w, r, errors.New("this sign-in was already used; start again"))
		return
	}
	sp, err := s.serviceProvider(r.Context(), c, r)
	if err != nil {
		s.ssoFailed(w, r, err)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.ssoFailed(w, r, err)
		return
	}
	// Only the HTTP-POST binding the console asks for (no artifact
	// resolution), checked before the library reads it (GO-2026-6909, see
	// samlcheck.go).
	raw, err := base64.StdEncoding.DecodeString(r.PostForm.Get("SAMLResponse"))
	// The library reads r.Form, which includes the query string: an artifact
	// in the URL would start artifact resolution, whose answer is never
	// checked here (L-N1).
	if err == nil && r.Form.Get("SAMLart") != "" {
		err = samlErr("SAML artifact binding is not used")
	}
	if err == nil {
		err = checkSAMLResponse(raw, sp.Key)
	}
	if err != nil {
		s.log.Warn("SAML response refused", "err", err.Error())
		s.ssoFailed(w, r, errors.New("the identity provider's answer was not accepted (see the server log)"))
		return
	}
	a, err := parseSAMLResponse(func() (*saml.Assertion, error) { return sp.ParseResponse(r, []string{st[0]}) })
	if err != nil {
		var ie *saml.InvalidResponseError
		if errors.As(err, &ie) {
			s.log.Warn("SAML response refused", "why", ie.PrivateErr)
		}
		s.ssoFailed(w, r, errors.New("the identity provider's answer was not accepted (see the server log)"))
		return
	}
	// The identity provider sent a valid answer for this address: a set-up
	// from before keeps it from now on (S28).
	if c.SPBaseURL == "" {
		s.learnSAMLBase(r.Context(), sp.AcsURL.Scheme+"://"+sp.AcsURL.Host)
	}
	attrs := map[string][]string{}
	for _, as := range a.AttributeStatements {
		for _, at := range as.Attributes {
			for _, v := range at.Values {
				attrs[at.Name] = append(attrs[at.Name], v.Value)
				if at.FriendlyName != "" {
					attrs[at.FriendlyName] = append(attrs[at.FriendlyName], v.Value)
				}
			}
		}
	}
	first := func(keys ...string) string {
		for _, k := range keys {
			if k != "" && len(attrs[k]) > 0 && attrs[k][0] != "" {
				return attrs[k][0]
			}
		}
		return ""
	}
	name := first(c.UsernameClaim, "username", "uid", "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/upn", "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/name")
	if name == "" && a.Subject != nil && a.Subject.NameID != nil {
		name = a.Subject.NameID.Value
	}
	groups := attrs[orDefault(c.GroupsClaim, "groups")]
	if len(groups) == 0 {
		groups = attrs["http://schemas.microsoft.com/ws/2008/06/identity/claims/groups"]
	}
	var nameID *saml.NameID
	if a.Subject != nil {
		nameID = a.Subject.NameID
	}
	id, byName := samlPersonID(samlAccounts(sp), nameID, strings.TrimSpace(name))
	s.ssoSignIn(w, r, c, ssoPerson{ID: id, OldID: byName, Name: name, Display: first("displayName", "http://schemas.microsoft.com/identity/claims/displayname"),
		Email: first("email", "mail", "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress"), Groups: groups, At: samlAuthTime(a)}, confirm)
}

// handleSAMLMetadata serves the console's SAML metadata for the identity
// provider.
func (s *Server) handleSAMLMetadata(w http.ResponseWriter, r *http.Request) {
	c := s.ssoSettings(r.Context())
	if c.Protocol != "saml" || c.SPCert == "" {
		http.NotFound(w, r)
		return
	}
	pair, err := tls.X509KeyPair([]byte(c.SPCert), []byte(c.SPKey))
	if err != nil {
		s.serverError(w, err)
		return
	}
	cert, _ := x509.ParseCertificate(pair.Certificate[0])
	base := s.samlBase(c, r)
	meta, _ := url.Parse(base + "/login/sso/metadata")
	acs, _ := url.Parse(base + "/login/sso/acs")
	sp := saml.ServiceProvider{EntityID: meta.String(), Key: pair.PrivateKey.(*rsa.PrivateKey), Certificate: cert, MetadataURL: *meta, AcsURL: *acs}
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	if err := xmlEncode(&b, sp.Metadata()); err != nil {
		s.serverError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/samlmetadata+xml")
	_, _ = w.Write(b.Bytes())
}

// ssoPerson is who the identity provider says signed in.
type ssoPerson struct {
	ID      string // identifier for users.directory_id
	OldID   string // the one the account may still have; "" = none
	Name    string
	Display string
	Email   string
	Groups  []string
	At      time.Time // when they signed in there; zero = not told
}

// ssoSignIn creates or updates the user and starts the session, or confirms
// the running one.
func (s *Server) ssoSignIn(w http.ResponseWriter, r *http.Request, c SSOSettings, p ssoPerson, confirm *ssoConfirmation) {
	name := strings.TrimSpace(p.Name)
	if name == "" || len(name) > 200 {
		s.ssoFailed(w, r, errors.New("the identity provider sent no user name"))
		return
	}
	var confirmUser int64
	if confirm != nil {
		var err error
		if confirmUser, err = s.checkConfirmation(r, c, confirm, p); err != nil {
			s.ssoFailed(w, r, err)
			return
		}
	}
	role, err := c.role(p.Groups)
	if err != nil {
		s.auditAs(r, clip(name, 64), "login.failed", "single sign-on: no role for groups "+strings.Join(p.Groups, ", "))
		s.ssoFailed(w, r, err)
		return
	}
	// Asked here and again below: a provider that was exchanged meanwhile
	// neither changes the account nor gets a session.
	if s.ssoSettings(r.Context()).provider() != c.provider() {
		s.auditAs(r, clip(name, 64), "login.failed", "single sign-on: the identity provider was changed during the sign-in")
		s.ssoFailed(w, r, errSSOProviderChanged)
		return
	}
	u, closed, err := s.store.directoryUser(r.Context(), "sso", directoryPerson{ID: p.ID, Typed: name, Display: p.Display, Email: p.Email, Role: role}, nil)
	if errors.Is(err, errDirectoryIsLocal) {
		s.auditAs(r, clip(name, 64), "login.failed", "single sign-on for the name of another kind of account")
		s.ssoFailed(w, r, fmt.Errorf("the user %s exists as a local or directory account and cannot sign in with single sign-on", name))
		return
	}
	if err != nil {
		s.auditAs(r, clip(name, 64), "login.failed", "single sign-on: "+err.Error())
		s.ssoFailed(w, r, err)
		return
	}
	s.noteClosedAccounts(r.Context(), u, closed)
	// The provider may have been exchanged or turned off while it answered:
	// its word makes no session any more, and wakes no API tokens.
	if s.ssoSettings(r.Context()).provider() != c.provider() {
		s.auditAs(r, u.Username, "login.failed", "single sign-on: the identity provider was changed during the sign-in")
		s.ssoFailed(w, r, errSSOProviderChanged)
		return
	}
	if u.Disabled {
		s.ssoFailed(w, r, errors.New("this account is disabled"))
		return
	}
	http.SetCookie(w, &http.Cookie{Name: ssoCookie, Value: "", Path: "/login/sso", MaxAge: -1, HttpOnly: true, Secure: s.guard.Secure(r), SameSite: http.SameSiteLaxMode}) // #nosec G124 -- Secure is set when the console is reached over HTTPS (guard.Secure); HttpOnly and SameSite are set
	if confirm != nil {
		s.finishConfirmation(w, r, confirm, u, confirmUser)
		return
	}
	s.startSessionPage(w, r, u, "single sign-on", s.takeNextCookie(w, r))
}

// errSSOProviderChanged ends a sign-in that began with other settings.
var errSSOProviderChanged = errors.New("the identity provider was changed during the sign-in; start again")

func (s *Server) ssoFailed(w http.ResponseWriter, r *http.Request, err error) {
	s.log.Warn("single sign-on failed", "err", err, "remote", s.guard.ClientIP(r))
	if ssoConfirmationOf(r) != nil {
		s.ssoConfirmFailed(w, r, s.takeNextCookie(w, r), err)
		return
	}
	w.WriteHeader(http.StatusUnauthorized)
	s.render(w, r, "login", pageData{Title: "Sign in", Error: "Single sign-on failed: " + err.Error()})
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && k != "" && v != "" {
			return v
		}
	}
	return ""
}

// stringList reads a claim that is a list of strings or one string.
func stringList(v any) []string {
	switch x := v.(type) {
	case string:
		return []string{x}
	case []any:
		var out []string
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func xmlEncode(b *bytes.Buffer, v any) error {
	enc := xml.NewEncoder(b)
	enc.Indent("", "  ")
	return enc.Encode(v)
}

// parseIdPMetadata reads an EntityDescriptor (or the first one of an
// EntitiesDescriptor).
func parseIdPMetadata(b []byte) (*saml.EntityDescriptor, error) {
	var ed saml.EntityDescriptor
	if err := xml.Unmarshal(b, &ed); err == nil && len(ed.IDPSSODescriptors) > 0 { // #nosec G709 -- XML into a fixed struct, of metadata an administrator entered
		return &ed, nil
	}
	var eds saml.EntitiesDescriptor
	if err := xml.Unmarshal(b, &eds); err != nil { // #nosec G709 -- as above
		return nil, err
	}
	for i := range eds.EntityDescriptors {
		if len(eds.EntityDescriptors[i].IDPSSODescriptors) > 0 {
			return &eds.EntityDescriptors[i], nil
		}
	}
	return nil, errors.New("no identity provider in the metadata")
}

func fetchIdPMetadata(ctx context.Context, client *http.Client, u string) (*saml.EntityDescriptor, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", u, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	return parseIdPMetadata(b)
}

// ---- settings page

type ssoPage struct {
	SSOSettings
	HasSecret bool
	Callback  string // OpenID Connect redirect URI to register
	Metadata  string // SAML metadata URL of the console
	ACS       string
	// Here is the address of this page, offered for SPBaseURL.
	Here string
	// NoTime: the provider does not say when somebody signed in.
	NoTime bool
}

func (s *Server) ssoPage(r *http.Request) ssoPage {
	c := s.ssoSettings(r.Context())
	p := ssoPage{SSOSettings: c, HasSecret: c.ClientSecret != ""}
	p.ClientSecret, p.SPKey = "", ""
	p.Here = s.baseURL(r)
	p.NoTime = s.ssoNamesNoTime(r.Context(), c)
	p.Callback = p.Here + "/login/sso/callback"
	saml := s.samlBase(c, r)
	p.Metadata, p.ACS = saml+"/login/sso/metadata", saml+"/login/sso/acs"
	return p
}

func (s *Server) handleSettingsSSO(w http.ResponseWriter, r *http.Request, user string) {
	const back = "/settings/sso"
	// Like LDAP: the identity provider decides who signs in as what (M-N1).
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	old := s.ssoSettings(r.Context())
	t := func(k string) string { return strings.TrimSpace(r.FormValue(k)) }
	c := SSOSettings{Protocol: t("protocol"), Label: t("label"), Issuer: t("issuer"), ClientID: t("client_id"), ClientSecret: r.FormValue("client_secret"), Scopes: t("scopes"),
		MetadataURL: t("metadata_url"), MetadataXML: t("metadata_xml"), CACert: t("ca_cert"), UsernameClaim: t("username_claim"), GroupsClaim: t("groups_claim"),
		AdminGroup: t("admin_group"), OperatorGroup: t("operator_group"), RestoreGroup: t("restore_group"), ViewerGroup: t("viewer_group"),
		DefaultRole: t("default_role"), SPKey: old.SPKey, SPCert: old.SPCert}
	// The stored secret only for the same provider and client (M-N5).
	if c.ClientSecret == "" && c.Issuer == old.Issuer && c.ClientID == old.ClientID && c.MetadataURL == old.MetadataURL {
		c.ClientSecret = old.ClientSecret // unchanged
	}
	if err := c.Validate(); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	// The console address for SAML (S28): as entered; left empty, the one
	// stored (or, for a set-up from before, the first accepted sign-in
	// sets it); a new SAML set-up the address of this page.
	c.SPBaseURL = old.SPBaseURL
	if c.Protocol == "saml" {
		if v := t("sp_base_url"); v != "" {
			clean, err := cleanSPBaseURL(v)
			if err != nil {
				redirectErr(w, r, back, err)
				return
			}
			c.SPBaseURL = clean
		} else if old.Protocol != "saml" {
			c.SPBaseURL, _ = cleanSPBaseURL(s.baseURL(r))
		}
	}
	if c.Protocol == "saml" && c.SPKey == "" {
		k, crt, err := newSPKey()
		if err != nil {
			s.serverError(w, err)
			return
		}
		c.SPKey, c.SPCert = k, crt
	}
	// Check the identity provider now, so a typo shows here and not at
	// the next sign-in.
	ssoProviders.forget()
	accounts := ""
	switch c.Protocol {
	case "oidc":
		if _, _, err := s.oidcConfig(r.Context(), c, r); err != nil {
			redirectErr(w, r, back, err)
			return
		}
	case "saml":
		sp, err := s.serviceProvider(r.Context(), c, r)
		if err != nil {
			redirectErr(w, r, back, err)
			return
		}
		accounts = samlAccounts(sp)
	}
	if s.store.fourEyes(r.Context()) {
		// Identity provider groups decide roles, as with LDAP.
		p, err := s.store.sealPayload(ssoRequest{SSOSettings: c, Before: settingsPrint(old), Accounts: accounts})
		if err != nil {
			s.serverError(w, err)
			return
		}
		if s.needsApproval(w, r, back, "settings.sso", 0, strings.ToUpper(c.Protocol)+" "+c.Issuer+c.MetadataURL, p) {
			return
		}
	}
	since, err := s.store.ssoProviderSince(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	if err := s.store.saveSSO(r.Context(), c, accounts); err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r, "settings.sso", "protocol %q, issuer %q, metadata %q, default role %q; %s", c.Protocol, c.Issuer, c.MetadataURL, c.DefaultRole, changesText(ssoChanges(old, c)))
	redirectMsg(w, r, back, s.ssoSavedMsg(r, "Single sign-on settings saved.", since))
}

// usedSSOStates remembers sign-in states (OpenID Connect state, SAML
// request ID) already used, so a captured answer cannot be sent again.
var usedSSOStates = struct {
	sync.Mutex
	m map[string]time.Time
}{m: map[string]time.Time{}}

// firstUse marks state as used; it is false when it was used before.
func firstUse(state string) bool {
	usedSSOStates.Lock()
	defer usedSSOStates.Unlock()
	now := time.Now()
	for k, t := range usedSSOStates.m {
		if now.Sub(t) > 15*time.Minute {
			delete(usedSSOStates.m, k)
		}
	}
	if _, ok := usedSSOStates.m[state]; ok {
		return false
	}
	usedSSOStates.m[state] = now
	return true
}

// httpClient reaches the identity provider; with CACert it also trusts
// that certificate (an internal CA or a self-signed identity provider).
func (c SSOSettings) httpClient() *http.Client {
	if c.CACert == "" {
		return &http.Client{Timeout: 30 * time.Second}
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	pool.AppendCertsFromPEM([]byte(c.CACert))
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		Proxy:           http.ProxyFromEnvironment,
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}}
}
