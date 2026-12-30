// Package vmware backs up and restores virtual machines of VMware ESXi
// hosts, standalone or through vCenter Server, without agents in the guests. Any BackupZit agent can act as the
// proxy: it talks to the host's vSphere API (inventory, changed block
// tracking, snapshots on licensed hosts), reads virtual disks over HTTPS
// from the datastore and uses SSH for the operations the free ESXi license
// does not allow through the API (snapshots, creating VMs, writing disks).
package vmware

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/license"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/session/keepalive"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/soap"
	"golang.org/x/crypto/ssh"

	"github.com/max-zit/backupzit/internal/tlsutil"
)

// Conn describes how to reach an ESXi host.
type Conn struct {
	// Host is the address of the ESXi host (name or IP, optional :port).
	Host     string `json:"host"`
	User     string `json:"user"`
	Password string `json:"password,omitempty"`
	// Thumbprint pins the host's HTTPS certificate ("SHA256:…"). When
	// empty, the certificate presented is accepted and reported in
	// Client.Thumbprint so the caller can pin it.
	Thumbprint string `json:"thumbprint,omitempty"`
	// SSHHostKey pins the SSH host key ("SHA256:…"), like Thumbprint. SSH is
	// refused without one: the error names the key to confirm.
	SSHHostKey string `json:"ssh_host_key,omitempty"`
	// SSHPort defaults to 22.
	SSHPort int `json:"ssh_port,omitempty"`
	// Datacenter selects the datacenter of a vCenter with several (default:
	// the only one).
	Datacenter string `json:"datacenter,omitempty"`
	// Method chooses how the host is changed: "" (automatic: the API on
	// licensed hosts, SSH on the free license), "ssh" or "api".
	Method string `json:"method,omitempty"`
	// HotAdd reads the disks of running VMs through the agent's own VM
	// (see hotadd.go) instead of copying them on the datastore.
	HotAdd bool `json:"hot_add,omitempty"`
}

// Client is a connection to one ESXi host.
type Client struct {
	conn Conn
	vim  *vim25.Client
	dc   *object.Datacenter
	find *find.Finder

	// Thumbprint and SSHHostKey are the fingerprints the host presented.
	Thumbprint string
	SSHHostKey string
	// Version is the ESXi version, e.g. "8.0.3".
	Version string
	// APIWrites is false on hosts with the free license, whose API is
	// read-only; snapshots and VM changes then go through SSH.
	APIWrites bool
	// useAPI: changes go through the API, otherwise through SSH.
	useAPI bool
	// VCenter is true when connected to vCenter Server instead of a host.
	VCenter bool

	sshMu sync.Mutex
	ssh   *ssh.Client

	// loginMu serialises signing in again after the session was lost;
	// Relogins counts how often that happened.
	loginMu  sync.Mutex
	Relogins int
}

// Fingerprint formats the SHA-256 fingerprint of a DER certificate.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// VMIDFor derives the BackupZit number of a VM from its instance UUID.
func VMIDFor(uuid string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte("vmware:" + strings.ToLower(uuid)))
	return 1_000_000_000 + int(h.Sum32()%1_000_000_000)
}

func hostPort(h string, port int) string {
	if _, _, err := net.SplitHostPort(h); err == nil {
		return h
	}
	return net.JoinHostPort(strings.Trim(h, "[]"), fmt.Sprint(port))
}

// Connect signs in to the host's API.
func Connect(ctx context.Context, conn Conn) (*Client, error) {
	if conn.Host == "" || conn.User == "" {
		return nil, errors.New("ESXi host and user are required")
	}
	u, err := url.Parse("https://" + hostPort(conn.Host, 443) + "/sdk")
	if err != nil {
		return nil, err
	}
	c := &Client{conn: conn}
	sc := soap.NewClient(u, true)
	tr := sc.DefaultTransport()
	// VerifyConnection also runs for resumed TLS sessions, unlike
	// VerifyPeerCertificate.
	tr.TLSClientConfig.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("no certificate")
		}
		fp := Fingerprint(cs.PeerCertificates[0].Raw)
		c.Thumbprint = fp
		if conn.Thumbprint != "" && fp != conn.Thumbprint {
			return fmt.Errorf("the host's certificate changed (%s, expected %s); if the host was reinstalled, got a new certificate or was added to vCenter, accept the new certificate on the Agents page", fp, conn.Thumbprint)
		}
		return nil
	}
	tr.TLSClientConfig.MinVersion = tls.VersionTLS12
	// Imports through vCenter upload to the ESXi host itself (#192). Such a
	// host is accepted only with the certificate vCenter named for that
	// very address in the import lease (over the pinned connection); every
	// other address is refused, and the connection's own address keeps
	// its pinned certificate.
	main := hostPort(conn.Host, 443)
	tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		cfg := tr.TLSClientConfig.Clone()
		if !strings.EqualFold(addr, main) {
			want := sc.Thumbprint(addr)
			if want == "" {
				return nil, fmt.Errorf("%s is not the connection's host and vCenter named no certificate for it", addr)
			}
			cfg.VerifyConnection = func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return errors.New("no certificate")
				}
				if cert := cs.PeerCertificates[0]; want == soap.ThumbprintSHA1(cert) || want == soap.ThumbprintSHA256(cert) {
					return nil
				}
				return fmt.Errorf("the certificate of %s is not the one vCenter named for it", addr)
			}
		}
		return (&tls.Dialer{Config: cfg}).DialContext(ctx, network, addr)
	}
	vc, err := vim25.NewClient(ctx, sc)
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", conn.Host, err)
	}
	// While the proxy reads disks (hot-add, a long first full backup) no
	// vSphere call is made: without a keep-alive the session expires after
	// the idle timeout (about 30 minutes), and detaching the disks and
	// removing the snapshot afterwards fail with NotAuthenticated.
	vc.RoundTripper = keepalive.NewHandlerSOAP(vc.RoundTripper, 5*time.Minute, nil)
	if err := session.NewManager(vc).Login(ctx, url.UserPassword(conn.User, conn.Password)); err != nil {
		return nil, fmt.Errorf("sign in to %s: %w", conn.Host, err)
	}
	c.vim = vc
	c.Version = vc.ServiceContent.About.Version
	switch vc.ServiceContent.About.ApiType {
	case "HostAgent":
	case "VirtualCenter":
		c.VCenter = true
	default:
		c.Logout()
		return nil, fmt.Errorf("%s is neither an ESXi host nor vCenter Server (%s)", conn.Host, vc.ServiceContent.About.ApiType)
	}
	c.find = find.NewFinder(vc, true)
	if c.dc, err = c.datacenter(ctx); err != nil {
		c.Logout()
		return nil, err
	}
	c.find.SetDatacenter(c.dc)
	// vCenter changes everything through the API; its license covers that.
	c.APIWrites = c.VCenter || apiWritable(ctx, vc)
	if err := c.chooseMethod(); err != nil {
		c.Logout()
		return nil, err
	}
	return c, nil
}

// datacenter picks the datacenter: the host's own, or the one of a vCenter
// (named in Conn.Datacenter when there are several).
func (c *Client) datacenter(ctx context.Context) (*object.Datacenter, error) {
	if !c.VCenter || c.conn.Datacenter != "" {
		if c.conn.Datacenter != "" {
			return c.find.Datacenter(ctx, c.conn.Datacenter)
		}
		return c.find.DefaultDatacenter(ctx)
	}
	dcs, err := c.find.DatacenterList(ctx, "*")
	if err != nil {
		return nil, fmt.Errorf("vCenter has no datacenter: %w", err)
	}
	if len(dcs) > 1 {
		var names []string
		for _, d := range dcs {
			names = append(names, d.Name())
		}
		return nil, fmt.Errorf("vCenter has several datacenters (%s), which BackupZit does not support yet; add the ESXi hosts directly instead, each with its own account", strings.Join(names, ", "))
	}
	return dcs[0], nil
}

// apiWritable reports whether the host's license allows API changes: the
// free "vSphere Hypervisor" license makes the API read-only.
func apiWritable(ctx context.Context, vc *vim25.Client) bool {
	ls, err := license.NewManager(vc).List(ctx)
	if err != nil {
		return false
	}
	for _, l := range ls {
		if strings.HasPrefix(l.EditionKey, "esx.hypervisor.") {
			return false
		}
	}
	return true
}

// Logout ends the API session and closes SSH.
func (c *Client) Logout() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if c.vim != nil {
		_ = session.NewManager(c.vim).Logout(ctx)
	}
	c.sshMu.Lock()
	if c.ssh != nil {
		_ = c.ssh.Close()
		c.ssh = nil
	}
	c.sshMu.Unlock()
}

// SSHKeyUnconfirmed is sent to agents instead of an SSH host key while none
// is confirmed: agents before 0.86 took any key then, and refuse this one.
const SSHKeyUnconfirmed = "none confirmed yet: accept the key on the Agents page of the console"

// SSHKeyError refuses an SSH host key nobody confirmed (SSH was off when the
// host was added). The password was not sent.
type SSHKeyError struct{ Key string }

func (e *SSHKeyError) Error() string {
	return "the SSH host key " + e.Key + " of the ESXi host is not confirmed yet, so the password was not sent. Compare it with the host and accept it on the Agents page of the console (on the command line: --ssh-host-key)"
}

// sshClient connects (once) to the host's SSH service.
func (c *Client) sshClient() (*ssh.Client, error) {
	c.sshMu.Lock()
	defer c.sshMu.Unlock()
	if c.ssh != nil {
		return c.ssh, nil
	}
	port := c.conn.SSHPort
	if port == 0 {
		port = 22
	}
	pw := c.conn.Password
	var unconfirmed *SSHKeyError
	cfg := &ssh.ClientConfig{
		User: c.conn.User,
		Auth: []ssh.AuthMethod{
			ssh.Password(pw),
			// ESXi asks for the password with keyboard-interactive.
			ssh.KeyboardInteractive(func(_, _ string, qs []string, _ []bool) ([]string, error) {
				ans := make([]string, len(qs))
				for i := range ans {
					ans[i] = pw
				}
				return ans, nil
			}),
		},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			fp := ssh.FingerprintSHA256(key)
			c.SSHHostKey = fp
			if !strings.HasPrefix(c.conn.SSHHostKey, "SHA256:") {
				unconfirmed = &SSHKeyError{Key: fp}
				return unconfirmed
			}
			if fp != c.conn.SSHHostKey {
				return fmt.Errorf("the ESXi SSH host key changed (%s, expected %s)", fp, c.conn.SSHHostKey)
			}
			return nil
		},
		Timeout: 20 * time.Second,
	}
	host, _, err := net.SplitHostPort(hostPort(c.conn.Host, 443))
	if err != nil {
		return nil, err
	}
	cl, err := tlsutil.DialSSH(context.Background(), hostPort(host, port), cfg)
	if unconfirmed != nil {
		return nil, unconfirmed
	}
	if err != nil {
		return nil, fmt.Errorf("SSH to %s (enable SSH on the ESXi host: Host → Actions → Services → Enable Secure Shell): %w", host, err)
	}
	c.ssh = cl
	return cl, nil
}

// run executes a shell command on the host and returns its output.
func (c *Client) run(ctx context.Context, cmd string) (string, error) {
	cl, err := c.sshClient()
	if err != nil {
		return "", err
	}
	s, err := cl.NewSession()
	if err != nil {
		return "", err
	}
	defer s.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = s.Signal(ssh.SIGKILL)
			_ = s.Close()
		case <-done:
		}
	}()
	out, err := s.CombinedOutput(cmd)
	if err != nil {
		return string(out), fmt.Errorf("%s: %w: %s", strings.Fields(cmd)[0], err, strings.TrimSpace(lastLines(string(out), 3)))
	}
	return string(out), nil
}

func lastLines(s string, n int) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return strings.Join(l, " ")
}

// sq quotes a string for the ESXi shell.
func sq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// CheckSSH verifies that SSH works (needed for snapshots on free hosts
// and for restores).
func (c *Client) CheckSSH(ctx context.Context) error {
	out, err := c.run(ctx, "vmware -v")
	if err != nil {
		return err
	}
	if !strings.Contains(out, "ESXi") {
		return fmt.Errorf("unexpected answer over SSH: %q", strings.TrimSpace(out))
	}
	return nil
}

// PresentedFingerprints reads the certificate fingerprint of the host's
// HTTPS port and, when SSH answers on port 22, its SSH host key, without
// signing in (0.62: shown for confirmation before the password is sent).
// sshFP is empty when SSH is not reachable.
func PresentedFingerprints(ctx context.Context, host string) (tlsFP, sshFP string, err error) {
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 15 * time.Second},
		Config: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}} // #nosec G402 -- only reads the certificate to show it for confirmation
	conn, err := d.DialContext(ctx, "tcp", hostPort(host, 443))
	if err != nil {
		return "", "", err
	}
	cs := conn.(*tls.Conn).ConnectionState()
	_ = conn.Close()
	if len(cs.PeerCertificates) == 0 {
		return "", "", errors.New("no certificate")
	}
	tlsFP = Fingerprint(cs.PeerCertificates[0].Raw)
	h, _, splitErr := net.SplitHostPort(host)
	if splitErr != nil {
		h = strings.Trim(host, "[]")
	}
	nc, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(h, "22"))
	if err != nil {
		return tlsFP, "", nil
	}
	defer nc.Close()
	_ = nc.SetDeadline(time.Now().Add(15 * time.Second))
	// The default host key algorithms, as the SSH connection of a backup
	// uses them: the key shown is the key that connection sees.
	cfg := &ssh.ClientConfig{User: "root", Timeout: 10 * time.Second,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			sshFP = ssh.FingerprintSHA256(key)
			return errors.New("host key read")
		}}
	if c, _, _, err := ssh.NewClientConn(nc, h, cfg); err == nil {
		_ = c.Close()
	}
	return tlsFP, sshFP, nil
}
