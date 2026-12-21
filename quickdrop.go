package main

import (
	"path/filepath"
	"slices"
	"sync"
)

type quickView struct {
	Peer    string   `json:"peer"`
	Files   []string `json:"files"`
	Message string   `json:"message"`
}

type quickDrop struct {
	mu      sync.Mutex
	peer    string
	paths   []string
	message string
	send    func(string, []string) (jobView, error)
}

func (q *quickDrop) reset() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.peer, q.paths, q.message = "", nil, ""
}

func (q *quickDrop) snapshot() quickView {
	q.mu.Lock()
	defer q.mu.Unlock()
	files := make([]string, 0, len(q.paths))
	for _, path := range q.paths {
		files = append(files, filepath.Base(path))
	}
	return quickView{q.peer, files, q.message}
}

func (q *quickDrop) selectPeer(peer string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.peer = peer
	q.queue()
}

func (q *quickDrop) drop(paths []string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.paths = slices.Clone(paths)
	q.message = ""
	q.queue()
}

func (q *quickDrop) queue() {
	if q.peer == "" || len(q.paths) == 0 {
		return
	}
	view, err := q.send(q.peer, q.paths)
	if err != nil {
		q.message = err.Error()
		q.peer = ""
		return
	}
	q.paths = nil
	q.message = "Queued " + view.Name
}

type desktopControls struct {
	pickSaveFolder func() (string, error)
	show           func()
	hideQuick      func()
	pick           func(bool) ([]string, error)
	quick          *quickDrop
	mu             sync.Mutex
	peer           string
}

func (d *desktopControls) selectPeer(peer string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.peer = peer
}

func (d *desktopControls) selectedPeer() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.peer
}
