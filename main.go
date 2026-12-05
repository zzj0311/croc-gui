package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type options struct {
	StateDir   string
	Croc       string
	PeerListen string
	Background bool
	NoBrowser  bool
	NoTray     bool
}

var alreadyRunning = errors.New("Croc GUI is already running")

func main() {
	if len(os.Args) == 3 && os.Args[1] == "--apply-update" {
		if err := applyUpdate(os.Args[2]); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--source-worker" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		code := runSourceWorker(ctx)
		stop()
		os.Exit(code)
	}
	defaultState, _ := os.UserConfigDir()
	var opt options
	flag.StringVar(&opt.StateDir, "state-dir", filepath.Join(defaultState, "Croc GUI"), "private app data directory")
	flag.StringVar(&opt.Croc, "croc", "", "path to the pinned croc executable for development")
	flag.StringVar(&opt.PeerListen, "peer-listen", ":0", "LAN control listen address")
	flag.BoolVar(&opt.Background, "background", false, "start with the dashboard hidden")
	flag.BoolVar(&opt.NoBrowser, "no-browser", false, "start with the dashboard hidden")
	flag.BoolVar(&opt.NoTray, "no-tray", false, "run in the foreground without a tray icon")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, opt); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(parent context.Context, opt options) error {
	ctx, quit := context.WithCancel(parent)
	defer quit()
	dir, err := filepath.Abs(opt.StateDir)
	if err != nil {
		return err
	}
	if err := makePrivateDir(dir); err != nil {
		return err
	}
	lock, err := lockInstance(filepath.Join(dir, "instance.lock"))
	if err != nil {
		if errors.Is(err, alreadyRunning) && !opt.Background && !opt.NoBrowser {
			return reopen(dir)
		}
		return err
	}
	defer lock.Close()
	s, err := openStore(dir)
	if err != nil {
		return err
	}
	work := filepath.Join(dir, "work")
	if err := makePrivateDir(work); err != nil {
		return err
	}
	recoverIncoming(work)
	// Only this instance owns this private directory. A previous crash may
	// have left upload staging behind.
	old, err := os.ReadDir(work)
	if err != nil {
		return err
	}
	for _, item := range old {
		if item.IsDir() && (validHex(item.Name(), 32) || strings.HasPrefix(item.Name(), "relay-check-")) {
			_ = os.RemoveAll(filepath.Join(work, item.Name()))
		}
	}
	binary := locateCroc(opt.Croc)
	if !checkCrocVersion(ctx, binary) {
		binary = ""
	}
	manager := newJobs(ctx, s, binary, work)
	manager.restartArgs = []string{"--state-dir", dir, "--croc=" + opt.Croc, "--peer-listen=" + opt.PeerListen,
		fmt.Sprintf("--background=%t", opt.Background), fmt.Sprintf("--no-browser=%t", opt.NoBrowser), fmt.Sprintf("--no-tray=%t", opt.NoTray)}
	defer manager.close()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("open dashboard listener: %w", err)
	}
	a := &api{quit: quit, store: s, jobs: manager,
		host: listener.Addr().String(), token: randomID() + randomID(),
		relayTest: make(chan struct{}, 1), update: make(chan struct{}, 1)}
	links, err := startLinks(ctx, s, opt.PeerListen, a.handlePeerRPC)
	if err != nil {
		_ = listener.Close()
		return fmt.Errorf("open LAN listener: %w", err)
	}
	a.links, manager.links = links, links
	links.run()
	if !opt.NoTray {
		runDesktop, err := prepareDesktop(ctx, a, opt.Background || opt.NoBrowser)
		if err != nil {
			_ = listener.Close()
			return err
		}
		return runDashboard(ctx, quit, a, listener, dir, runDesktop)
	}
	return runDashboard(ctx, quit, a, listener, dir, func() error {
		<-ctx.Done()
		return nil
	})
}

func runDashboard(ctx context.Context, quit context.CancelFunc, a *api, listener net.Listener, dir string, runWindow func() error) error {
	server := &http.Server{
		Handler: a.handler(), ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	defer server.Close()
	go func() {
		defer quit()
		_ = server.Serve(listener)
	}()
	address := "http://" + a.host + "/#" + a.token
	launcherPath := filepath.Join(dir, "launcher.json")
	launcher, _ := json.Marshal(address)
	if err := os.WriteFile(launcherPath, launcher, 0600); err != nil {
		return err
	}
	defer os.Remove(launcherPath)
	err := runWindow()
	quit()
	return err
}

func reopen(stateDir string) error {
	data, err := os.ReadFile(filepath.Join(stateDir, "launcher.json"))
	var address string
	if err != nil || json.Unmarshal(data, &address) != nil {
		return alreadyRunning
	}
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" ||
		u.Port() == "" || u.Path != "/" || u.User != nil || !validHex(u.Fragment, 64) {
		return alreadyRunning
	}
	req, err := http.NewRequest(http.MethodPost, "http://"+u.Host+"/api/desktop/show", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+u.Fragment)
	client := &http.Client{Timeout: 4 * time.Second}
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return alreadyRunning
	}
	return nil
}
