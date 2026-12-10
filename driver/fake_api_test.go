package driver

import (
	"bufio"
	"io"
	"net"
	"sync"
	"testing"

	"github.com/go-routeros/routeros/v3/proto"
)

// apiSentence is one reply sentence the fake API server sends back to the
// client: word is the leading sentence word ("!re", "!trap", "!done") and
// pairs are the sentence's =key=value words (rendered as "=key=value").
type apiSentence struct {
	word  string
	pairs []proto.Pair
}

// fakeAPIRouter is an in-process server speaking the RouterOS native API
// wire protocol (length-prefixed words, plaintext transport) over TCP. It
// accepts any login, answers each request sentence with canned reply
// sentences, and records every sentence the driver sends — the API analogue
// of fakeRouter (fake_mikrotik_test.go).
type fakeAPIRouter struct {
	t        *testing.T
	listener net.Listener

	mu       sync.Mutex
	commands [][]string
	respond  func(words []string) []apiSentence
}

func newFakeAPIRouter(t *testing.T) *fakeAPIRouter {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	f := &fakeAPIRouter{listener: lis}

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

func (f *fakeAPIRouter) addr() string {
	return f.listener.Addr().String()
}

// setRespond installs the reply generator: each request sentence (the words
// the driver sent, in order) is answered with the returned reply sentences.
func (f *fakeAPIRouter) setRespond(fn func(words []string) []apiSentence) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.respond = fn
}

func (f *fakeAPIRouter) record(words []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, words)
}

// executed returns a copy of all request sentences received (including the
// initial /login), in order.
func (f *fakeAPIRouter) executed() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, len(f.commands))
	copy(out, f.commands)
	return out
}

func (f *fakeAPIRouter) handleConn(conn net.Conn) {
	defer conn.Close()

	r := bufio.NewReader(conn)
	w := proto.NewWriter(conn)

	for {
		words, err := f.readSentence(r)
		if err != nil {
			return
		}
		if len(words) == 0 {
			continue
		}
		f.record(words)

		if words[0] == "/login" {
			// Post-6.43 cleartext login: a bare !done (no "ret" key)
			// authenticates the client.
			if err := writeAPISentence(w, apiSentence{word: "!done"}); err != nil {
				return
			}
			continue
		}

		f.mu.Lock()
		resp := f.respond
		f.mu.Unlock()

		var sentences []apiSentence
		if resp != nil {
			sentences = resp(words)
		}
		for _, s := range sentences {
			if err := writeAPISentence(w, s); err != nil {
				return
			}
		}
	}
}

// readSentence reads one length-prefixed sentence: words until the empty
// end-of-sentence word. The read side is hand-rolled because proto.Reader
// rejects the "?k=v" filter words the API transport sends (its sentence
// validation only allows "!"/"="/".tag=" words after the first).
func (f *fakeAPIRouter) readSentence(r *bufio.Reader) ([]string, error) {
	var words []string
	for {
		word, err := readAPIWord(r)
		if err != nil {
			return nil, err
		}
		if len(word) == 0 {
			return words, nil
		}
		words = append(words, word)
	}
}

// readAPIWord decodes one length-prefixed word, mirroring proto's length
// encoding (1/2/3/4-byte big-endian length prefixes).
func readAPIWord(r *bufio.Reader) (string, error) {
	l, err := readAPILength(r)
	if err != nil {
		return "", err
	}
	if l == 0 {
		return "", nil
	}
	b := make([]byte, l)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", err
	}
	return string(b), nil
}

func readAPILength(r *bufio.Reader) (int64, error) {
	var b [1]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	l := int64(b[0])
	switch {
	case l&0x80 == 0x00:
	case l&0xC0 == 0x80:
		n, err := readAPINumber(r, 1)
		if err != nil {
			return 0, err
		}
		l = l&^0xC0<<8 | n
	case l&0xE0 == 0xC0:
		n, err := readAPINumber(r, 2)
		if err != nil {
			return 0, err
		}
		l = l&^0xE0<<16 | n
	case l&0xF0 == 0xE0:
		n, err := readAPINumber(r, 3)
		if err != nil {
			return 0, err
		}
		l = l&^0xF0<<24 | n
	case l&0xF8 == 0xF0:
		n, err := readAPINumber(r, 4)
		if err != nil {
			return 0, err
		}
		l = n
	}
	return l, nil
}

func readAPINumber(r *bufio.Reader, size int) (int64, error) {
	b := make([]byte, size)
	if _, err := io.ReadFull(r, b); err != nil {
		return 0, err
	}
	var n int64
	for _, ch := range b {
		n = n<<8 | int64(ch)
	}
	return n, nil
}

// writeAPISentence writes one sentence: the leading word, then each pair as
// a "=key=value" word, terminated by the empty end-of-sentence word.
func writeAPISentence(w proto.Writer, s apiSentence) error {
	w.BeginSentence()
	w.WriteWord(s.word)
	for _, p := range s.pairs {
		w.WriteWord("=" + p.Key + "=" + p.Value)
	}
	return w.EndSentence()
}
