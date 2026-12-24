package sshd

import (
	"bubble/daemon"
	"bubble/daemon/manager"
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"

	"github.com/docker/docker/api/types/container"
	"golang.org/x/crypto/ssh"
)

func (connCtx *SshConnContext) handleConnection(conn net.Conn, sshConfig *ssh.ServerConfig) {
	sshConn, channels, _requests, err := ssh.NewServerConn(conn, sshConfig)
	if err != nil {
		log.Println("SSH handshake failed:", err)
		return
	}
	log.Printf("New connection from %s as %s\n", sshConn.RemoteAddr(), sshConn.User())
	connCtx.ServerContext.EventBus.Publish(ConnectionEstablishedEvent, NewConnectionEstablishedEvent(connCtx))
	go connCtx.signalHandler(conn)
	exitHandle := func() {
		connCtx.cancel()
		connCtx.EventBus.Close()
		err := (conn).Close()
		if err != nil && !connCtx.ServerContext.shuttingDown {
			log.Printf("Failed to close connection: %v", err)
		}
		connCtx.ServerContext.EventBus.Publish(ConnectionCloseEvent, NewConnectionLostEvent(connCtx))
	}
	go ssh.DiscardRequests(_requests)
	newChannel := <-channels
	// todo support env passthru
	if newChannel.ChannelType() == "session" {
		channel, reqs, err := newChannel.Accept()
		if err != nil {
			if !connCtx.ServerContext.shuttingDown {
				log.Println("Failed to accept channel:", err)
			}
			exitHandle()
			return
		}
		connCtx.Conn = &channel
		connCtx.User = sshConn.User()
		connCtx.ACLUser = ""
		perm := sshConn.Permissions
		if perm != nil && perm.Extensions != nil {
			if aclUser, ok := perm.Extensions["user"]; ok {
				connCtx.ACLUser = aclUser
			}
		}

		// check
		containerName := connCtx.deriveContainerName()
		exists, _, _ := daemon.ContainerExists(connCtx.ServerContext.DockerClient, containerName)
		var initialRequests []*ssh.Request
		if !exists {
			var interactive, ok bool
			initialRequests, interactive, ok = collectInitialRequests(reqs)
			if !ok {
				exitHandle()
				return
			}
			if interactive {
				ptyReq := initialRequests[len(initialRequests)-1]
				if connCtx.initMenu(ptyReq) != nil {
					exitHandle()
					return
				}
			}
		}
		containerId, containerTemplate, err := connCtx.prepareSession()
		if err != nil || containerId == nil {
			connCtx.logToBoth(fmt.Sprintf("Failed to handle session: %v", err))
			exitHandle()
			return
		}

		connCtx.registerEvents(containerTemplate, *containerId)
		reqsChan := make(chan *ssh.Request)
		go connCtx.feedRequests(reqsChan, initialRequests, reqs)
		go connCtx.handleRequests(reqsChan)
		connCtx.EventBus.Subscribe(ClientPipeBrokenEvent, func(_ string, _ *daemon.ServerEvent) {
			exitHandle()
		})
		return
	}
	// Non-session channel — clean up
	exitHandle()
}

func collectInitialRequests(reqs <-chan *ssh.Request) (buffered []*ssh.Request, interactive bool, ok bool) {
	for req := range reqs {
		if req == nil {
			return buffered, false, false
		}
		buffered = append(buffered, req)
		switch req.Type {
		case "pty-req":
			return buffered, true, true
		case "shell", "exec", "subsystem":
			return buffered, false, true
		}
	}
	return buffered, false, false
}

func (connCtx *SshConnContext) feedRequests(out chan<- *ssh.Request, initial []*ssh.Request, rest <-chan *ssh.Request) {
	defer close(out)
	send := func(req *ssh.Request) bool {
		select {
		case out <- req:
			return true
		case <-connCtx.context.Done():
			return false
		}
	}
	for _, req := range initial {
		if !send(req) {
			return
		}
	}
	for {
		select {
		case <-connCtx.context.Done():
			return
		case req, ok := <-rest:
			if !ok {
				return
			}
			if !send(req) {
				return
			}
		}
	}
}

func (connCtx *SshConnContext) signalHandler(listener net.Conn) {
	select {
	case <-connCtx.context.Done():
		_ = listener.Close()
	}
}

func (connCtx *SshConnContext) deriveContainerName() string {
	return connCtx.ACLUser + "-" + connCtx.User + "-1"
}

func (connCtx *SshConnContext) prepareSession() (id *string, config *daemon.ContainerConfig, err error) {
	sctx := connCtx.ServerContext
	user := connCtx.User
	containerName := connCtx.deriveContainerName()
	containerTemplate, err := sctx.AppConfig.GetTemplateByUser(user)
	if err != nil {
		log.Printf("Cannot find template for channel issued by %v: %v\n", connCtx.User, err)
		return
	}
	connCtx.logToBoth(fmt.Sprintf("Preparing container for %v...", connCtx.User))
	labels := make(map[string]string, 2)
	labels["bubble_user"] = connCtx.User
	if connCtx.ACLUser != "" {
		labels["bubble_acl_user"] = connCtx.ACLUser
	}
	containerId, erro, _ := connCtx.ServerContext.PrepareContainer(
		containerName,
		connCtx.ServerContext.GetHostWorkspaceDir(connCtx.User),
		labels,
		containerTemplate)
	if erro != nil || containerId == nil {
		erro = fmt.Errorf("error while preparing container: %v", erro)
		return containerId, containerTemplate, erro
	}
	if containerTemplate.EnableManager {
		ip, err := daemon.GetIpOfContainer(connCtx.ServerContext.DockerClient, *containerId)
		if err == nil {
			connCtx.ServerContext.EventBus.Publish(manager.ManagerContainerRegisteredEvent, manager.NewContainerRegisterEvent(*containerId, ip))
		} else {
			log.Println("Failed to get ip of container", containerId, err)
		}
	}
	return containerId, containerTemplate, erro
}

func (connCtx *SshConnContext) handleRequests(requests <-chan *ssh.Request) {
	hasPty := false
	for req := range requests {
		if req == nil {
			break
		}
		switch req.Type {
		case "shell":
			if len(req.Payload) != 0 {
				_ = req.Reply(false, nil)
				break
			}
			_ = req.Reply(true, nil)
			if !connCtx.Interactive {
				connCtx.EventBus.PublishSync(ClientExecEvent, NewExecEvent(true, nil))
			}
		case "pty-req":
			_, _, dims, err := parsePtyRequest(req.Payload)
			if err != nil {
				log.Printf("(%v) Invalid pty-req: %v", connCtx.User, err)
				_ = req.Reply(false, nil)
				break
			}
			connCtx.Interactive = true
			if !hasPty {
				hasPty = true // then create for it!
				connCtx.EventBus.PublishSync(ClientExecEvent, NewExecEvent(false, nil))
			}
			connCtx.EventBus.Publish(ClientResizeEvent, NewResizeEvent(dims))
			_ = req.Reply(true, nil)
		case "window-change":
			if len(req.Payload) >= 8 {
				connCtx.EventBus.Publish(ClientResizeEvent, NewResizeEvent(req.Payload[:8]))
			}
		case "subsystem":
			err := connCtx.handleSubsystemRequest(req)
			if err != nil {
				log.Println("Failed to handle subsystem request:", err)
				_ = req.Reply(false, nil)
				break
			}
			_ = req.Reply(true, nil)
		case "exec":
			if len(req.Payload) < 4 {
				_ = req.Reply(false, nil)
				break
			}
			command_len := binary.BigEndian.Uint32(req.Payload[:4])
			if int(command_len) > len(req.Payload)-4 || command_len > 1024 {
				log.Printf("Illegal packet length found from user %v, conn %v", connCtx.User, connCtx.Conn)
				_ = req.Reply(false, nil)
				return
			}
			cmd_s := string(req.Payload[4 : 4+command_len])
			cmd := strings.Split(cmd_s, " ")
			_ = req.Reply(true, nil)
			connCtx.EventBus.PublishSync(ClientExecEvent, NewExecEvent(true, cmd))
		default:
			log.Printf("(%v) Unknown request type: %v", connCtx.User, req.Type)
			_ = req.Reply(false, nil)
		}
	}
}

func (connCtx *SshConnContext) handleSubsystemRequest(req *ssh.Request) error {
	if len(req.Payload) < 4 {
		return fmt.Errorf("illegal subsystem packet from user %v, conn %v", connCtx.User, connCtx.Conn)
	}
	nameLen := binary.BigEndian.Uint32(req.Payload[:4])
	if nameLen > 32 || int(nameLen) > len(req.Payload)-4 {
		return fmt.Errorf("illegal packet length found from user %v, conn %v", connCtx.User, connCtx.Conn)
	}
	name := string(req.Payload[4 : 4+nameLen])
	connCtx.EventBus.Publish(ClientSubsystemRequestEvent, NewSubsystemRequest(name))
	return nil
}

type PtySession struct {
	mu              sync.Mutex
	connCtx         *SshConnContext
	containerId     string
	lastCloseHandle func()
	lastExecId      *string
}

func (connCtx *SshConnContext) registerEvents(containerTemplate *daemon.ContainerConfig, containerId string) {
	pty := &PtySession{
		connCtx:         connCtx,
		containerId:     containerId,
		lastCloseHandle: nil,
		lastExecId:      nil,
	}
	ptyEventHandler := func(_ string, event *daemon.ServerEvent) {
		err := pty.onPtyEvent(event, containerTemplate)
		if err != nil {
			log.Printf("(%v) Connection closed, message: %v", connCtx.User, err)
			if connCtx.Conn != nil {
				_ = (*connCtx.Conn).Close()
			}
			return
		}
	}
	bus := connCtx.EventBus
	bus.Subscribe(ClientExecEvent, ptyEventHandler)
	bus.Subscribe(ClientResizeEvent, ptyEventHandler)
	bus.Subscribe(ClientPipeBrokenEvent, ptyEventHandler)
	bus.Subscribe(ClientSubsystemRequestEvent, func(_ string, evt *daemon.ServerEvent) {
		service := SubsystemRequest(evt)
		if service == "sftp" {
			log.Println("SFTP requested, launching /usr/sbin/bubble-sftp inside the container...")
			connCtx.EventBus.Publish(ClientExecEvent, NewExecEvent(true, []string{"/usr/sbin/bubble-sftp"}))
		} else {
			log.Printf("(%v) Received a subsystem request for %v, but unsupported yet :(", connCtx.User, service)
		}
	})
}

func (ptys *PtySession) onPtyEvent(evt *daemon.ServerEvent, containerTemplate *daemon.ContainerConfig) error {
	ptys.mu.Lock()
	defer ptys.mu.Unlock()

	connCtx := ptys.connCtx
	et := evt.Type()
	if et == ClientPipeBrokenEvent {
		execId := BrokenPipeEvent(evt)
		if ptys.lastExecId != nil && execId == *ptys.lastExecId {
			return fmt.Errorf("pipe is broken: %v", execId)
		}
		log.Printf("(%v) Pty exec switch detected.", connCtx.User)
	} else if et == ClientExecEvent {
		silent, exec := ExecEvent(evt)
		if !silent {
			connCtx.PrintTextLn("Redirecting to the container...")
		}
		if exec == nil {
			exec = containerTemplate.Exec
		}
		ptys.lastExecId = nil // avoid closing connection
		if ptys.lastCloseHandle != nil {
			ptys.lastCloseHandle()
			ptys.lastCloseHandle = nil
		}
		closeHandle, execId, err := connCtx.RedirectToContainer(ptys.containerId, exec)
		if err != nil {
			connCtx.logToBoth(fmt.Sprintf("(%v) Failed to redirect to container: %v", ptys.containerId, err))
			return err
		}
		ptys.lastExecId = execId
		ptys.lastCloseHandle = closeHandle
	} else if et == ClientResizeEvent {
		if ptys.lastExecId == nil {
			log.Printf("Cannot perform pty resize for %v since no pty is attached.", connCtx.User)
			return nil
		}
		w, h := ResizeEvent(evt)
		err := connCtx.ServerContext.DockerClient.ContainerExecResize(connCtx.context, *ptys.lastExecId, container.ResizeOptions{
			Height: h,
			Width:  w,
		})
		if err != nil {
			log.Printf("Failed to resize exec session: %v", err)
		}
	}
	return nil
}
