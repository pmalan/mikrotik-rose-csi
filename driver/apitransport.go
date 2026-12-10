package driver

import (
	"context"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-routeros/routeros/v3"
	"github.com/go-routeros/routeros/v3/proto"
	"github.com/sirupsen/logrus"
)

// apiTransport executes RouterOS CLI commands over the router's native API
// service (plaintext :8728 — TLS/8729 is deliberately out of scope). It
// keeps the CLI-facing contract of sshTransport: exec receives one CLI
// command line and returns CLI-style text, so the existing parsers
// (sizeFieldRe, iscsiNameRE/nvmeNameRE, the Exists emptiness checks) work
// unchanged across transports.
//
// Wire mapping (verified against RouterOS 7.25.2):
//
//   - "/x/print detail where k=v" → "/x/print" + unquoted "?k=v" filter
//     words. The API print always returns the full map, so the CLI "detail"
//     modifier is dropped; quoted filter words match nothing, so filters go
//     out unquoted.
//   - "/x/add k=v ..." → "/x/add" + "=k=v" parameter words (bare CLI flags
//     like iscsi-export=yes are just k=v parameters).
//   - "/x/remove [find k=v ...]" → driver-side rewrite: the API has no find
//     support (standalone find is inert even over SSH on 7.25.2), so exec
//     print-queries the same table with "?k=v" filter words and removes each
//     match by its .id. Zero matches is success, mirroring the CLI's
//     idempotent empty-find remove.
//
// Error classification is shared with SSH: DialContext failures wrap
// net.OpError (isNetworkError → paced reconnect), and router trap sentences
// surface as routeros.DeviceError whose message carries the router's own
// text ("failure: File exists", "no such item"), which the existing phrase
// checks (isRouterOSFailure / isAlreadyExists) classify.
type apiTransport struct {
	mc  *MikrotikClient
	cli *routeros.Client

	// addrOverride, when set, replaces the default Host:8728 dial address.
	// It exists only for tests (the fake API server listens on a random
	// port); production always dials the config host's API port.
	addrOverride string
}

// removeFindRe matches the CLI remove form "/path/remove [find <filters>]"
// that the controller builds (controller.go). The command path itself never
// contains whitespace, so the greedy \S+ backtracks correctly against the
// literal "/remove" that follows it.
var removeFindRe = regexp.MustCompile(`^(\S+)/remove\s+\[find\s+(.*)\]\s*$`)

func (t *apiTransport) exec(ctx context.Context, command string) (string, error) {
	if m := removeFindRe.FindStringSubmatch(command); m != nil {
		return t.execRemoveFind(ctx, m[1], m[2])
	}
	words, err := tokenizeCLICommand(command)
	if err != nil {
		return "", err
	}
	cli, err := t.connect(ctx)
	if err != nil {
		return "", err
	}
	// Each element of words is one protocol word of a single sentence.
	reply, err := cli.RunArgsContext(ctx, words)
	if err != nil {
		return "", err
	}
	return renderReply(reply), nil
}

// execRemoveFind rewrites "/path/remove [find k=v ...]" into a
// "/path/print" query plus one "/path/remove" per matched .id. It returns
// success on zero matches: the CLI form is idempotent ("empty find removes
// nothing") and callers (DeleteVolume/DeleteSnapshot) rely on that.
func (t *apiTransport) execRemoveFind(ctx context.Context, path, findSpec string) (string, error) {
	cli, err := t.connect(ctx)
	if err != nil {
		return "", err
	}
	words, err := tokenizeCLICommand(path + "/print where " + findSpec)
	if err != nil {
		return "", err
	}
	reply, err := cli.RunArgsContext(ctx, words)
	if err != nil {
		return "", err
	}
	for _, sen := range reply.Re {
		id := sen.Map[".id"]
		if id == "" {
			continue
		}
		if _, err := cli.RunArgsContext(ctx, []string{path + "/remove", "=.id=" + id}); err != nil {
			// A concurrent delete may have removed the item between the
			// query and this remove; mirror the CLI's idempotent behavior.
			if strings.Contains(err.Error(), "no such item") {
				continue
			}
			return "", err
		}
	}
	return "", nil
}

func (t *apiTransport) connect(ctx context.Context) (*routeros.Client, error) {
	if t.cli != nil {
		// Same optimistic-reuse policy as sshTransport: never probe a
		// cached connection. A dead one surfaces as a command error,
		// which MikrotikClient.Run converts into a paced reconnect.
		return t.cli, nil
	}
	cfg := t.mc.cfgs.Get()
	addr := t.dialAddr(cfg)
	if err := t.mc.waitForDialSlot(ctx); err != nil {
		return nil, err
	}
	t.mc.lastDial = time.Now()
	cli, err := routeros.DialContext(ctx, addr, cfg.User, cfg.Password)
	if err != nil {
		return nil, fmt.Errorf("api dial %s: %w", addr, err)
	}
	logrus.WithField("host", addr).Debug("connected to Mikrotik via API")
	t.cli = cli
	return cli, nil
}

// dialAddr returns the address to dial for the API service: the test
// override when set, otherwise the config host's plaintext API port.
func (t *apiTransport) dialAddr(cfg *Config) string {
	if t.addrOverride != "" {
		return t.addrOverride
	}
	return net.JoinHostPort(cfg.Host, strconv.Itoa(defaultAPIPort))
}

func (t *apiTransport) close() {
	if t.cli != nil {
		t.cli.Close()
		t.cli = nil
	}
}

// splitCLIWords splits a CLI command line into tokens: whitespace-separated,
// with double-quoted runs kept as single tokens (quotes stripped, backslash
// escapes resolved inside quotes). This mirrors the way the driver builds
// commands with fmt's %q verb.
func splitCLIWords(cmd string) []string {
	var tokens []string
	var cur strings.Builder
	started := false
	inQuote := false
	escaped := false
	for _, r := range cmd {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped = false
			started = true
		case r == '\\':
			escaped = true
			started = true
		case r == '"':
			inQuote = !inQuote
			started = true
		case !inQuote && (r == ' ' || r == '\t'):
			if started {
				tokens = append(tokens, cur.String())
				cur.Reset()
				started = false
			}
		default:
			cur.WriteRune(r)
			started = true
		}
	}
	if started {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

// tokenizeCLICommand converts one CLI command line into the wire words of a
// single API sentence: the command path stays as-is, "detail" is dropped
// (API print always returns the full map), filters after "where" or inside
// a "[find ...]" clause become unquoted "?k=v" words, and add parameters
// become "=k=v" words.
func tokenizeCLICommand(command string) ([]string, error) {
	tokens := splitCLIWords(command)
	if len(tokens) == 0 {
		return nil, fmt.Errorf("empty RouterOS command")
	}
	words := []string{tokens[0]}
	filterMode := false
	for _, tok := range tokens[1:] {
		closes := false
		if strings.HasPrefix(tok, "[find") {
			tok = strings.TrimPrefix(tok, "[find")
			filterMode = true
		}
		if strings.HasSuffix(tok, "]") {
			tok = tok[:len(tok)-1]
			closes = true
		}
		switch tok {
		case "", "detail":
			// Empty tokens are bracket artifacts; "detail" is a CLI-only
			// modifier (the API print always returns the full map).
		case "where":
			filterMode = true
		default:
			eq := strings.Index(tok, "=")
			if eq <= 0 {
				return nil, fmt.Errorf("unsupported CLI token %q in command %q", tok, command)
			}
			k, v := tok[:eq], tok[eq+1:]
			if filterMode {
				words = append(words, "?"+k+"="+v)
			} else {
				words = append(words, "="+k+"="+v)
			}
		}
		if closes {
			filterMode = false
		}
	}
	return words, nil
}

// renderReply converts API reply sentences into CLI-style text so the
// existing text parsers work unchanged: one line per entry, space-separated
// key=value pairs, values containing whitespace quoted, and the disk "size"
// field rendered unquoted with CLI-style space-grouped digits (sizeFieldRe
// requires digits immediately after "size=").
func renderReply(reply *routeros.Reply) string {
	if reply == nil {
		return ""
	}
	var sb strings.Builder
	for _, sen := range reply.Re {
		if len(sen.List) == 0 {
			continue
		}
		for i, p := range sen.List {
			if i > 0 {
				sb.WriteByte(' ')
			}
			sb.WriteString(renderPair(p))
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}

func renderPair(p proto.Pair) string {
	if p.Key == "size" {
		return p.Key + "=" + groupDigits(p.Value)
	}
	if strings.ContainsAny(p.Value, " \t\r\n\"") {
		return p.Key + `="` + strings.ReplaceAll(p.Value, `"`, `\"`) + `"`
	}
	return p.Key + "=" + p.Value
}

// groupDigits renders an all-digit string the way the RouterOS CLI prints
// large numbers: space-separated groups of three ("1073741824" →
// "1 073 741 824"). Non-numeric values pass through unchanged.
func groupDigits(v string) string {
	if v == "" {
		return v
	}
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return v
		}
	}
	// The CLI groups digits in threes from the right; the leftmost group
	// holds the remainder (e.g. 1073741824 -> 1 073 741 824).
	lead := len(v) % 3
	if lead == 0 {
		lead = 3
	}
	var sb strings.Builder
	sb.Grow(len(v) + len(v)/3)
	sb.WriteString(v[:lead])
	for i := lead; i < len(v); i += 3 {
		sb.WriteByte(' ')
		sb.WriteString(v[i : i+3])
	}
	return sb.String()
}
