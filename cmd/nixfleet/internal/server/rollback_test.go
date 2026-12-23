package server

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	cryptossh "golang.org/x/crypto/ssh"

	"github.com/nixfleet/nixfleet/internal/nix"
	"github.com/nixfleet/nixfleet/internal/ssh"
)

// rollbackHost makes web1 a loopback SSH server. It returns a function that
// gives the commands sent since its last call.
func rollbackHost(t *testing.T, ts *TestServer) func() []string {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := cryptossh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	block, err := cryptossh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(block), 0600); err != nil {
		t.Fatal(err)
	}
	config := &cryptossh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })

	var mu sync.Mutex
	var commands []string
	serve := func(conn net.Conn) {
		defer conn.Close()
		_, channels, requests, err := cryptossh.NewServerConn(conn, config)
		if err != nil {
			return
		}
		go cryptossh.DiscardRequests(requests)
		for newChannel := range channels {
			channel, requests, err := newChannel.Accept()
			if err != nil {
				return
			}
			go func() {
				defer channel.Close()
				for req := range requests {
					_ = req.Reply(req.Type == "exec", nil)
					if req.Type != "exec" {
						continue
					}
					mu.Lock()
					commands = append(commands, string(req.Payload[4:]))
					mu.Unlock()
					_, _ = channel.SendRequest("exit-status", false, binary.BigEndian.AppendUint32(nil, 0))
					return
				}
			}()
		}
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()

	host := ts.inventory.Hosts["web1"]
	host.Addr, host.SSHPort, host.SSHUser = "127.0.0.1", listener.Addr().(*net.TCPAddr).Port, "root"
	pool := ssh.NewPool(&ssh.PoolConfig{ClientConfig: &ssh.ClientConfig{KeyFiles: []string{keyFile}}})
	ts.pool = pool
	ts.deployer = &nix.Deployer{}
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		got := commands
		commands = nil
		return got
	}
}

func TestRollbackHostGeneration(t *testing.T) {
	ts := newTestServer(t)
	offline := ts.pool.(*offlinePool)
	post := func(query string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		ts.mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/hosts/web1/rollback"+query, nil))
		return rec
	}

	for _, query := range []string{
		"generation=abc", "generation=12abc", "generation=0", "generation=-1",
		"generation=1.5", "generation=%203", "generation=", "generation=Previous",
		// url.Values drops a pair that does not parse. It must not become "previous".
		"generation=%zz", "generation=3;x", "generation=3&x=%zz",
	} {
		rec := post("?" + query)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid generation") {
			t.Errorf("%q: status %d %s, want 400", query, rec.Code, rec.Body)
		}
	}
	if offline.calls != 0 {
		t.Errorf("refused values made %d connections", offline.calls)
	}

	commands := rollbackHost(t, ts)
	for query, want := range map[string]string{
		"":                     "--rollback",
		"?generation=previous": "--rollback",
		"?generation=3":        "nixfleet/system-3-link/activate",
	} {
		rec := post(query)
		sent := commands()
		if rec.Code != http.StatusOK || !slices.ContainsFunc(sent, func(c string) bool { return strings.Contains(c, want) }) {
			t.Errorf("%q: status %d %s, no %q in %q", query, rec.Code, rec.Body, want, sent)
		}
	}
}
