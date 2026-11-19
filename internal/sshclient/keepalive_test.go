package sshclient

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestKeepAliveReportsFailedPing(t *testing.T) {
	done := make(chan error, 1)
	stop := make(chan struct{})
	defer close(stop)

	boom := errors.New("connection reset")
	go KeepAlive(func() error { return boom }, time.Millisecond, stop, done)

	select {
	case err := <-done:
		if !errors.Is(err, boom) {
			t.Fatalf("want the ping's own error wrapped, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("a failed ping must be reported on done -- otherwise nobody learns the connection is dead")
	}
}

func TestKeepAliveReportsHungPing(t *testing.T) {
	done := make(chan error, 1)
	stop := make(chan struct{})
	release := make(chan struct{})
	defer close(stop)
	defer close(release)

	// A connection dropped without an RST: the ping neither succeeds nor
	// fails, it just never returns.
	go KeepAlive(func() error { <-release; return nil }, 10*time.Millisecond, stop, done)

	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "stopped answering") {
			t.Fatalf("want a stopped-answering error, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("a ping that never returns must still be reported on done")
	}
}

func TestKeepAliveStaysQuietWhileHealthy(t *testing.T) {
	done := make(chan error, 1)
	stop := make(chan struct{})

	go KeepAlive(func() error { return nil }, time.Millisecond, stop, done)
	time.Sleep(50 * time.Millisecond)
	close(stop)

	select {
	case err := <-done:
		t.Fatalf("a healthy connection must report nothing, got %v", err)
	default:
	}
}

func TestKeepAliveDoesNotBlockWhenDoneAlreadyFilled(t *testing.T) {
	// The caller's own watcher (k8sclient's io.Copy) may report first;
	// KeepAlive must not wedge trying to add a second value.
	done := make(chan error, 1)
	done <- errors.New("session already exited")
	stop := make(chan struct{})
	defer close(stop)

	finished := make(chan struct{})
	go func() {
		KeepAlive(func() error { return errors.New("boom") }, time.Millisecond, stop, done)
		close(finished)
	}()

	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("keepAlive blocked on a full done channel")
	}
}
