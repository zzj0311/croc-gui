package main

import "testing"

func TestQuickDropQueuesOnceInBothOrders(t *testing.T) {
	for _, filesFirst := range []bool{true, false} {
		calls := 0
		q := quickDrop{send: func(peer string, paths []string) (jobView, error) {
			calls++
			if peer != "device" || len(paths) != 1 || paths[0] != "photo.jpg" {
				t.Fatal("unexpected selection")
			}
			return jobView{Name: "photo.jpg"}, nil
		}}
		if filesFirst {
			q.drop([]string{"photo.jpg"})
			q.selectPeer("device")
		} else {
			q.selectPeer("device")
			q.drop([]string{"photo.jpg"})
		}
		q.selectPeer("device")
		if calls != 1 || len(q.snapshot().Files) != 0 {
			t.Fatal("drop should be consumed exactly once")
		}
		q.reset()
		if q.snapshot().Peer != "" {
			t.Fatal("a new session should start without a recipient")
		}
	}
}
