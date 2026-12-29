package bootstrap

import (
	"encoding/json"
	"net/http"
	"os"
)

// Release identifies the running build for GET /version and the X-Release
// header (mediusfy deploy-versioning convention: version YYYY.MM.DD-<shortsha>).
type Release struct {
	Service string `json:"service"`
	Version string `json:"version"`
	SHA     string `json:"sha"`
	Variant string `json:"variant"`
}

// current is set once by Run, before any server starts, so handlers only read it.
var current = Release{}

// ReleaseFromEnv reads RELEASE_VERSION, RELEASE_SHA and RELEASE_VARIANT, which
// the image bakes in at build time; unset values stay empty.
func ReleaseFromEnv(service string) Release {
	return Release{
		Service: service,
		Version: os.Getenv("RELEASE_VERSION"),
		SHA:     os.Getenv("RELEASE_SHA"),
		Variant: os.Getenv("RELEASE_VARIANT"),
	}
}

// AddVersion registers GET /version on mux, answering rel as JSON.
func AddVersion(mux *http.ServeMux, rel Release) {
	body, _ := json.Marshal(rel) // a struct of strings always marshals
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(body)
	})
}

// WithRelease sets X-Release on every response when rel has a version.
func WithRelease(h http.Handler, rel Release) http.Handler {
	if rel.Version == "" {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Release", rel.Version)
		h.ServeHTTP(w, r)
	})
}
