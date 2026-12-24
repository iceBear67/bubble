package sshd

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"bubble/daemon"

	"github.com/werbenhu/eventbus"
	"golang.org/x/crypto/ssh"
)

func TestCollectInitialRequests(t *testing.T) {
	ptyPayload := makePtyPayload("xterm-256color", 120, 40, 0, 0)
	cases := []struct {
		name            string
		reqs            []*ssh.Request
		wantInteractive bool
		wantOK          bool
		wantTypes       []string
	}{
		{
			name:            "interactive client with env before pty-req",
			reqs:            []*ssh.Request{{Type: "env"}, {Type: "pty-req", Payload: ptyPayload}, {Type: "shell"}},
			wantInteractive: true,
			wantOK:          true,
			wantTypes:       []string{"env", "pty-req"},
		},
		{
			name:            "non-interactive shell with env prefix",
			reqs:            []*ssh.Request{{Type: "env"}, {Type: "shell"}, {Type: "window-change"}},
			wantInteractive: false,
			wantOK:          true,
			wantTypes:       []string{"env", "shell"},
		},
		{
			name:            "non-interactive exec",
			reqs:            []*ssh.Request{{Type: "exec"}},
			wantInteractive: false,
			wantOK:          true,
			wantTypes:       []string{"exec"},
		},
		{
			name:            "non-interactive subsystem",
			reqs:            []*ssh.Request{{Type: "subsystem"}},
			wantInteractive: false,
			wantOK:          true,
			wantTypes:       []string{"subsystem"},
		},
		{
			name:            "closed before session request",
			reqs:            nil,
			wantInteractive: false,
			wantOK:          false,
			wantTypes:       nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reqs := make(chan *ssh.Request, len(tc.reqs)+1)
			for _, req := range tc.reqs {
				reqs <- req
			}
			close(reqs)
			buffered, interactive, ok := collectInitialRequests(reqs)
			if interactive != tc.wantInteractive || ok != tc.wantOK {
				t.Fatalf("collectInitialRequests() = (interactive=%v, ok=%v), want (interactive=%v, ok=%v)", interactive, ok, tc.wantInteractive, tc.wantOK)
			}
			if len(buffered) != len(tc.wantTypes) {
				t.Fatalf("buffered %d requests, want %d", len(buffered), len(tc.wantTypes))
			}
			for i, typ := range tc.wantTypes {
				if buffered[i].Type != typ {
					t.Fatalf("buffered[%d].Type = %q, want %q", i, buffered[i].Type, typ)
				}
			}
		})
	}
}

func TestFeedRequestsPreservesBufferedOrder(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	connCtx := &SshConnContext{context: ctx, cancel: cancel}
	initial := []*ssh.Request{{Type: "env"}, {Type: "shell"}}
	rest := make(chan *ssh.Request, 2)
	rest <- &ssh.Request{Type: "exec"}
	rest <- &ssh.Request{Type: "window-change"}
	close(rest)
	out := make(chan *ssh.Request, 8)
	go connCtx.feedRequests(out, initial, rest)

	var got []string
	for req := range out {
		got = append(got, req.Type)
		if len(got) == 4 {
			break
		}
	}
	want := []string{"env", "shell", "exec", "window-change"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("replayed order = %v, want %v", got, want)
		}
	}
}

func TestHandleRequestsNonInteractiveShellAndExecStartExecEvents(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus := eventbus.New()
	connCtx := &SshConnContext{EventBus: bus, context: ctx, cancel: cancel}
	events := make(chan *daemon.ServerEvent, 4)
	if err := bus.Subscribe(ClientExecEvent, func(_ string, ev *daemon.ServerEvent) {
		events <- ev
	}); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	reqs := make(chan *ssh.Request, 2)
	reqs <- &ssh.Request{Type: "shell"}
	payload := make([]byte, 4+len("echo hi"))
	binary.BigEndian.PutUint32(payload[:4], uint32(len("echo hi")))
	copy(payload[4:], "echo hi")
	reqs <- &ssh.Request{Type: "exec", Payload: payload}
	close(reqs)

	connCtx.handleRequests(reqs)

	readEvent := func() (bool, []string) {
		select {
		case ev := <-events:
			return ExecEvent(ev)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for ClientExecEvent")
			return false, nil
		}
	}
	silent, cmd := readEvent()
	if !silent || cmd != nil {
		t.Fatalf("shell exec event = (silent=%v, cmd=%v), want (true, nil)", silent, cmd)
	}
	silent, cmd = readEvent()
	if !silent || len(cmd) != 2 || cmd[0] != "echo" || cmd[1] != "hi" {
		t.Fatalf("exec event = (silent=%v, cmd=%v), want (true, [echo hi])", silent, cmd)
	}
}

func TestParsePtyRequest(t *testing.T) {
	term, ws, dims, err := parsePtyRequest(makePtyPayload("xterm-256color", 120, 40, 800, 600))
	if err != nil {
		t.Fatalf("parsePtyRequest: %v", err)
	}
	if term != "xterm-256color" || ws.Width != 120 || ws.Height != 40 || ws.PixelWidth != 800 || ws.PixelHeight != 600 {
		t.Fatalf("parsed term=%q ws=%+v", term, ws)
	}
	if len(dims) != 8 || binary.BigEndian.Uint32(dims[:4]) != 120 || binary.BigEndian.Uint32(dims[4:]) != 40 {
		t.Fatalf("dims = %v", dims)
	}
	if _, _, _, err := parsePtyRequest([]byte{0, 0}); err == nil {
		t.Fatal("expected short payload error")
	}
}

func makePtyPayload(term string, width, height, pixelWidth, pixelHeight uint32) []byte {
	payload := make([]byte, 4+len(term)+16+4)
	binary.BigEndian.PutUint32(payload[:4], uint32(len(term)))
	copy(payload[4:], term)
	off := 4 + len(term)
	binary.BigEndian.PutUint32(payload[off:off+4], width)
	binary.BigEndian.PutUint32(payload[off+4:off+8], height)
	binary.BigEndian.PutUint32(payload[off+8:off+12], pixelWidth)
	binary.BigEndian.PutUint32(payload[off+12:off+16], pixelHeight)
	return payload
}

func TestPtyBrokenPipeWithoutExecDoesNotPanic(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus := eventbus.New()
	connCtx := &SshConnContext{EventBus: bus, context: ctx, cancel: cancel, User: "test"}
	ptys := &PtySession{connCtx: connCtx, containerId: "container"}
	if err := ptys.onPtyEvent(NewBrokenPipeEvent("exec-1"), &daemon.ContainerConfig{}); err != nil {
		t.Fatalf("unexpected error for stale broken pipe event: %v", err)
	}
	last := "exec-2"
	ptys.lastExecId = &last
	if err := ptys.onPtyEvent(NewBrokenPipeEvent("exec-2"), &daemon.ContainerConfig{}); err == nil {
		t.Fatal("expected error for current exec broken pipe")
	}
}

func TestHandleSubsystemRequestValidation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus := eventbus.New()
	connCtx := &SshConnContext{EventBus: bus, context: ctx, cancel: cancel, User: "test"}
	events := make(chan string, 1)
	if err := bus.Subscribe(ClientSubsystemRequestEvent, func(_ string, ev *daemon.ServerEvent) {
		events <- SubsystemRequest(ev)
	}); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	payload := make([]byte, 4+len("sftp"))
	binary.BigEndian.PutUint32(payload[:4], uint32(len("sftp")))
	copy(payload[4:], "sftp")
	if err := connCtx.handleSubsystemRequest(&ssh.Request{Type: "subsystem", Payload: payload}); err != nil {
		t.Fatalf("handleSubsystemRequest: %v", err)
	}
	select {
	case got := <-events:
		if got != "sftp" {
			t.Fatalf("subsystem event = %q, want sftp", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for subsystem event")
	}
	if err := connCtx.handleSubsystemRequest(&ssh.Request{Type: "subsystem", Payload: []byte{0, 1}}); err == nil {
		t.Fatal("expected error for short subsystem payload")
	}
	if err := connCtx.handleSubsystemRequest(&ssh.Request{Type: "subsystem", Payload: []byte{0, 0, 0, 40, 'a'}}); err == nil {
		t.Fatal("expected error for oversized subsystem name length")
	}
}
