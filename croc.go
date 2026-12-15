package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const crocVersion = "11.6.8"

func locateCroc(override string) string {
	name := "croc"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	exe, _ := os.Executable()
	for _, candidate := range []string{override, filepath.Join(filepath.Dir(exe), name)} {
		if candidate == "" {
			continue
		}
		binary, err := exec.LookPath(candidate)
		if err == nil {
			binary, err = filepath.Abs(binary)
		}
		if err == nil {
			return binary
		}
	}
	return ""
}

func checkCrocVersion(ctx context.Context, binary string) bool {
	if binary == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "--version")
	hideChildWindow(cmd)
	data, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(data)) == "croc version "+crocVersion
}

type crocProcess struct {
	done chan struct{}
	err  error
}

type crocSpec struct {
	Binary        string
	Work          string
	Code          string
	Route         route
	Relay         relayConfig
	Endpoint      string
	Port          int
	Source        string
	Output        string
	Progress      func(crocProgress)
	Path          func(crocPath)
	NativeP2P     bool
	ManagedDirect bool
	Transport     func(string)
	VerifyResume  bool
}

var errInvalidRetainedPayload = errors.New("saved bytes did not match the source and were discarded; retry to start fresh")
var errCrocTransport = errors.New("the croc file-data connection was interrupted")

func freshCode() string {
	return randomID() + "-" + randomID() + "-" + randomID()
}

func validCode(code string) bool {
	parts := strings.Split(code, "-")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if !validHex(part, 32) {
			return false
		}
	}
	return true
}

func validHex(value string, size int) bool {
	if len(value) != size || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func startCroc(ctx context.Context, spec crocSpec) (*crocProcess, error) {
	if spec.Binary == "" {
		return nil, errors.New("bundled croc " + crocVersion + " is unavailable")
	}
	if !validCode(spec.Code) {
		return nil, errors.New("invalid transfer code")
	}
	if err := makePrivateDir(spec.Work); err != nil {
		return nil, err
	}
	args := []string{"--no-update-check", "--disable-clipboard", "--ignore-stdin", "--yes"}
	env := crocEnv(spec.Work, spec.Code)
	if spec.Relay.Password != "" {
		// croc interprets a pass value as a file if one exists at that path.
		// Supplying our own private file makes that behavior unambiguous.
		passFile := filepath.Join(spec.Work, "relay-password")
		if err := os.WriteFile(passFile, []byte(spec.Relay.Password), 0600); err != nil {
			return nil, err
		}
		env = append(env, "CROC_PASS="+passFile)
	}
	if spec.Route == directRoute {
		args = append(args, "--local")
		if spec.Endpoint != "" {
			args = append(args, "--ip", spec.Endpoint)
		}
	} else {
		if !validRelayAddress(spec.Relay.Address) {
			return nil, errors.New("relay address is unavailable")
		}
		args = append(args, "--relay", spec.Relay.Address, "--relay6", spec.Relay.Address)
		if spec.Source == "" {
			// The receiver's explicit IP path skips croc's multicast race
			// when the configured relay is already a numeric address.
			host, _, _ := net.SplitHostPort(spec.Relay.Address)
			if net.ParseIP(host) != nil {
				args = append(args, "--ip", spec.Relay.Address)
			}
		}
	}
	if spec.Source != "" {
		// The default hash enables croc's small-file bundle publisher, which
		// requires hard links even inside a new private receive directory.
		// A supported alternate hash keeps the normal per-file receive path.
		args = append(args, "send", "--hash", "highway")
		if spec.Route == directRoute {
			env = append(env, "CROC_GUI_SKIP_DISCOVERY=1")
			args = append(args, "--port", strconv.Itoa(spec.Port), "--transfers", "1")
		} else {
			mode := "relay"
			if spec.NativeP2P {
				mode = "auto"
			}
			args = append(args, "--no-local", "--transport", mode)
		}
		args = append(args, "--", spec.Source)
	} else {
		// Croc may have already written part of a file in our private inbox
		// when it reconnects. Allow it to request missing chunks without stdin.
		args = append(args, "--overwrite", "--out", spec.Output)
	}
	cmd := exec.CommandContext(ctx, spec.Binary, args...)
	hideChildWindow(cmd)
	cmd.Dir = spec.Work
	cmd.Env = env
	return launchCroc(ctx, cmd, spec)
}

func launchCroc(ctx context.Context, cmd *exec.Cmd, spec crocSpec) (*crocProcess, error) {
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	var output *progressOutput
	if spec.Progress != nil || spec.Path != nil || spec.Transport != nil || spec.VerifyResume {
		cmd.Env = append(cmd.Env, "CROC_GUI_PROGRESS=1")
		output = &progressOutput{report: spec.Progress, path: spec.Path, transport: spec.Transport}
		cmd.Stdout = output
	}
	if spec.VerifyResume {
		cmd.Env = append(cmd.Env, "CROC_GUI_VERIFY_RESUME=1")
	}
	if spec.NativeP2P {
		cmd.Env = append(cmd.Env, "CROC_GUI_PREFER_P2P=1")
	}
	if spec.ManagedDirect {
		cmd.Env = append(cmd.Env, "CROC_GUI_MANAGE_RECONNECT=1")
	}
	// Child output includes transfer invitations. Keep it out of user-visible
	// errors and logs. Only extract the progress and socket records.
	p := &crocProcess{done: make(chan struct{})}
	if err := cmd.Start(); err != nil {
		return nil, errors.New("unable to launch bundled croc")
	}
	go func() {
		defer close(p.done)
		err := cmd.Wait()
		if output != nil && output.invalidResume {
			p.err = errInvalidRetainedPayload
			return
		}
		if err == nil && spec.VerifyResume && !output.verifiedResume {
			p.err = errInvalidRetainedPayload
			return
		}
		if err != nil {
			if ctx.Err() != nil {
				p.err = ctx.Err()
			} else if exit, ok := err.(*exec.ExitError); ok {
				p.err = sourceWorkerError(exit)
				if output != nil && output.transportFailed && !errors.Is(p.err, errSourceChanged) {
					p.err = errCrocTransport
				}
			} else {
				p.err = errors.New("croc ended before completing the transfer")
			}
		}
	}()
	return p, nil
}

func crocEnv(work, code string) []string {
	env := make([]string, 0, len(os.Environ())+4)
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		key = strings.ToUpper(key)
		if strings.HasPrefix(key, "CROC_") || strings.HasSuffix(key, "_PROXY") ||
			key == "NO_COLOR" || key == "TERM" {
			continue
		}
		env = append(env, item)
	}
	return append(env, "CROC_CONFIG_DIR="+work, "CROC_SECRET="+code, "NO_COLOR=1", "TERM=dumb")
}

type crocProgress struct {
	transferred int64
	resumed     int64
	payload     int64 // -1 when an older croc binary supplies no payload counter.
}

type crocPath struct{ local, remote netip.Addr }

type progressOutput struct {
	report          func(crocProgress)
	path            func(crocPath)
	transport       func(string)
	line            []byte
	discard         bool
	invalidResume   bool
	verifiedResume  bool
	transportFailed bool
}

func (o *progressOutput) Write(data []byte) (int, error) {
	count := len(data)
	for len(data) > 0 {
		part, rest, complete := bytes.Cut(data, []byte{'\n'})
		if !o.discard {
			if len(o.line)+len(part) <= 384 {
				o.line = append(o.line, part...)
			} else {
				o.discard = true
			}
		}
		if !complete {
			break
		}
		if !o.discard {
			o.readLine()
		}
		o.line, o.discard = o.line[:0], false
		data = rest
	}
	return count, nil
}

func (o *progressOutput) readLine() {
	if bytes.Equal(o.line, []byte("CROCGUI_TRANSPORT_FAILED")) {
		o.transportFailed = true
		return
	}
	if bytes.Equal(o.line, []byte("CROCGUI_RESUME_INVALID")) {
		o.invalidResume = true
		return
	}
	if bytes.Equal(o.line, []byte("CROCGUI_RESUME_VERIFIED")) {
		o.verifiedResume = true
		return
	}
	if value, ok := bytes.CutPrefix(o.line, []byte("CROCGUI_TRANSPORT ")); ok && o.transport != nil {
		switch string(value) {
		case "tcp", "p2p", "derp", "negotiating", "p2p-setup-failed", "p2p-listener-failed", "p2p-peer-failed":
			o.transport(string(value))
		}
		return
	}
	if data, ok := bytes.CutPrefix(o.line, []byte("CROCGUI_PATH ")); ok && o.path != nil {
		local, remote, found := bytes.Cut(data, []byte{'\t'})
		left, leftErr := netip.ParseAddr(string(local))
		right, rightErr := netip.ParseAddr(string(remote))
		if found && leftErr == nil && rightErr == nil {
			o.path(crocPath{left.Unmap(), right.Unmap()})
		}
		return
	}
	data, ok := bytes.CutPrefix(o.line, []byte("CROCGUI_PROGRESS "))
	if !ok || o.report == nil {
		return
	}
	transferred, rest, _ := bytes.Cut(data, []byte{' '})
	resumed, payload, hasPayload := bytes.Cut(rest, []byte{' '})
	done, doneErr := strconv.ParseInt(string(transferred), 10, 64)
	reused, reusedErr := strconv.ParseInt(string(resumed), 10, 64)
	moved := int64(-1)
	if hasPayload {
		var err error
		moved, err = strconv.ParseInt(string(payload), 10, 64)
		if err != nil || moved < 0 {
			return
		}
	}
	if doneErr == nil && reusedErr == nil && 0 <= reused && reused <= done {
		o.report(crocProgress{done, reused, moved})
	}
}

func chooseCrocPort() (int, error) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	if port == 65535 {
		return 0, errors.New("no usable direct transfer port")
	}
	return port, nil
}

func localCrocReady(ctx context.Context, process *crocProcess, base int, password string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		for port := base; port < min(base+8, 65536); port++ {
			select {
			case <-process.done:
				if process.err != nil {
					return 0, process.err
				}
				return 0, errors.New("croc could not start a direct file listener")
			case <-ctx.Done():
				return 0, ctx.Err()
			default:
			}
			probe, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
			cfg := relayConfig{Address: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), Password: password}
			conn, banner, err := joinRelay(probe, cfg, "crocgui-local-probe-"+randomID())
			cancel()
			if err == nil {
				_ = conn.Close()
				if banner != "" {
					return port, nil
				}
			}
		}
		timer := time.NewTimer(125 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return 0, errors.New("the direct file port did not start")
}

func relayPayloadProbe(ctx context.Context, cfg relayConfig, binary, workspace string) error {
	dir, err := os.MkdirTemp(workspace, "relay-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	source := filepath.Join(dir, "crocgui-test.bin")
	output := filepath.Join(dir, "received")
	check := randomBytes(4096)
	if err := os.WriteFile(source, check, 0600); err != nil {
		return err
	}
	if err := os.Mkdir(output, 0700); err != nil {
		return err
	}
	code := freshCode()
	sender, err := startCroc(ctx, crocSpec{
		Binary: binary, Work: filepath.Join(dir, "sender"), Code: code,
		Route: relayRoute, Relay: cfg, Source: source,
	})
	if err != nil {
		return err
	}
	defer func() { cancel(); <-sender.done }()
	receiver, err := startCroc(ctx, crocSpec{
		Binary: binary, Work: filepath.Join(dir, "receiver"), Code: code,
		Route: relayRoute, Relay: cfg, Output: output,
	})
	if err != nil {
		return err
	}
	defer func() { cancel(); <-receiver.done }()
	<-receiver.done
	if receiver.err != nil {
		return receiver.err
	}
	<-sender.done
	if sender.err != nil {
		return sender.err
	}
	received, err := os.ReadFile(filepath.Join(output, filepath.Base(source)))
	if err != nil || !bytes.Equal(received, check) {
		return errors.New("test payload mismatch")
	}
	return nil
}
