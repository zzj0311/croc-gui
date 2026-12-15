package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"strconv"
)

const sourceChangedExitCode = 42
const errLegacyCrocExit = "croc ended before completing the transfer"

type sourceRequest struct {
	State     string
	Plan      *sourcePlan
	Route     route
	Relay     string
	Port      int
	NativeP2P bool
}

func (m *jobs) startSourceWorker(ctx context.Context, j *job, spec crocSpec) (*crocProcess, error) {
	worker := m.worker
	if worker == "" {
		worker, _ = os.Executable()
	}
	if err := makePrivateDir(spec.Work); err != nil {
		return nil, err
	}
	data, err := json.Marshal(sourceRequest{
		State: m.store.dir, Plan: j.plan, Route: spec.Route, Relay: spec.Relay.Address,
		Port: spec.Port, NativeP2P: spec.NativeP2P,
	})
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, worker, "--source-worker")
	hideChildWindow(cmd)
	cmd.Dir = spec.Work
	cmd.Env = append(crocEnv(spec.Work, spec.Code), "CROC_PASS="+spec.Relay.Password)
	cmd.Stdin = bytes.NewReader(data)
	return launchCroc(ctx, cmd, spec)
}

func senderPorts(port int) []string {
	return []string{strconv.Itoa(port), strconv.Itoa(port + 1)}
}

func sourceWorkerError(err *exec.ExitError) error {
	if err.ExitCode() == sourceChangedExitCode {
		return errSourceChanged
	}
	return errors.New(errLegacyCrocExit)
}

func (r sourceRequest) valid() bool {
	if r.Plan == nil || r.Plan.Bytes < 0 || len(r.Plan.Files)+len(r.Plan.Empty) == 0 {
		return false
	}
	if r.Route == directRoute {
		return r.Port > 0 && r.Port < 65535
	}
	_, _, err := net.SplitHostPort(r.Relay)
	return r.Route == relayRoute && err == nil
}
