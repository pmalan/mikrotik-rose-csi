package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// dialTimeout bounds each TCP/SSH handshake attempt.
const dialTimeout = 15 * time.Second

// routerOSErrorPhrases are substrings RouterOS prints when a CLI command
// fails. RouterOS does not reliably propagate a non-zero exit status over
// SSH, so command failures are detected by inspecting output. These phrases
// are heuristics; verify against the target RouterOS version when adding
// error handling.
var routerOSErrorPhrases = []string{
	"no such item",
	"input failed",
	"bad command name",
	"not found",
	"failure",
	"invalid value",
}

var alreadyExistsPhrases = []string{
	"already exists",
	// RouterOS reports duplicate creation as "failure: File exists"
	// (e.g. /disk/btrfs/subvolume/add on an existing subvolume).
	"file exists",
	// /disk/add on an existing slot: "failure: already have device with
	// slot=<slot>".
	"already have device",
}

// routerTransport executes one RouterOS CLI command line against the router
// and returns CLI-style text. Two implementations exist: sshTransport (exec
// over SSH — the default) and apiTransport (the router's native API service
// on plaintext :8728 — opt-in via the transport config field). MikrotikClient
// selects the implementation per-Run from the config and swaps it when the
// configured type changes on a CR hot-reload.
//
// All transport methods are called with the MikrotikClient mutex held (Run
// serializes commands), so implementations may touch MikrotikClient state
// (lastDial) without extra locking.
type routerTransport interface {
	exec(ctx context.Context, command string) (string, error)
	close()
}

// MikrotikClient executes RouterOS CLI commands over SSH or the native API.
// Commands are serialized on a single connection: RouterOS CLI state (and its
// error reporting) is not guaranteed to be safe under concurrent sessions.
//
// Config is read through a ConfigHolder so a CR-driven hot-reload can swap
// it; Invalidate drops the cached connection so the next Run reconnects
// with the new credentials/host (and picks up a transport type change).
type MikrotikClient struct {
	cfgs *ConfigHolder

	mu       sync.Mutex
	tr       routerTransport
	trKind   string
	lastDial time.Time
}

// dialRetryBackoffs bounds the retry schedule inside Run for transient SSH
// failures (connection resets, handshake/auth rejections). The router's SSH
// server throttles rapid reconnects: during a provisioning burst it briefly
// rejects password auth ("unable to authenticate ... no supported methods
// remain"), and an immediate single retry (the old behavior) was not enough —
// external-provisioner then ate exponential workqueue backoff instead
// (measured: ~2 minutes of clone latency). Spacing the retries out inside the
// driver hides the throttle from callers.
var dialRetryBackoffs = []time.Duration{0, 200 * time.Millisecond, 500 * time.Millisecond, 1 * time.Second}

// dialMinInterval is the minimum spacing enforced between two dial attempts
// (global, across all Run callers and both transport types — Run serializes
// on c.mu).
// RouterOS's sshd rate-limits rapid new connections per source IP: measured
// from one host, logins faster than ~1/s start getting rejected after ~14 in
// quick succession, and once tripped the rejection window rejects every
// attempt for tens of seconds (observed: ~45s of auth failures during a
// vm2 clone). At ≥1 dial/s the router accepted 20/20. Pacing dials keeps the
// driver under the limit so the throttle never trips; the cached connection
// is then reused for everything else.
var dialMinInterval = time.Second

func NewMikrotikClient(cfgs *ConfigHolder) *MikrotikClient {
	return &MikrotikClient{cfgs: cfgs}
}

// Run executes one or more RouterOS CLI commands in order and returns the
// combined stdout/stderr of the last command. Transient connection failures
// are retried with spaced-out backoff (see dialRetryBackoffs); the connection
// is dropped and re-dialed between attempts.
func (c *MikrotikClient) Run(ctx context.Context, commands ...string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var lastErr error
	for i, delay := range dialRetryBackoffs {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if i > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(delay):
			}
		}
		out, err := c.runLocked(ctx, commands)
		if err == nil {
			return out, nil
		}
		lastErr = err
		if !isNetworkError(err) {
			return "", err
		}
		logrus.WithError(err).Warn("Connection to Mikrotik failed, reconnecting")
		c.closeLocked()
	}
	return "", lastErr
}

// transportLocked returns the transport for the currently configured type,
// closing and replacing it when the configured type changed. A CR hot-reload
// can flip transport ssh<->api; the swap happens here so no pod restart is
// needed. The caller must hold c.mu.
func (c *MikrotikClient) transportLocked() routerTransport {
	kind, err := NormalizeTransport(c.cfgs.Get().Transport)
	if err != nil {
		// Config validation rejects unsupported transports before they
		// reach the holder; treat anything that slipped through as SSH.
		kind = TransportSSH
	}
	if c.trKind != kind {
		if c.tr != nil {
			c.tr.close()
		}
		if kind == TransportAPI {
			c.tr = &apiTransport{mc: c}
		} else {
			c.tr = &sshTransport{mc: c}
		}
		c.trKind = kind
	}
	return c.tr
}

func (c *MikrotikClient) runLocked(ctx context.Context, commands []string) (string, error) {
	tr := c.transportLocked()

	var output strings.Builder
	for _, cmd := range commands {
		out, err := tr.exec(ctx, cmd)
		output.WriteString(out)
		if err != nil {
			return output.String(), fmt.Errorf("%w: command %q output: %s", err, cmd, strings.TrimSpace(out))
		}
	}
	return output.String(), nil
}

func execCommand(ctx context.Context, client *ssh.Client, command string) (string, error) {
	sess, err := client.NewSession()
	if err != nil {
		return "", fmt.Errorf("new session: %w", err)
	}
	defer sess.Close()

	var stdout, stderr bytes.Buffer
	sess.Stdout = &stdout
	sess.Stderr = &stderr

	if err := sess.Start(command); err != nil {
		return "", fmt.Errorf("start %q: %w", command, err)
	}
	if err := sess.Wait(); err != nil {
		// RouterOS may exit non-zero or exit 0 while still printing an
		// error; treat both as failures.
		combined := stderr.String() + stdout.String()
		if isRouterOSFailure(combined) {
			return stdout.String(), errors.New("routeros error")
		}
		return stdout.String(), fmt.Errorf("command %q: %w (stderr: %s)", command, err, strings.TrimSpace(stderr.String()))
	}
	if strings.TrimSpace(stderr.String()) != "" && isRouterOSFailure(stderr.String()) {
		// RouterOS prints CLI errors to stderr in some versions.
		return stdout.String(), errors.New("routeros error")
	}
	return stdout.String(), nil
}

// sshTransport executes CLI commands through an SSH exec session, one fresh
// session per command on a single cached connection. The connection is reused
// optimistically and NEVER probed: RouterOS's sshd does not answer
// keepalive@openssh.com global requests, so a probe-based health check tears
// down a healthy connection on every command — one fresh login per RouterOS
// command, which trips the router's auth throttle ("unable to authenticate ...
// no supported methods remain"). A genuinely dead connection surfaces as a
// command error instead, which MikrotikClient.Run converts into a paced
// reconnect (see isNetworkError).
type sshTransport struct {
	mc     *MikrotikClient
	client *ssh.Client
}

func (t *sshTransport) exec(ctx context.Context, command string) (string, error) {
	if t.client == nil {
		if err := t.connect(ctx); err != nil {
			return "", err
		}
	}
	return execCommand(ctx, t.client, command)
}

func (t *sshTransport) connect(ctx context.Context) error {
	mc := t.mc
	cfg := &ssh.ClientConfig{
		User:            mc.cfgs.Get().User,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), //nolint:gosec // documented; override via MIKROTIK_SSH_KNOWN_HOSTS
		Timeout:         dialTimeout,
	}

	if mc.cfgs.Get().KnownHosts != "" {
		cb, err := knownhosts.New(mc.cfgs.Get().KnownHosts)
		if err != nil {
			return fmt.Errorf("loading known hosts file: %w", err)
		}
		cfg.HostKeyCallback = cb
	}

	var auths []ssh.AuthMethod
	if mc.cfgs.Get().SSHKeyFile != "" {
		key, err := loadPrivateKey(mc.cfgs.Get().SSHKeyFile)
		if err != nil {
			return fmt.Errorf("loading SSH key: %w", err)
		}
		auths = append(auths, ssh.PublicKeys(key))
	} else {
		auths = append(auths, ssh.Password(mc.cfgs.Get().Password))
	}
	cfg.Auth = auths

	addr := net.JoinHostPort(mc.cfgs.Get().Host, strconv.Itoa(mc.cfgs.Get().Port))
	if err := mc.waitForDialSlot(ctx); err != nil {
		return err
	}
	mc.lastDial = time.Now()
	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("dial %s: %w", addr, err)
	}

	ch, chErrs, chReqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		conn.Close()
		return fmt.Errorf("ssh handshake %s: %w", addr, err)
	}
	t.client = ssh.NewClient(ch, chErrs, chReqs)
	logrus.WithField("host", addr).Debug("connected to Mikrotik")
	return nil
}

func (t *sshTransport) close() {
	if t.client != nil {
		t.client.Close()
		t.client = nil
	}
}

// waitForDialSlot blocks until a new dial attempt is allowed, enforcing
// dialMinInterval spacing between attempts (see dialMinInterval). The caller
// must hold c.mu.
func (c *MikrotikClient) waitForDialSlot(ctx context.Context) error {
	if c.lastDial.IsZero() {
		return nil
	}
	wait := time.Until(c.lastDial.Add(dialMinInterval))
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *MikrotikClient) closeLocked() {
	if c.tr != nil {
		c.tr.close()
	}
}

// Invalidate drops the cached connection so the next Run dials fresh with
// whatever config the holder currently holds. The CR watcher calls this after
// a hot-reload so credential/host changes take effect on the next command
// (dead connections otherwise only surface as command errors — there is
// deliberately no keepalive probe; see the dial-pacing comment above).
func (c *MikrotikClient) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeLocked()
}

// Close shuts down the cached connection.
func (c *MikrotikClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeLocked()
	return nil
}

func loadPrivateKey(path string) (ssh.Signer, error) {
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if signer, err := ssh.ParsePrivateKey(pem); err == nil {
		return signer, nil
	}
	// Fall back to an empty passphrase for encrypted keys.
	return ssh.ParsePrivateKeyWithPassphrase(pem, []byte(""))
}

// isNetworkError reports whether err looks like a transient SSH/network
// failure that warrants a reconnect.
func isNetworkError(err error) bool {
	if err == nil {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	msg := err.Error()
	for _, s := range []string{
		"connection refused", "connection reset", "connection closed",
		"connection lost", "broken pipe", "EOF", "i/o timeout",
		"handshake", "unable to negotiate", "no existing connection",
		"use of closed network connection",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// isRouterOSFailure reports whether RouterOS command output indicates an
// error condition.
func isRouterOSFailure(output string) bool {
	lower := strings.ToLower(output)
	for _, p := range routerOSErrorPhrases {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

// isAlreadyExists reports whether RouterOS output indicates a duplicate,
// used to make volume/snapshot creation idempotent under races.
func isAlreadyExists(output string) bool {
	lower := strings.ToLower(output)
	for _, p := range alreadyExistsPhrases {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

// Exists runs a RouterOS "print where" query and reports whether it matched
// anything. A matching query prints header plus entry lines; a no-match query
// prints nothing (verified on RouterOS 7.25.2: the standalone find command is
// a no-op over SSH exec, so existence checks must use print where), which gives
// idempotent existence checks without parsing errors.
func (c *MikrotikClient) Exists(ctx context.Context, queryCommand string) (bool, error) {
	out, err := c.Run(ctx, queryCommand)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) != "", nil
}
