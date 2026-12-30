package worker

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"syscall"
	"time"

	"google.golang.org/protobuf/proto"

	rc "rosettacam"
	"rosettacam/internal/worker/wire"
)

const maxFrame = 64 << 10

// ValidateInit rejects oversized account metadata during configuration,
// before the supervisor would repeatedly start an unusable worker.
func ValidateInit(init *wire.Init) error {
	msg := proto.CloneOf(init)
	msg.Version = Version
	if proto.Size(msg) > maxFrame {
		return errors.New("worker configuration exceeds the 64 KiB control message limit")
	}
	return nil
}

// No filesystem listener or port. Only the selected worker inherits fd 3.
// Hold ForkLock until both ends are close-on-exec even on platforms without
// SOCK_CLOEXEC, as FFmpeg or other workers can start concurrently.
func socketPair() (net.Conn, *os.File, error) {
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, err
	}
	host := os.NewFile(uintptr(fds[0]), "control-host")
	child := os.NewFile(uintptr(fds[1]), "control-child")
	conn, err := net.FileConn(host)
	host.Close()
	if err != nil {
		child.Close()
		return nil, nil, err
	}
	return conn, child, nil
}

func (a *Account) run(ctx context.Context) error {
	conn, child, err := socketPair()
	if err != nil {
		return err
	}
	cmd := exec.Command(a.program, a.args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	if a.TraceOutput != nil {
		cmd.Stdout = a.TraceOutput()
		cmd.WaitDelay = 2 * time.Second
	}
	cmd.ExtraFiles = []*os.File{child}
	var link *mediaLink
	if len(a.capabilities) > 0 {
		sock, fd, err := socketPair()
		if err != nil {
			conn.Close()
			child.Close()
			return err
		}
		defer fd.Close()
		defer sock.Close()
		cmd.ExtraFiles = append(cmd.ExtraFiles, fd)
		link = &mediaLink{Conn: sock, streams: make(map[uint64]*pull)}
	}
	err = cmd.Start()
	child.Close()
	if err != nil {
		conn.Close()
		return err
	}
	if link != nil {
		cmd.ExtraFiles[1].Close()
		defer a.attachMedia(link, conn)()
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer func() {
		stop()
		if link != nil {
			link.Close()
		}
		conn.Close() // EOF tells the worker to flush and close its session.
		kill := time.AfterFunc(2*time.Second, func() { cmd.Process.Kill() })
		cmd.Wait()
		kill.Stop()
	}()
	if err := conn.SetWriteDeadline(time.Now().Add(a.timeout)); err != nil {
		return err
	}
	if err := writeMessage(conn, a.init); err != nil {
		return err
	}
	for {
		// A peer that stops sending heartbeats or stalls mid-frame is dead.
		if err := conn.SetReadDeadline(time.Now().Add(a.timeout)); err != nil {
			return err
		}
		var msg wire.Event
		if err := readMessage(conn, &msg); err != nil {
			return err
		}
		if err := a.dispatch(&msg); err != nil {
			return err
		}
	}
}

func writeMessage(w io.Writer, m proto.Message) error {
	if proto.Size(m) > maxFrame {
		return rc.ErrInvalid
	}
	frame, err := proto.MarshalOptions{}.MarshalAppend(make([]byte, 4), m)
	if err != nil {
		return err
	}
	binary.BigEndian.PutUint32(frame, uint32(len(frame)-4))
	_, err = w.Write(frame)
	return err
}

func readMessage(r io.Reader, m proto.Message) error {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint32(header[:])
	if size == 0 || size > maxFrame {
		return rc.ErrInvalid
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return err
	}
	return proto.Unmarshal(data, m)
}
