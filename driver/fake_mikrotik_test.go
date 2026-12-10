package driver

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
)

// fakeRouter is an in-process SSH server that mimics a RouterOS device: it
// accepts password auth, answers exec requests with canned output, and
// records every command the driver sends. It lets the controller tests
// assert the exact RouterOS CLI commands produced by the driver.
type fakeRouter struct {
	t        *testing.T
	config   *ssh.ServerConfig
	listener net.Listener

	mu       sync.Mutex
	commands []string
	respond  func(cmd string) string
}

func newFakeRouter(t *testing.T) *fakeRouter {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generating host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("creating signer: %v", err)
	}

	f := &fakeRouter{
		config: &ssh.ServerConfig{
			PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
				return &ssh.Permissions{}, nil // accept any credentials
			},
		},
	}
	f.config.AddHostKey(signer)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	f.listener = lis

	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			go f.handleConn(conn)
		}
	}()
	t.Cleanup(func() { lis.Close() })
	return f
}

func (f *fakeRouter) addrPort() int {
	return f.listener.Addr().(*net.TCPAddr).Port
}

func (f *fakeRouter) setRespond(fn func(cmd string) string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.respond = fn
}

// setDiskDiscovery makes the fake router answer target-name discovery queries
// ("/disk/print detail where slot=...") from the given slot → names map,
// rendering each entry as a realistic detail print (with wrapped quoted
// values — see renderDiskDetail). Unknown slots answer empty (no such disk);
// every other command falls through to the previously installed respond
// function.
func (f *fakeRouter) setDiskDiscovery(discovery map[string]targetNames) {
	f.mu.Lock()
	defer f.mu.Unlock()
	prev := f.respond
	f.respond = func(cmd string) string {
		if slot, ok := parseSlotQuery(cmd); ok {
			if names, ok := discovery[slot]; ok {
				return renderDiskDetail(slot, names)
			}
			return ""
		}
		if prev != nil {
			return prev(cmd)
		}
		return ""
	}
}

// parseSlotQuery extracts the slot from a "/disk/print detail where slot=..."
// discovery query. ok is false when cmd is not one.
func parseSlotQuery(cmd string) (slot string, ok bool) {
	const prefix = "/disk/print detail where slot="
	if !strings.HasPrefix(cmd, prefix) {
		return "", false
	}
	rest := cmd[len(prefix):]
	if len(rest) >= 2 && rest[0] == '"' {
		if end := strings.Index(rest[1:], "\""); end >= 0 {
			return rest[1 : 1+end], true
		}
	}
	return "", false
}

// renderDiskDetail renders one disk as RouterOS "/disk/print detail" would
// print it: properties in key=value / key="value" form, with long quoted
// values wrapped across indented continuation lines — exactly the wrapping
// the driver's parser must handle (observed live even over non-tty SSH).
// Only the export-name properties that are actually set are rendered,
// mirroring the router's output for disabled exports.
func renderDiskDetail(slot string, names targetNames) string {
	quoted := func(v string) string { return `"` + wrapMidToken(v) + `"` }
	var b strings.Builder
	b.WriteString("Flags: B - BLOCK-DEVICE; i - ISCSI-EXPORT\n")
	fmt.Fprintf(&b, " 0  Bi type=file slot=%q slot-default=\"\"\n", slot)
	b.WriteString("     parent=\"\" fs=-\n")
	fmt.Fprintf(&b, "     model=\"/storage/k8s-vols/%s/volume.img\"\n", slot)
	b.WriteString("     size=1 073 741 824 mount-filesystem=yes mount-read-only=no compress=no\n")
	b.WriteString("     sector-size=512 raid-master=none\n")
	if names.iqn != "" {
		b.WriteString("     iscsi-export=yes\n")
		fmt.Fprintf(&b, "     iscsi-server-iqn=%s\n", quoted(names.iqn))
	} else {
		b.WriteString("     iscsi-export=no\n")
	}
	if names.nqn != "" {
		b.WriteString("     nvme-tcp-export=yes\n")
		fmt.Fprintf(&b, "     nvme-tcp-server-nqn=%s\n", quoted(names.nqn))
	} else {
		b.WriteString("     nvme-tcp-export=no\n")
	}
	fmt.Fprintf(&b, "     file-path=/storage/k8s-vols/%s/volume.img file-size=1.0GiB file-offset=0\n", slot)
	return b.String()
}

// wrapMidToken splits a long value across two indented continuation lines,
// mimicking how RouterOS print detail wraps long quoted values. Values at or
// below the wrap width are returned as-is (the parser must handle both).
func wrapMidToken(v string) string {
	const wrapAt = 40
	if len(v) <= wrapAt {
		return v
	}
	return v[:wrapAt] + "\n                        " + v[wrapAt:]
}

func (f *fakeRouter) record(cmd string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, cmd)
}

// executed returns a copy of all commands received, in order.
func (f *fakeRouter) executed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.commands))
	copy(out, f.commands)
	return out
}

func (f *fakeRouter) handleConn(conn net.Conn) {
	sshConn, chans, reqs, err := ssh.NewServerConn(conn, f.config)
	if err != nil {
		return
	}
	defer sshConn.Close()

	go func() {
		for req := range reqs {
			if req.WantReply {
				// Answer the client's keepalive probes; reject anything else.
				req.Reply(req.Type == "keepalive@openssh.com", nil)
			}
		}
	}()

	for newCh := range chans {
		go f.handleChannel(newCh)
	}
	sshConn.Wait()
}

func (f *fakeRouter) handleChannel(newCh ssh.NewChannel) {
	ch, requests, err := newCh.Accept()
	if err != nil {
		return
	}
	defer ch.Close()

	for req := range requests {
		if req.Type == "exec" {
			// The client blocks in SendRequest("exec", wantReply=true)
			// until we reply; without this the connection tears down
			// and the client sees EOF.
			if req.WantReply {
				req.Reply(true, nil)
			}
			cmd := parseSSHPayloadString(req.Payload)
			f.record(cmd)

			f.mu.Lock()
			resp := ""
			if f.respond != nil {
				resp = f.respond(cmd)
			}
			f.mu.Unlock()

			if resp != "" {
				ch.Write([]byte(resp))
			}
			ch.SendRequest("exit-status", false, []byte{0, 0, 0, 0})
			ch.Close()
			return
		}
		if req.WantReply {
			req.Reply(false, nil)
		}
	}
}

// parseSSHPayloadString decodes the SSH wire "string" payload of an exec
// request (4-byte big-endian length followed by the bytes).
func parseSSHPayloadString(payload []byte) string {
	if len(payload) < 4 {
		return ""
	}
	n := binary.BigEndian.Uint32(payload[:4])
	if uint64(len(payload)) < 4+uint64(n) {
		return ""
	}
	return string(payload[4 : 4+n])
}
