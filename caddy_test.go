// Copyright 2015 Light Code Labs, LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package caddy

import (
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"reflect"
	"sync"
	"testing"

	"github.com/coredns/caddy/caddyfile"
)

/*
// TODO
func TestCaddyStartStop(t *testing.T) {
	caddyfile := "localhost:1984"

	for i := 0; i < 2; i++ {
		_, err := Start(CaddyfileInput{Contents: []byte(caddyfile)})
		if err != nil {
			t.Fatalf("Error starting, iteration %d: %v", i, err)
		}

		client := http.Client{
			Timeout: time.Duration(2 * time.Second),
		}
		resp, err := client.Get("http://localhost:1984")
		if err != nil {
			t.Fatalf("Expected GET request to succeed (iteration %d), but it failed: %v", i, err)
		}
		resp.Body.Close()

		err = Stop()
		if err != nil {
			t.Fatalf("Error stopping, iteration %d: %v", i, err)
		}
	}
}
*/

// CallbackTestContext implements Context interface
type CallbackTestContext struct {
	// If MakeServersFail is set to true then MakeServers returns an error
	MakeServersFail bool
}

func (h *CallbackTestContext) InspectServerBlocks(name string, sblock []caddyfile.ServerBlock) ([]caddyfile.ServerBlock, error) {
	return sblock, nil
}
func (h *CallbackTestContext) MakeServers() ([]Server, error) {
	if h.MakeServersFail {
		return make([]Server, 0), fmt.Errorf("MakeServers failed")
	}
	return make([]Server, 0), nil
}

func TestCaddyRestartCallbacks(t *testing.T) {
	for i, test := range []struct {
		restartFail   bool
		expectedCalls []string
	}{
		{false, []string{"OnRestart", "OnShutdown"}},
		{true, []string{"OnRestart", "OnRestartFailed"}},
	} {
		serverName := fmt.Sprintf("%v", i)
		// RegisterServerType to make successful restart possible
		RegisterServerType(serverName, ServerType{
			Directives: func() []string { return []string{} },
			// If MakeServersFail is true then the restart will fail due to context failure
			NewContext: func(inst *Instance) Context { return &CallbackTestContext{MakeServersFail: test.restartFail} },
		})
		c := NewTestController(serverName, "")
		c.instance = &Instance{
			serverType: serverName,
			wg:         new(sync.WaitGroup),
		}

		// Register callbacks which save the calls order
		calls := make([]string, 0)
		c.OnRestart(func() error {
			calls = append(calls, "OnRestart")
			return nil
		})
		c.OnRestartFailed(func() error {
			calls = append(calls, "OnRestartFailed")
			return nil
		})
		c.OnShutdown(func() error {
			calls = append(calls, "OnShutdown")
			return nil
		})

		_, err := c.instance.Restart(CaddyfileInput{Contents: []byte(""), ServerTypeName: serverName})
		if err != nil {
			log.Printf("[ERROR] Restart failed: %v", err)
		}

		if !reflect.DeepEqual(calls, test.expectedCalls) {
			t.Errorf("Test %d: Callbacks expected: %v, got: %v", i, test.expectedCalls, calls)
		}

		err = c.instance.Stop()
		if err != nil {
			log.Printf("[ERROR] Stop failed: %v", err)
		}

		c.instance.Wait()
	}

}

type startupSocket struct {
	net.Listener
	net.PacketConn
	closes int
	file   *os.File
}

func (s *startupSocket) Close() error            { s.closes++; return nil }
func (s *startupSocket) File() (*os.File, error) { return s.file, nil }

type startupServer struct {
	ln        net.Listener
	pc        net.PacketConn
	packetErr error
}

func (s startupServer) Listen() (net.Listener, error)           { return s.ln, nil }
func (s startupServer) ListenPacket() (net.PacketConn, error)   { return s.pc, s.packetErr }
func (startupServer) Serve(net.Listener) error                  { return nil }
func (startupServer) ServePacket(net.PacketConn) error          { return nil }
func (startupServer) Address() string                           { return "test" }
func (startupServer) Stop() error                               { return nil }
func (startupServer) WrapListener(ln net.Listener) net.Listener { return struct{ net.Listener }{ln} }

func TestStartServersRollsBackListeners(t *testing.T) {
	var firstTCP, firstUDP, secondTCP, saved startupSocket
	inst := &Instance{wg: new(sync.WaitGroup)}
	inst.SaveServer(startupServer{}, &saved)
	err := startServers([]Server{
		startupServer{ln: &firstTCP, pc: &firstUDP},
		startupServer{ln: &secondTCP, packetErr: errors.New("packet setup failed")},
	}, inst, nil)
	if err == nil {
		t.Fatal("expected listener setup to fail")
	}
	if firstTCP.closes != 1 || firstUDP.closes != 1 || secondTCP.closes != 1 {
		t.Errorf("close counts: first TCP=%d UDP=%d, second TCP=%d; want one each", firstTCP.closes, firstUDP.closes, secondTCP.closes)
	}
	if saved.closes != 0 || len(inst.Servers()) != 1 || inst.Servers()[0].listener != &saved {
		t.Errorf("failed startup changed saved listeners: %d closed, %d registered", saved.closes, len(inst.Servers()))
	}
}

func TestStartServersHandsOffFreshListenersOnRestart(t *testing.T) {
	mu.Lock()
	previous := isUpgrade
	isUpgrade = true
	mu.Unlock()
	defer func() {
		mu.Lock()
		isUpgrade = previous
		mu.Unlock()
	}()

	tcp, udp := new(startupSocket), new(startupSocket)
	inst := &Instance{wg: new(sync.WaitGroup)}
	// No listeners to reuse for this address on the in-process restart.
	if err := startServers([]Server{startupServer{ln: tcp, pc: udp}}, inst, map[string][]restartTriple{}); err != nil {
		t.Fatal(err)
	}
	inst.Wait()
	if len(inst.Servers()) != 1 || inst.Servers()[0].listener != tcp || inst.Servers()[0].packet != udp {
		t.Fatal("restart did not hand off the newly opened listener pair")
	}
	if tcp.closes != 0 || udp.closes != 0 {
		t.Errorf("closed listeners on successful startup: TCP=%d UDP=%d", tcp.closes, udp.closes)
	}
}

func TestStartServersClosesUnusableFileCopy(t *testing.T) {
	for _, network := range []string{"tcp", "udp"} {
		t.Run(network, func(t *testing.T) {
			// A pipe cannot be converted to a network listener or packet connection.
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()

			original := &startupSocket{file: r}
			var triple restartTriple
			if network == "tcp" {
				triple.listener = original
			} else {
				triple.packet = original
			}
			server := startupServer{}
			fds := map[string][]restartTriple{server.Address(): {triple}}
			if err := startServers([]Server{server}, &Instance{wg: new(sync.WaitGroup)}, fds); err == nil {
				t.Fatal("expected descriptor conversion to fail")
			}
			if err := r.Close(); !errors.Is(err, os.ErrClosed) {
				t.Errorf("closing file copy after conversion failure: got %v, want os.ErrClosed", err)
			}
			if original.closes != 0 {
				t.Errorf("closed the old instance's %s socket", network)
			}
		})
	}
}

func TestIsLoopback(t *testing.T) {
	for i, test := range []struct {
		input  string
		expect bool
	}{
		{"example.com", false},
		{"localhost", true},
		{"localhost:1234", true},
		{"localhost:", true},
		{"127.0.0.1", true},
		{"127.0.0.1:443", true},
		{"127.0.1.5", true},
		{"10.0.0.5", false},
		{"12.7.0.1", false},
		{"[::1]", true},
		{"[::1]:1234", true},
		{"::1", true},
		{"::", false},
		{"[::]", false},
		{"local", false},
	} {
		if got, want := IsLoopback(test.input), test.expect; got != want {
			t.Errorf("Test %d (%s): expected %v but was %v", i, test.input, want, got)
		}
	}
}

func TestIsInternal(t *testing.T) {
	for i, test := range []struct {
		input  string
		expect bool
	}{
		{"9.255.255.255", false},
		{"10.0.0.0", true},
		{"10.0.0.1", true},
		{"10.255.255.254", true},
		{"10.255.255.255", true},
		{"11.0.0.0", false},
		{"10.0.0.5:1234", true},
		{"11.0.0.5:1234", false},

		{"172.15.255.255", false},
		{"172.16.0.0", true},
		{"172.16.0.1", true},
		{"172.31.255.254", true},
		{"172.31.255.255", true},
		{"172.32.0.0", false},
		{"172.16.0.1:1234", true},

		{"192.167.255.255", false},
		{"192.168.0.0", true},
		{"192.168.0.1", true},
		{"192.168.255.254", true},
		{"192.168.255.255", true},
		{"192.169.0.0", false},
		{"192.168.0.1:1234", true},

		{"fbff:ffff:ffff:ffff:ffff:ffff:ffff:ffff", false},
		{"fc00::", true},
		{"fc00::1", true},
		{"[fc00::1]", true},
		{"[fc00::1]:8888", true},
		{"fdff:ffff:ffff:ffff:ffff:ffff:ffff:fffe", true},
		{"fdff:ffff:ffff:ffff:ffff:ffff:ffff:ffff", true},
		{"fe00::", false},
		{"fd12:3456:789a:1::1:1234", true},

		{"example.com", false},
		{"localhost", false},
		{"localhost:1234", false},
		{"localhost:", false},
		{"127.0.0.1", false},
		{"127.0.0.1:443", false},
		{"127.0.1.5", false},
		{"12.7.0.1", false},
		{"[::1]", false},
		{"[::1]:1234", false},
		{"::1", false},
		{"::", false},
		{"[::]", false},
		{"local", false},
	} {
		if got, want := IsInternal(test.input), test.expect; got != want {
			t.Errorf("Test %d (%s): expected %v but was %v", i, test.input, want, got)
		}
	}
}
