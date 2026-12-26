package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func generateTestPubKey(t *testing.T) (ssh.PublicKey, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("create signer: %v", err)
	}
	pub := signer.PublicKey()
	return pub, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
}

func TestLoadUsersAndMatchKeyBypassTUI(t *testing.T) {
	normalPub, normalLine := generateTestPubKey(t)
	bypassPub, bypassLine := generateTestPubKey(t)
	multiOptPub, multiOptLine := generateTestPubKey(t)
	unknownPub, _ := generateTestPubKey(t)

	dir := t.TempDir()
	keyFileContent := strings.Join([]string{
		"# user keys",
		"",
		normalLine + " laptop",
		"bypass-tui " + bypassLine + " ci-bot",
		"restrict,bypass-tui " + multiOptLine + " automation",
	}, "\n")
	if err := os.WriteFile(filepath.Join(dir, "alice.key"), []byte(keyFileContent), 0600); err != nil {
		t.Fatalf("write alice.key: %v", err)
	}

	users, err := loadUsers(dir)
	if err != nil {
		t.Fatalf("loadUsers failed: %v", err)
	}
	if len(users["alice"]) != 3 {
		t.Fatalf("expected 3 keys for alice, got %d", len(users["alice"]))
	}

	if user, bypass, ok := matchKey(users, normalPub); !ok || user != "alice" || bypass {
		t.Fatalf("normalPub match = (%q, %v, %v), want (alice, false, true)", user, bypass, ok)
	}
	if user, bypass, ok := matchKey(users, bypassPub); !ok || user != "alice" || !bypass {
		t.Fatalf("bypassPub match = (%q, %v, %v), want (alice, true, true)", user, bypass, ok)
	}
	if user, bypass, ok := matchKey(users, multiOptPub); !ok || user != "alice" || !bypass {
		t.Fatalf("multiOptPub match = (%q, %v, %v), want (alice, true, true)", user, bypass, ok)
	}
	if user, bypass, ok := matchKey(users, unknownPub); ok || user != "" || bypass {
		t.Fatalf("unknownPub match = (%q, %v, %v), want (\"\", false, false)", user, bypass, ok)
	}
}

func TestAuthServerHTTPBypassTUI(t *testing.T) {
	normalPub, normalLine := generateTestPubKey(t)
	bypassPub, bypassLine := generateTestPubKey(t)
	unknownPub, _ := generateTestPubKey(t)

	rootDir := t.TempDir()
	content := fmt.Sprintf("%s\nbypass-tui %s\n", normalLine, bypassLine)
	if err := os.WriteFile(filepath.Join(rootDir, "alice.key"), []byte(content), 0600); err != nil {
		t.Fatalf("write alice.key: %v", err)
	}

	binPath := filepath.Join(t.TempDir(), "auth_server")
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build auth_server failed: %v\n%s", err, string(out))
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	cmd := exec.Command(binPath, "-root", rootDir, "-addr", addr)
	var serverLogs bytes.Buffer
	cmd.Stdout = &serverLogs
	cmd.Stderr = &serverLogs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start auth_server: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	// Wait for server to start accepting TCP connections.
	ready := false
	for i := 0; i < 50; i++ {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			ready = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("auth_server failed to listen on %s\nlogs:\n%s", addr, serverLogs.String())
	}

	postAuth := func(pub ssh.PublicKey) (*http.Response, map[string]any) {
		t.Helper()
		payload, _ := json.Marshal(map[string]string{
			"key":  base64.StdEncoding.EncodeToString(pub.Marshal()),
			"user": "dev",
		})
		resp, err := http.Post("http://"+addr+"/", "application/json", bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("POST auth_server: %v", err)
		}
		defer resp.Body.Close()
		var parsed map[string]any
		if resp.StatusCode == http.StatusOK {
			if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
				t.Fatalf("decode response JSON: %v", err)
			}
		}
		return resp, parsed
	}

	resp, body := postAuth(normalPub)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("normal key status = %d, want 200", resp.StatusCode)
	}
	if body["user"] != "alice" {
		t.Fatalf("normal key user = %v, want alice", body["user"])
	}
	if _, present := body["bypass_tui"]; present {
		t.Fatalf("normal key should omit bypass_tui, got %+v", body)
	}

	resp, body = postAuth(bypassPub)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bypass key status = %d, want 200", resp.StatusCode)
	}
	if body["user"] != "alice" || body["bypass_tui"] != true {
		t.Fatalf("bypass key body = %+v, want user=alice bypass_tui=true", body)
	}

	resp, _ = postAuth(unknownPub)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unknown key status = %d, want 401", resp.StatusCode)
	}
}
