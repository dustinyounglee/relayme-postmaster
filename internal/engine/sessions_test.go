package engine

import (
	"net"
	"testing"
)

func TestRevokeDuringLogin(t *testing.T) {
	var s sessions
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	bind, release := s.track(conn, nil)
	defer release()
	s.revoke("alice")
	if bind("alice") {
		t.Fatal("stale authentication survived password rotation")
	}
	if !bind("bob") {
		t.Fatal("unrelated account rejected")
	}
	if bind("alice") {
		t.Fatal("changed identity")
	}
}
