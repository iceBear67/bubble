package sshd

import (
	"bubble/daemon"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/werbenhu/eventbus"
	"golang.org/x/crypto/ssh"
)

func generateTestKeypair(t *testing.T) (ssh.Signer, ssh.PublicKey, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("create ssh signer: %v", err)
	}
	pub := signer.PublicKey()
	authorized := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
	return signer, pub, authorized
}

type testConnMetadata struct {
	user string
}

func (m testConnMetadata) User() string          { return m.user }
func (m testConnMetadata) SessionID() []byte     { return []byte("test-session") }
func (m testConnMetadata) ClientVersion() []byte { return []byte("SSH-2.0-test") }
func (m testConnMetadata) ServerVersion() []byte { return []byte("SSH-2.0-bubble") }
func (m testConnMetadata) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
}
func (m testConnMetadata) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2333}
}

func TestSetupSSHConfigAuthBypassTUI(t *testing.T) {
	hostSigner, _, _ := generateTestKeypair(t)
	normalSigner, normalPub, normalAuth := generateTestKeypair(t)
	bypassSigner, bypassPub, bypassAuth := generateTestKeypair(t)
	multiOptSigner, multiOptPub, multiOptAuth := generateTestKeypair(t)
	unknownSigner, unknownPub, _ := generateTestKeypair(t)
	_, _, _ = normalSigner, bypassSigner, multiOptSigner
	_ = unknownSigner

	t.Run("remote auth server protocol", func(t *testing.T) {
		var (
			mu       sync.Mutex
			status   int
			respBody string
		)
		authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Key  string `json:"key"`
				User string `json:"user"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			s, body := status, respBody
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(s)
			_, _ = w.Write([]byte(body))
		}))
		defer authSrv.Close()

		sshCfg := setupSSHConfig(hostSigner, &daemon.Config{
			AuthServer: authSrv.URL,
		})
		meta := testConnMetadata{user: "dev"}

		cases := []struct {
			name          string
			status        int
			body          string
			wantErr       bool
			wantUser      string
			wantBypassTUI bool
		}{
			{
				name:          "legacy response without bypass_tui defaults to false",
				status:        http.StatusOK,
				body:          `{"user":"alice"}`,
				wantUser:      "alice",
				wantBypassTUI: false,
			},
			{
				name:          "bypass_tui true sets extension",
				status:        http.StatusOK,
				body:          `{"user":"bot","bypass_tui":true}`,
				wantUser:      "bot",
				wantBypassTUI: true,
			},
			{
				name:          "bypass_tui false omits extension",
				status:        http.StatusOK,
				body:          `{"user":"alice","bypass_tui":false}`,
				wantUser:      "alice",
				wantBypassTUI: false,
			},
			{
				name:    "empty user with bypass_tui true is rejected",
				status:  http.StatusOK,
				body:    `{"user":"","bypass_tui":true}`,
				wantErr: true,
			},
			{
				name:    "invalid bypass_tui type fails fast",
				status:  http.StatusOK,
				body:    `{"user":"bot","bypass_tui":"true"}`,
				wantErr: true,
			},
			{
				name:    "non-200 response is rejected",
				status:  http.StatusUnauthorized,
				body:    `unauthorized`,
				wantErr: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				mu.Lock()
				status = tc.status
				respBody = tc.body
				mu.Unlock()

				perm, err := sshCfg.PublicKeyCallback(meta, normalPub)
				if tc.wantErr {
					if err == nil {
						t.Fatalf("expected error, got perm=%+v", perm)
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got := perm.Extensions[permExtUser]; got != tc.wantUser {
					t.Fatalf("user extension = %q, want %q", got, tc.wantUser)
				}
				gotBypass := perm.Extensions[permExtBypassTUI] == "true"
				if gotBypass != tc.wantBypassTUI {
					t.Fatalf("bypass_tui = %v (raw=%q), want %v", gotBypass, perm.Extensions[permExtBypassTUI], tc.wantBypassTUI)
				}
			})
		}
	})

	t.Run("local keys authorized_keys options and precedence", func(t *testing.T) {
		authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"user":"remote-user","bypass_tui":false}`))
		}))
		defer authSrv.Close()

		sshCfg := setupSSHConfig(hostSigner, &daemon.Config{
			AuthServer: authSrv.URL,
			Keys: map[string][]string{
				"alice": {
					normalAuth,
					"bypass-tui " + bypassAuth,
					"no-port-forwarding,bypass-tui " + multiOptAuth,
				},
			},
		})
		meta := testConnMetadata{user: "dev"}

		perm, err := sshCfg.PublicKeyCallback(meta, normalPub)
		if err != nil {
			t.Fatalf("normal local key failed: %v", err)
		}
		if perm.Extensions[permExtUser] != "alice" || perm.Extensions[permExtBypassTUI] == "true" {
			t.Fatalf("unexpected normal key perm: %+v", perm.Extensions)
		}

		// Local key with bypass-tui must take precedence over remote auth server returning bypass_tui=false.
		perm, err = sshCfg.PublicKeyCallback(meta, bypassPub)
		if err != nil {
			t.Fatalf("bypass local key failed: %v", err)
		}
		if perm.Extensions[permExtUser] != "alice" || perm.Extensions[permExtBypassTUI] != "true" {
			t.Fatalf("unexpected bypass key perm: %+v", perm.Extensions)
		}

		perm, err = sshCfg.PublicKeyCallback(meta, multiOptPub)
		if err != nil {
			t.Fatalf("multi-option local key failed: %v", err)
		}
		if perm.Extensions[permExtUser] != "alice" || perm.Extensions[permExtBypassTUI] != "true" {
			t.Fatalf("unexpected multi-option key perm: %+v", perm.Extensions)
		}

		// Key not in local config falls through to remote auth server.
		perm, err = sshCfg.PublicKeyCallback(meta, unknownPub)
		if err != nil {
			t.Fatalf("remote fallback key failed: %v", err)
		}
		if perm.Extensions[permExtUser] != "remote-user" || perm.Extensions[permExtBypassTUI] == "true" {
			t.Fatalf("unexpected remote fallback perm: %+v", perm.Extensions)
		}
	})
}

type mockDockerState struct {
	mu                 sync.Mutex
	containers         []container.Summary
	listCalls          int
	createCalls        int
	createdNames       []string
	createdLabels      []map[string]string
	startCalls         []string
	networkDisconnects int
	execCmds           [][]string
	execOutput         string
}

func newMockDockerServer(t *testing.T, state *mockDockerState) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		// Strip Docker API version prefix like /v1.45.
		if strings.HasPrefix(path, "/v") {
			if idx := strings.Index(path[1:], "/"); idx >= 0 {
				path = path[1+idx:]
			}
		}

		switch {
		case r.Method == http.MethodGet && path == "/_ping":
			w.Header().Set("API-Version", "1.45")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("OK"))

		case r.Method == http.MethodGet && path == "/containers/json":
			state.mu.Lock()
			state.listCalls++
			list := append([]container.Summary(nil), state.containers...)
			state.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(list)

		case r.Method == http.MethodPost && path == "/containers/create":
			var body struct {
				Labels map[string]string `json:"Labels"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			name := r.URL.Query().Get("name")

			state.mu.Lock()
			state.createCalls++
			id := fmt.Sprintf("created-cid-%d", state.createCalls)
			state.createdNames = append(state.createdNames, name)
			state.createdLabels = append(state.createdLabels, body.Labels)
			state.containers = append(state.containers, container.Summary{
				ID:     id,
				Names:  []string{"/" + name},
				Status: "Created",
				Labels: body.Labels,
			})
			state.mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Warnings": []string{}})

		case r.Method == http.MethodPost && strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/start"):
			id := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/start")
			state.mu.Lock()
			state.startCalls = append(state.startCalls, id)
			for i := range state.containers {
				if state.containers[i].ID == id {
					state.containers[i].Status = "Up 1 second"
				}
			}
			state.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPost && strings.HasPrefix(path, "/networks/") && strings.HasSuffix(path, "/disconnect"):
			state.mu.Lock()
			state.networkDisconnects++
			state.mu.Unlock()
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPost && strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/exec"):
			var body struct {
				Cmd []string `json:"Cmd"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			state.mu.Lock()
			state.execCmds = append(state.execCmds, body.Cmd)
			state.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": "exec-1"})

		case r.Method == http.MethodPost && strings.HasPrefix(path, "/exec/") && strings.HasSuffix(path, "/start"):
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "hijack unsupported", http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			state.mu.Lock()
			out := state.execOutput
			state.mu.Unlock()
			_, _ = rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			_, _ = rw.WriteString(out)
			_ = rw.Flush()
			_ = conn.Close()

		case r.Method == http.MethodPost && strings.HasPrefix(path, "/exec/") && strings.HasSuffix(path, "/resize"):
			w.WriteHeader(http.StatusOK)

		default:
			http.Error(w, "unexpected docker request: "+r.Method+" "+path, http.StatusNotFound)
		}
	}))
}

func makePtyReqPayload(term string, width, height uint32) []byte {
	buf := make([]byte, 4+len(term)+16+4)
	binary.BigEndian.PutUint32(buf[0:4], uint32(len(term)))
	copy(buf[4:4+len(term)], term)
	off := 4 + len(term)
	binary.BigEndian.PutUint32(buf[off:off+4], width)
	binary.BigEndian.PutUint32(buf[off+4:off+8], height)
	binary.BigEndian.PutUint32(buf[off+8:off+12], 0)
	binary.BigEndian.PutUint32(buf[off+12:off+16], 0)
	binary.BigEndian.PutUint32(buf[off+16:off+20], 0)
	return buf
}

func runTestSSHSession(
	t *testing.T,
	sctx *SshServerContext,
	sshUser string,
	clientSigner ssh.Signer,
	drive func(ch ssh.Channel),
) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	defer ln.Close()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		serverNetConn, err := ln.Accept()
		if err != nil {
			return
		}
		ctx, cancel := context.WithCancel(sctx.context)
		connCtx := &SshConnContext{
			ServerContext: sctx,
			context:       ctx,
			cancel:        cancel,
			EventBus:      eventbus.New(),
		}
		connCtx.handleConnection(serverNetConn, sctx.serverConfig)
	}()

	clientCfg := &ssh.ClientConfig{
		User:            sshUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	}
	sshClient, err := ssh.Dial("tcp", ln.Addr().String(), clientCfg)
	if err != nil {
		t.Fatalf("ssh client dial failed: %v", err)
	}
	defer sshClient.Close()

	ch, _, err := sshClient.OpenChannel("session", nil)
	if err != nil {
		t.Fatalf("open session channel failed: %v", err)
	}

	drive(ch)
	_ = ch.Close()
	_ = sshClient.Close()

	select {
	case <-serverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server handleConnection to return")
	}
}

func TestHandleConnectionBypassTUIGetOrCreate(t *testing.T) {
	hostSigner, _, _ := generateTestKeypair(t)
	bypassSigner, bypassPub, _ := generateTestKeypair(t)
	normalSigner, normalPub, _ := generateTestKeypair(t)

	bypassB64 := base64.StdEncoding.EncodeToString(bypassPub.Marshal())
	normalB64 := base64.StdEncoding.EncodeToString(normalPub.Marshal())

	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Key  string `json:"key"`
			User string `json:"user"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Key {
		case bypassB64:
			_, _ = w.Write([]byte(`{"user":"bot","bypass_tui":true}`))
		case normalB64:
			_, _ = w.Write([]byte(`{"user":"alice"}`))
		default:
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}
	}))
	defer authSrv.Close()

	newServerCtx := func(t *testing.T, state *mockDockerState) *SshServerContext {
		t.Helper()
		dockerSrv := newMockDockerServer(t, state)
		t.Cleanup(dockerSrv.Close)

		dockerClient, err := client.NewClientWithOpts(
			client.WithHost(strings.Replace(dockerSrv.URL, "http://", "tcp://", 1)),
			client.WithHTTPClient(dockerSrv.Client()),
			client.WithVersion("1.45"),
		)
		if err != nil {
			t.Fatalf("create docker client: %v", err)
		}
		t.Cleanup(func() { _ = dockerClient.Close() })

		appCfg := &daemon.Config{
			AuthServer: authSrv.URL,
			Templates: map[string]daemon.ContainerConfig{
				".*": {
					Image: "debian:12",
					Exec:  []string{"/bin/sh"},
					Cmd:   []string{"/bin/sh"},
				},
			},
		}
		parentCtx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		sctx := &SshServerContext{
			DockerClient: dockerClient,
			AppConfig:    appCfg,
			EventBus:     eventbus.New(),
			cancel:       cancel,
			context:      parentCtx,
			wg:           &sync.WaitGroup{},
			serverConfig: setupSSHConfig(hostSigner, appCfg),
		}
		return sctx
	}

	t.Run("bypass key creates missing container directly without TUI or PTY", func(t *testing.T) {
		state := &mockDockerState{execOutput: "hello-from-new-container\n"}
		sctx := newServerCtx(t, state)

		var gotOutput string
		runTestSSHSession(t, sctx, "work", bypassSigner, func(ch ssh.Channel) {
			payload := ssh.Marshal(struct{ Command string }{Command: "echo hi"})
			if _, err := ch.SendRequest("exec", false, payload); err != nil {
				t.Fatalf("send exec request: %v", err)
			}
			data, _ := io.ReadAll(ch)
			gotOutput = string(data)
		})

		if gotOutput != "hello-from-new-container\n" {
			t.Fatalf("exec output = %q, want %q", gotOutput, "hello-from-new-container\n")
		}
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.createCalls != 1 {
			t.Fatalf("createCalls = %d, want 1", state.createCalls)
		}
		// Only PrepareContainer should check ContainerExists; no extra pre-check before initMenu.
		if state.listCalls != 1 {
			t.Fatalf("listCalls = %d, want 1", state.listCalls)
		}
		if len(state.createdNames) != 1 || state.createdNames[0] != "bot-work-1" {
			t.Fatalf("createdNames = %v, want [bot-work-1]", state.createdNames)
		}
		if state.createdLabels[0]["bubble_user"] != "work" || state.createdLabels[0]["bubble_acl_user"] != "bot" {
			t.Fatalf("createdLabels = %v", state.createdLabels[0])
		}
		if len(state.startCalls) != 1 || state.startCalls[0] != "created-cid-1" {
			t.Fatalf("startCalls = %v, want [created-cid-1]", state.startCalls)
		}
		if len(state.execCmds) != 1 || strings.Join(state.execCmds[0], " ") != "echo hi" {
			t.Fatalf("execCmds = %v, want [[echo hi]]", state.execCmds)
		}
	})

	t.Run("bypass key reuses existing running container", func(t *testing.T) {
		state := &mockDockerState{
			containers: []container.Summary{
				{
					ID:     "existing-running-id",
					Names:  []string{"/bot-work-1"},
					Status: "Up 5 minutes",
				},
			},
			execOutput: "hello-existing\n",
		}
		sctx := newServerCtx(t, state)

		var gotOutput string
		runTestSSHSession(t, sctx, "work", bypassSigner, func(ch ssh.Channel) {
			payload := ssh.Marshal(struct{ Command string }{Command: "id"})
			if _, err := ch.SendRequest("exec", false, payload); err != nil {
				t.Fatalf("send exec request: %v", err)
			}
			data, _ := io.ReadAll(ch)
			gotOutput = string(data)
		})

		if gotOutput != "hello-existing\n" {
			t.Fatalf("exec output = %q, want %q", gotOutput, "hello-existing\n")
		}
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.createCalls != 0 {
			t.Fatalf("createCalls = %d, want 0", state.createCalls)
		}
		if len(state.startCalls) != 0 {
			t.Fatalf("startCalls = %v, want empty", state.startCalls)
		}
	})

	t.Run("bypass key starts existing exited container", func(t *testing.T) {
		state := &mockDockerState{
			containers: []container.Summary{
				{
					ID:     "existing-exited-id",
					Names:  []string{"/bot-work-1"},
					Status: "Exited (0) 2 minutes ago",
				},
			},
			execOutput: "hello-restarted\n",
		}
		sctx := newServerCtx(t, state)

		var gotOutput string
		runTestSSHSession(t, sctx, "work", bypassSigner, func(ch ssh.Channel) {
			payload := ssh.Marshal(struct{ Command string }{Command: "uptime"})
			if _, err := ch.SendRequest("exec", false, payload); err != nil {
				t.Fatalf("send exec request: %v", err)
			}
			data, _ := io.ReadAll(ch)
			gotOutput = string(data)
		})

		if gotOutput != "hello-restarted\n" {
			t.Fatalf("exec output = %q, want %q", gotOutput, "hello-restarted\n")
		}
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.createCalls != 0 {
			t.Fatalf("createCalls = %d, want 0", state.createCalls)
		}
		if len(state.startCalls) != 1 || state.startCalls[0] != "existing-exited-id" {
			t.Fatalf("startCalls = %v, want [existing-exited-id]", state.startCalls)
		}
	})

	t.Run("normal key still enters TUI gate when container does not exist", func(t *testing.T) {
		state := &mockDockerState{execOutput: "should-not-run\n"}
		sctx := newServerCtx(t, state)

		runTestSSHSession(t, sctx, "work", normalSigner, func(ch ssh.Channel) {
			// Sending a pty-req with an unknown terminfo causes initMenu to fail cleanly without creating any container.
			_, _ = ch.SendRequest("pty-req", false, makePtyReqPayload("nonexistent-term-for-test", 80, 24))
			_, _ = io.ReadAll(ch)
		})

		state.mu.Lock()
		defer state.mu.Unlock()
		if state.createCalls != 0 {
			t.Fatalf("normal key bypassed TUI and created container (createCalls=%d)", state.createCalls)
		}
		if state.listCalls != 1 {
			t.Fatalf("listCalls = %d, want 1", state.listCalls)
		}
	})

	t.Run("normal key skips TUI when container already exists", func(t *testing.T) {
		state := &mockDockerState{
			containers: []container.Summary{
				{
					ID:     "alice-existing-id",
					Names:  []string{"/alice-work-1"},
					Status: "Up 1 minute",
				},
			},
			execOutput: "alice-ok\n",
		}
		sctx := newServerCtx(t, state)

		var gotOutput string
		runTestSSHSession(t, sctx, "work", normalSigner, func(ch ssh.Channel) {
			payload := ssh.Marshal(struct{ Command string }{Command: "whoami"})
			if _, err := ch.SendRequest("exec", false, payload); err != nil {
				t.Fatalf("send exec request: %v", err)
			}
			data, _ := io.ReadAll(ch)
			gotOutput = string(data)
		})

		if gotOutput != "alice-ok\n" {
			t.Fatalf("exec output = %q, want %q", gotOutput, "alice-ok\n")
		}
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.createCalls != 0 {
			t.Fatalf("createCalls = %d, want 0", state.createCalls)
		}
	})
}
