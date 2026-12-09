package sshclient

import (
	"errors"
	"fmt"
	"time"

	"golang.org/x/crypto/ssh"
)

// KeepaliveInterval is how often a long-lived connection is pinged.
// golang.org/x/crypto/ssh sends no keepalives of its own, and a connection
// that sits idle long enough gets dropped by a NAT or firewall without an RST
// -- after which every read on it, and every channel open, blocks with no
// deadline anywhere in the library.
const KeepaliveInterval = 30 * time.Second

// Ping is KeepAlive's ping for a real connection: a global request the server
// is free to reject -- what matters is only whether the round trip completes
// at all, not what it answers.
func Ping(client *ssh.Client) func() error {
	return func() error {
		_, _, err := client.SendRequest("keepalive@jumpserver-cli", true, nil)
		return err
	}
}

// KeepAlive pings every interval until stop is closed, and reports on done
// the moment a ping fails or does not come back within an interval. This is
// the only bounded signal that a connection is dead: nothing else in
// x/crypto/ssh has a timeout.
//
// ping runs on its own goroutine so a connection that is dead but not yet
// reset cannot wedge the loop: the send would block there until the kernel
// gives up, which is exactly the case this is meant to catch. That goroutine
// may outlive this one, but only until the connection finally errors out.
func KeepAlive(ping func() error, interval time.Duration, stop <-chan struct{}, done chan<- error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	lost := func(err error) {
		// done may already hold a value from the caller's own watcher;
		// either way the caller learns the connection is over.
		select {
		case done <- err:
		default:
		}
	}
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			reply := make(chan error, 1)
			go func() { reply <- ping() }()
			select {
			case <-stop:
				return
			case err := <-reply:
				if err != nil {
					lost(fmt.Errorf("ssh keepalive failed: %w", err))
					return
				}
			case <-time.After(interval):
				lost(errors.New("ssh connection stopped answering keepalives"))
				return
			}
		}
	}
}
