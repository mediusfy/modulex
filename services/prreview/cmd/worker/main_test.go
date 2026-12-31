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
	tests := []struct {
		name string
		host string
		want bool
	}{
		{name: "hostname", host: "worker.run.app", want: true},
		{name: "hostname with port", host: "localhost:8080", want: true},
		{name: "empty", host: "", want: false},
		{name: "userinfo", host: "user@evil.example", want: false},
		{name: "path", host: "worker.run.app/evil", want: false},
		{name: "query", host: "worker.run.app?x=1", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validTaskHost(tt.host); got != tt.want {
				t.Fatalf("validTaskHost(%q) = %v, want %v", tt.host, got, tt.want)
			}
		})
	}
}

func TestHandleTaskRejectsInvalidHost(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/task", strings.NewReader(`{}`))
	req.Host = "evil.example/path"
	err := handleTask(req, &worker.Worker{}, queue.CloudTasks{})
	if err == nil {
		t.Fatal("handleTask() = nil, want error for invalid Host")
	}
}
