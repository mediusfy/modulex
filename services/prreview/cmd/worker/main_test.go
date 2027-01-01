package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mediusfy/modulex/services/prreview/queue"
	"github.com/mediusfy/modulex/services/prreview/worker"
)

func TestValidTaskHost(t *testing.T) {
	allowed, err := parseAllowedHosts("worker.run.app, localhost:8080")
	if err != nil {
		t.Fatalf("parseAllowedHosts() unexpected error: %v", err)
	}
	delimiterOnly := map[string]struct{}{}
	tests := []struct {
		name    string
		host    string
		allowed map[string]struct{}
		want    bool
	}{
		{name: "hostname", host: "worker.run.app", want: true},
		{name: "hostname with port", host: "localhost:8080", want: true},
		{name: "empty", host: "", want: false},
		{name: "userinfo", host: "user@evil.example", want: false},
		{name: "path", host: "worker.run.app/evil", want: false},
		{name: "query", host: "worker.run.app?x=1", want: false},
		{name: "allowlist match", host: "worker.run.app", allowed: allowed, want: true},
		{name: "allowlist case-insensitive match", host: "Worker.Run.App", allowed: allowed, want: true},
		{name: "allowlist mismatch", host: "evil.example", allowed: allowed, want: false},
		{name: "delimiter-only allowlist rejects", host: "worker.run.app", allowed: delimiterOnly, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validTaskHost(tt.host, tt.allowed); got != tt.want {
				t.Fatalf("validTaskHost(%q) = %v, want %v", tt.host, got, tt.want)
			}
		})
	}
}

func TestParseAllowedHostsRejectsDelimiterOnly(t *testing.T) {
	if _, err := parseAllowedHosts(", ,"); err == nil {
		t.Fatal("parseAllowedHosts(\", ,\") = nil, want error")
	}
	if hosts, err := parseAllowedHosts("   "); err != nil || hosts != nil {
		t.Fatalf("parseAllowedHosts(\"   \") = (%v, %v), want (nil, nil)", hosts, err)
	}
}

func TestHandleTaskRejectsInvalidHost(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/task", strings.NewReader(`{}`))
	req.Host = "evil.example/path"
	err := handleTask(req, &worker.Worker{}, queue.CloudTasks{}, nil)
	if err == nil {
		t.Fatal("handleTask() = nil, want error for invalid Host")
	}
}
