package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestStageRejectsAmbiguousOrUnscopedTargets(t *testing.T) {
	for _, args := range [][]string{
		{"convex", "up", "--aws-profile", "a", "--stage", "preview"},
		{"convex", "status", "--stage", "preview"},
		{"convex", "status", "--stage", "preview", "--gcp-project", "example-project"},
		{"convex", "status", "--stage", "../other", "--aws-profile", "a"},
		{"convex", "status", "--stage", "preview", "--aws-profile", "a", "--gcp-project", "example-project", "--region", "us-central1"},
	} {
		if err := run(args); err == nil {
			t.Fatalf("accepted invalid target: %v", args)
		}
	}
}

func TestStageHealthDoesNotFollowRedirects(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			http.Redirect(w, r, "/login", http.StatusFound)
		}
	}))
	defer s.Close()
	if err := stageHealth(t.Context(), s.URL); err == nil {
		t.Fatal("a login page must not count as a healthy backend")
	}
}

func TestStageHealthDialsFreshConnection(t *testing.T) {
	peers := make(chan string, 2)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peers <- r.RemoteAddr
		w.WriteHeader(http.StatusOK)
	}))
	defer s.Close()
	for range 2 {
		if err := stageHealth(t.Context(), s.URL); err != nil {
			t.Fatal(err)
		}
	}
	if <-peers == <-peers {
		t.Fatal("health probe reused the previous connection")
	}
}
