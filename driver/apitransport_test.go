package driver

import (
	"context"
	"strings"
	"testing"

	"github.com/go-routeros/routeros/v3"
	"github.com/go-routeros/routeros/v3/proto"
)

func TestTokenizeCLICommand(t *testing.T) {
	tests := []struct {
		name string
		cmd  string
		want []string
	}{
		{
			name: "print detail where drops detail and unquotes filters",
			cmd:  `/disk/print detail where slot="ocp-abc"`,
			want: []string{"/disk/print", "?slot=ocp-abc"},
		},
		{
			name: "subvolume print where",
			cmd:  `/disk/btrfs/subvolume/print where name="ocp-abc"`,
			want: []string{"/disk/btrfs/subvolume/print", "?name=ocp-abc"},
		},
		{
			name: "add parameters become =k=v words",
			cmd:  `/disk/add file="/storage/k8s-vols/x/volume.img" size=1073741824 iscsi-export=yes`,
			want: []string{"/disk/add", "=file=/storage/k8s-vols/x/volume.img", "=size=1073741824", "=iscsi-export=yes"},
		},
		{
			name: "add with parent and read-only flag",
			cmd:  `/disk/btrfs/subvolume/add fs=storage parent="vols/k8s-x" name="vols/k8s-x" read-only=no`,
			want: []string{"/disk/btrfs/subvolume/add", "=fs=storage", "=parent=vols/k8s-x", "=name=vols/k8s-x", "=read-only=no"},
		},
		{
			name: "quoted value containing spaces stays one word",
			cmd:  `/disk/btrfs/subvolume/add fs=storage name="a b"`,
			want: []string{"/disk/btrfs/subvolume/add", "=fs=storage", "=name=a b"},
		},
		{
			name: "bracketed find clause becomes filter words",
			cmd:  `/disk/remove [find slot="ocp-abc"]`,
			want: []string{"/disk/remove", "?slot=ocp-abc"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tokenizeCLICommand(tt.cmd)
			if err != nil {
				t.Fatalf("tokenizeCLICommand(%q): %v", tt.cmd, err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("words = %q, want %q", got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("word %d = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestTokenizeCLICommandErrors(t *testing.T) {
	for _, cmd := range []string{
		"",
		"   ",
		`/disk/print detail where slot`, // filter token without "="
	} {
		if _, err := tokenizeCLICommand(cmd); err == nil {
			t.Errorf("tokenizeCLICommand(%q) = nil error, want error", cmd)
		}
	}
}

func TestSplitCLIWords(t *testing.T) {
	tests := []struct {
		cmd  string
		want []string
	}{
		{`/disk/print detail where slot="ocp-abc"`, []string{"/disk/print", "detail", "where", "slot=ocp-abc"}},
		{`/x/add name="a b" size=1`, []string{"/x/add", "name=a b", "size=1"}},
		{`/x/print`, []string{"/x/print"}},
		{"", nil},
	}
	for _, tt := range tests {
		got := splitCLIWords(tt.cmd)
		if len(got) != len(tt.want) {
			t.Fatalf("splitCLIWords(%q) = %q, want %q", tt.cmd, got, tt.want)
		}
		for i := range tt.want {
			if got[i] != tt.want[i] {
				t.Errorf("splitCLIWords(%q) word %d = %q, want %q", tt.cmd, i, got[i], tt.want[i])
			}
		}
	}
}

func TestGroupDigits(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", ""},
		{"0", "0"},
		{"123", "123"},
		{"1234", "1 234"},
		{"12345", "12 345"},
		{"1073741824", "1 073 741 824"},
		{"abc", "abc"},
		{"12a34", "12a34"}, // non-numeric passes through unchanged
	}
	for _, tt := range tests {
		if got := groupDigits(tt.in); got != tt.want {
			t.Errorf("groupDigits(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestRenderReply(t *testing.T) {
	tests := []struct {
		name  string
		reply *routeros.Reply
		want  string
	}{
		{
			name:  "nil reply",
			reply: nil,
			want:  "",
		},
		{
			name: "size renders unquoted with grouped digits",
			reply: &routeros.Reply{Re: []*proto.Sentence{
				{List: []proto.Pair{{Key: ".id", Value: "*1"}, {Key: "slot", Value: "ocp-abc"}, {Key: "size", Value: "1073741824"}}},
			}},
			want: ".id=*1 slot=ocp-abc size=1 073 741 824\n",
		},
		{
			name: "values with whitespace are quoted",
			reply: &routeros.Reply{Re: []*proto.Sentence{
				{List: []proto.Pair{{Key: "comment", Value: "hello world"}}},
			}},
			want: `comment="hello world"` + "\n",
		},
		{
			name: "values with quotes are escaped",
			reply: &routeros.Reply{Re: []*proto.Sentence{
				{List: []proto.Pair{{Key: "comment", Value: `say "hi"`}}},
			}},
			want: `comment="say \"hi\""` + "\n",
		},
		{
			name: "empty-list sentences are skipped, one line per entry",
			reply: &routeros.Reply{Re: []*proto.Sentence{
				{},
				{List: []proto.Pair{{Key: "a", Value: "1"}}},
				{List: []proto.Pair{{Key: "b", Value: "2"}}},
			}},
			want: "a=1\nb=2\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := renderReply(tt.reply); got != tt.want {
				t.Errorf("renderReply = %q, want %q", got, tt.want)
			}
		})
	}
}

// apiTestClient builds a MikrotikClient + apiTransport pair wired to the fake
// API server. The transport dials the fake's random port via addrOverride.
func apiTestClient(t *testing.T, f *fakeAPIRouter) (*MikrotikClient, *apiTransport) {
	t.Helper()
	cfg := &Config{
		Host:      "127.0.0.1",
		Port:      22,
		User:      "csi",
		Password:  "secret",
		Transport: TransportAPI,
	}
	mc := NewMikrotikClient(NewConfigHolder(cfg))
	t.Cleanup(func() { mc.Close() })
	tr := &apiTransport{mc: mc, addrOverride: f.addr()}
	return mc, tr
}

func TestAPITransportExec(t *testing.T) {
	f := newFakeAPIRouter(t)
	_, tr := apiTestClient(t, f)

	f.setRespond(func(words []string) []apiSentence {
		if words[0] == "/disk/print" {
			return []apiSentence{
				{word: "!re", pairs: []proto.Pair{
					{Key: ".id", Value: "*1"},
					{Key: "slot", Value: "ocp-abc"},
					{Key: "size", Value: "1073741824"},
					{Key: "iscsi-server-iqn", Value: "iqn.2000-02.com.mikrotik:ocp-abc"},
				}},
				{word: "!done"},
			}
		}
		return []apiSentence{{word: "!done"}}
	})

	out, err := tr.exec(context.Background(), `/disk/print detail where slot="ocp-abc"`)
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	// The rendered reply must satisfy the driver's text parsers: size
	// unquoted with CLI-style digit grouping (sizeFieldRe).
	if !strings.Contains(out, "size=1 073 741 824") {
		t.Errorf("rendered output missing grouped size: %q", out)
	}
	if !strings.Contains(out, "iscsi-server-iqn=iqn.2000-02.com.mikrotik:ocp-abc") {
		t.Errorf("rendered output missing IQN: %q", out)
	}

	// The fake must have seen the login sentence and the print query with
	// its unquoted filter word.
	executed := f.executed()
	if len(executed) == 0 || executed[0][0] != "/login" {
		t.Fatalf("expected login sentence first, got %q", executed)
	}
	if got := executed[0]; strings.Join(got, " ") != "/login =name=csi =password=secret" {
		t.Errorf("login sentence = %q", got)
	}
	if len(executed) != 2 {
		t.Fatalf("command count = %d, want 1 (plus login): %q", len(executed)-1, executed)
	}
	if got := executed[1]; strings.Join(got, " ") != "/disk/print ?slot=ocp-abc" {
		t.Errorf("print sentence = %q", got)
	}
}

func TestAPITransportErrorClassification(t *testing.T) {
	f := newFakeAPIRouter(t)
	_, tr := apiTestClient(t, f)

	f.setRespond(func(words []string) []apiSentence {
		return []apiSentence{
			{word: "!trap", pairs: []proto.Pair{{Key: "message", Value: "failure: File exists"}}},
			{word: "!done"},
		}
	})

	_, err := tr.exec(context.Background(), `/disk/add file=/storage/x size=1 iscsi-export=yes`)
	if err == nil {
		t.Fatal("exec = nil error, want trap error")
	}
	// DeviceError.Error() = "from RouterOS device: <message>"; the existing
	// phrase classifiers must pick the duplicate-creation trap up.
	if !isAlreadyExists(err.Error()) {
		t.Errorf("isAlreadyExists(%q) = false, want true", err)
	}
	if !isRouterOSFailure(err.Error()) {
		t.Errorf("isRouterOSFailure(%q) = false, want true", err)
	}
	if !strings.Contains(err.Error(), "from RouterOS device: failure: File exists") {
		t.Errorf("error message = %q", err)
	}
}

func TestAPITransportNetworkError(t *testing.T) {
	f := newFakeAPIRouter(t)
	addr := f.addr()
	f.listener.Close() // nothing listening now

	mc := NewMikrotikClient(NewConfigHolder(&Config{
		Host:      "127.0.0.1",
		User:      "csi",
		Password:  "secret",
		Transport: TransportAPI,
	}))
	defer mc.Close()
	tr := &apiTransport{mc: mc, addrOverride: addr}

	_, err := tr.exec(context.Background(), `/disk/print`)
	if err == nil {
		t.Fatal("exec to closed port = nil error, want network error")
	}
	// DialContext wraps the net error with %w, so errors.As must find the
	// *net.OpError and MikrotikClient.Run will pace reconnects on it.
	if !isNetworkError(err) {
		t.Errorf("isNetworkError(%v) = false, want true", err)
	}
}

func TestAPITransportRemoveFindRewrite(t *testing.T) {
	f := newFakeAPIRouter(t)
	_, tr := apiTestClient(t, f)

	f.setRespond(func(words []string) []apiSentence {
		if words[0] == "/disk/print" {
			// Two matching entries, then an entry without .id is skipped.
			return []apiSentence{
				{word: "!re", pairs: []proto.Pair{{Key: ".id", Value: "*1"}, {Key: "slot", Value: "ocp-abc"}}},
				{word: "!re", pairs: []proto.Pair{{Key: ".id", Value: "*2"}, {Key: "slot", Value: "ocp-abc"}}},
				{word: "!re", pairs: []proto.Pair{{Key: "slot", Value: "ocp-abc"}}},
				{word: "!done"},
			}
		}
		return []apiSentence{{word: "!done"}}
	})

	// Zero-error path: the CLI form "/disk/remove [find ...]" is idempotent.
	if _, err := tr.exec(context.Background(), `/disk/remove [find slot="ocp-abc"]`); err != nil {
		t.Fatalf("exec remove-find: %v", err)
	}

	var got []string
	for _, words := range f.executed() {
		if words[0] == "/login" {
			continue
		}
		got = append(got, strings.Join(words, " "))
	}
	want := []string{
		`/disk/print ?slot=ocp-abc`,
		`/disk/remove =.id=*1`,
		`/disk/remove =.id=*2`,
	}
	if len(got) != len(want) {
		t.Fatalf("sentences = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("sentence %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestAPITransportRemoveFindNoMatch(t *testing.T) {
	f := newFakeAPIRouter(t)
	_, tr := apiTestClient(t, f)

	f.setRespond(func(words []string) []apiSentence {
		if words[0] == "/disk/print" {
			return []apiSentence{{word: "!done"}} // empty table
		}
		return []apiSentence{{word: "!done"}}
	})

	// An empty find must succeed without sending any remove (mirrors the
	// CLI's idempotent behavior that DeleteVolume relies on).
	if _, err := tr.exec(context.Background(), `/disk/remove [find slot="missing"]`); err != nil {
		t.Fatalf("exec remove-find with no matches: %v", err)
	}
	for _, words := range f.executed() {
		if words[0] == "/disk/remove" {
			t.Errorf("unexpected remove sentence sent: %q", words)
		}
	}
}

func TestTransportLockedSelection(t *testing.T) {
	mc := NewMikrotikClient(NewConfigHolder(&Config{Host: "127.0.0.1", Transport: TransportSSH}))
	defer mc.Close()

	mc.mu.Lock()
	defer mc.mu.Unlock()

	if _, ok := mc.transportLocked().(*sshTransport); !ok {
		t.Fatalf("ssh config selected %T, want *sshTransport", mc.transportLocked())
	}

	// CR hot-reload flips the transport to api: the transport must swap.
	mc.cfgs.Set(&Config{Host: "127.0.0.1", Transport: TransportAPI})
	if _, ok := mc.transportLocked().(*apiTransport); !ok {
		t.Fatalf("api config selected %T, want *apiTransport", mc.transportLocked())
	}

	// A raw config with an empty Transport (tests build &Config{} literals)
	// must fall back to SSH without panicking.
	mc.cfgs.Set(&Config{Host: "127.0.0.1"})
	if _, ok := mc.transportLocked().(*sshTransport); !ok {
		t.Fatalf("empty-transport config selected %T, want *sshTransport", mc.transportLocked())
	}
}
