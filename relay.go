package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/schollz/croc/v11/src/comm"
	"github.com/schollz/croc/v11/src/crypt"
	"github.com/schollz/croc/v11/src/models"
	"github.com/schollz/croc/v11/src/tcp"
	"github.com/schollz/pake/v3"
)

const relayFrameSize = 32 << 10

// Croc can emit framed keepalives before pairing the two sockets. Carry each
// TLS record fragment in its own croc frame so those keepalives stay out of TLS.
type relayConn struct {
	net.Conn
	pending []byte
}

func (c *relayConn) Read(p []byte) (int, error) {
	for len(c.pending) == 0 {
		var header [8]byte
		if _, err := io.ReadFull(c.Conn, header[:]); err != nil {
			return 0, err
		}
		size := binary.LittleEndian.Uint32(header[4:])
		if string(header[:4]) != string(comm.MAGIC_BYTES) || size == 0 || size > relayFrameSize+1 {
			return 0, errors.New("unexpected croc relay frame")
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(c.Conn, data); err != nil {
			return 0, err
		}
		if len(data) == 1 && data[0] == 1 {
			continue
		}
		if data[0] != 2 || len(data) < 2 {
			return 0, errors.New("incompatible croc relay stream")
		}
		c.pending = data[1:]
	}
	n := copy(p, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

func (c *relayConn) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		size := min(len(p), relayFrameSize)
		frame := make([]byte, 9+size)
		copy(frame, comm.MAGIC_BYTES)
		binary.LittleEndian.PutUint32(frame[4:], uint32(size+1))
		frame[8] = 2
		copy(frame[9:], p[:size])
		n, err := c.Conn.Write(frame)
		if err != nil {
			return total + max(0, n-9), err
		}
		if n != len(frame) {
			return total + max(0, n-9), io.ErrShortWrite
		}
		total += size
		p = p[size:]
	}
	return total, nil
}

func joinRelay(ctx context.Context, cfg relayConfig, room string) (*relayConn, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	password := cfg.Password
	if password == "" {
		password = models.DEFAULT_PASSPHRASE
	}
	c, banner, _, _, err := tcp.ConnectToTCPServerControlContext(ctx, cfg.Address, password, room, 4*time.Second)
	if err != nil {
		return nil, "", err
	}
	return &relayConn{Conn: c.Connection()}, banner, nil
}

type relayCheck struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}

func checkRelay(ctx context.Context, cfg relayConfig, binary, workspace string) relayCheck {
	if !validRelayAddress(cfg.Address) {
		return relayCheck{"configuration", "Configure the relay as host:port first."}
	}
	dialer := net.Dialer{Timeout: 3 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", cfg.Address)
	if err != nil {
		return relayCheck{"blocked", "The relay control port is unreachable. Check its address and firewall."}
	}
	_ = conn.Close()

	var banner, address string
	for range 2 {
		banner, address, err = probeRelayRoom(ctx, cfg)
		if err == nil || ctx.Err() != nil {
			break
		}
		if strings.Contains(strings.ToLower(err.Error()), "bad password") {
			return relayCheck{"authentication", "The relay rejected the password."}
		}
	}
	if err != nil {
		if relayPasswordRejected(ctx, cfg) {
			return relayCheck{"authentication", "The relay rejected the password."}
		}
		return incompatibleRelay()
	}
	cfg.Address = address
	host, _, _ := net.SplitHostPort(cfg.Address)
	ports := strings.Split(banner, ",")
	if len(ports) == 0 || len(ports) > 32 {
		return incompatibleRelay()
	}
	for _, port := range ports {
		address := net.JoinHostPort(host, port)
		if !validRelayAddress(address) {
			return incompatibleRelay()
		}
		conn, err := dialer.DialContext(ctx, "tcp", address)
		if err != nil {
			return relayCheck{"blocked", fmt.Sprintf("The control room works, but data port %s is unreachable.", port)}
		}
		_ = conn.Close()
	}
	if binary == "" {
		return relayCheck{"client", "The control room works. Install the bundled croc executable to test file transfers."}
	}
	if err := relayPayloadProbe(ctx, cfg, binary, workspace); err != nil {
		return relayCheck{"transfer", "The control room and data ports work, but the test file did not arrive intact. Try stock croc " + crocVersion + " on the relay."}
	}
	return relayCheck{"ok", "The relay passed both the two-way room check and a verified file transfer."}
}

// v11.6.8 pipelines the room admission frame before the password reply.
// A relay rejecting the password can reset a TCP socket with that frame
// unread, hiding its encrypted error. Retry only the authentication flight.
func relayPasswordRejected(ctx context.Context, cfg relayConfig) bool {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	c, err := comm.NewConnectionContext(ctx, cfg.Address, 4*time.Second)
	if err != nil {
		return false
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, c.Close)
	defer stop()
	deadline, _ := ctx.Deadline()
	if err := c.Connection().SetDeadline(deadline); err != nil {
		return false
	}
	p, err := pake.InitCurve([]byte{1, 2, 3}, 0, "siec")
	if err != nil || c.Send(p.Bytes()) != nil {
		return false
	}
	response, err := c.ReceiveWithDeadlineLimit(deadline, 64<<10)
	if err != nil || p.Update(response) != nil {
		return false
	}
	key, err := p.SessionKey()
	if err != nil {
		return false
	}
	strong, salt, err := crypt.New(key, nil)
	if err != nil || c.Send(salt) != nil {
		return false
	}
	password := cfg.Password
	if password == "" {
		password = models.DEFAULT_PASSPHRASE
	}
	encrypted, err := crypt.Encrypt([]byte(password), strong)
	if err != nil || c.Send(encrypted) != nil {
		return false
	}
	response, err = c.ReceiveWithDeadlineLimit(deadline, 64<<10)
	if err != nil {
		return false
	}
	decoded, err := crypt.Decrypt(response, strong)
	return err == nil && string(decoded) == "bad password"
}

func probeRelayRoom(ctx context.Context, cfg relayConfig) (string, string, error) {
	room := "crocgui-check-" + randomID()
	first, banner, err := joinRelay(ctx, cfg, room)
	if err != nil {
		return "", "", err
	}
	defer first.Close()
	second, _, err := joinRelay(ctx, cfg, room)
	if err != nil {
		return "", "", err
	}
	defer second.Close()
	_ = first.SetDeadline(time.Now().Add(3 * time.Second))
	_ = second.SetDeadline(time.Now().Add(3 * time.Second))
	for _, pair := range [][2]*relayConn{{first, second}, {second, first}} {
		expected := randomBytes(16)
		if _, err := pair[0].Write(expected); err != nil {
			return "", "", err
		}
		actual := make([]byte, len(expected))
		if _, err := io.ReadFull(pair[1], actual); err != nil {
			return "", "", err
		}
		if string(actual) != string(expected) {
			return "", "", errors.New("relay returned different control data")
		}
	}
	return banner, first.RemoteAddr().String(), nil
}

func incompatibleRelay() relayCheck {
	return relayCheck{"protocol", "The TCP port is reachable, but the croc room handshake or stream failed. Try stock croc " + crocVersion + " on the relay."}
}
