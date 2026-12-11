package main

import "testing"

func TestRESTServerBindsIPv4Loopback(t *testing.T) {
	server := newRESTServer(nil, nil, 8080)
	if server.Addr != "127.0.0.1:8080" {
		t.Fatalf("REST server bind address = %q, want 127.0.0.1:8080", server.Addr)
	}
}
