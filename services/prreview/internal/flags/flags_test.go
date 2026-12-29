package flags

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

const bulkAnswer = `{"flags":[
 {"key":"review-prompt","variant":"treatment","metadata":{"product":"modulex"}},
 {"key":"other-product","variant":"b","metadata":{"product":"notebook"}},
 {"key":"disabled","reason":"DISABLED","metadata":{"product":"modulex"}},
 {"key":"broken","errorCode":"PARSE_ERROR","variant":"x","metadata":{"product":"modulex"}},
 {"key":"second","variant":"control","metadata":{"product":"modulex"}}
]}`

func TestVariants(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		keys   []string
		want   map[string]string
	}{
		{"only served modulex flags", http.StatusOK, bulkAnswer, nil, map[string]string{"review-prompt": "treatment", "second": "control"}},
		{"keys limit the result", http.StatusOK, bulkAnswer, []string{"second", "missing"}, map[string]string{"second": "control"}},
		{"flagd error status", http.StatusInternalServerError, `{"errorCode":"GENERAL"}`, nil, map[string]string{}},
		{"malformed answer", http.StatusOK, `{"flags":`, nil, map[string]string{}},
		{"trailing data", http.StatusOK, bulkAnswer + "!", nil, map[string]string{}},
		{"two JSON values", http.StatusOK, bulkAnswer + bulkAnswer, nil, map[string]string{}},
		{"trailing whitespace is fine", http.StatusOK, bulkAnswer + "\n ", []string{"second"}, map[string]string{"second": "control"}},
		{"over the size limit", http.StatusOK, bulkAnswer + strings.Repeat(" ", maxBody) + "!", nil, map[string]string{}},
		{"no flags", http.StatusOK, `{"flags":[]}`, nil, map[string]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotKey string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != evaluatePath {
					t.Errorf("request = %s %s, want POST %s", r.Method, r.URL.Path, evaluatePath)
				}
				var in struct {
					Context map[string]string `json:"context"`
				}
				raw, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(raw, &in)
				gotKey = in.Context["targetingKey"]
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer srv.Close()
			c := &Client{BaseURL: srv.URL, Keys: tt.keys, HTTP: srv.Client(), Log: slog.New(slog.DiscardHandler)}
			got := c.Variants(context.Background(), "mediusfy/demo")
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Variants() = %v, want %v", got, tt.want)
			}
			if gotKey != "mediusfy/demo" {
				t.Errorf("targetingKey = %q, want mediusfy/demo", gotKey)
			}
		})
	}
}

func TestVariantsUnreachableAndNil(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close() // nothing listens any more
	c := &Client{BaseURL: srv.URL}
	if got := c.Variants(context.Background(), "k"); len(got) != 0 {
		t.Errorf("unreachable flagd: Variants() = %v, want empty", got)
	}
	var nilClient *Client
	if got := nilClient.Variants(context.Background(), "k"); len(got) != 0 {
		t.Errorf("nil client: Variants() = %v, want empty", got)
	}
}

func TestFromEnv(t *testing.T) {
	tests := []struct {
		name, url, keys string
		wantNil         bool
		wantBase        string
		wantKeys        []string
	}{
		{"unset url means no client", "", "a", true, "", nil},
		{"trailing slash trimmed, keys split", "http://flagd:8016/", " a , ,b", false, "http://flagd:8016", []string{"a", "b"}},
		{"no keys means every flag", "http://flagd:8016", "", false, "http://flagd:8016", nil},
		{"surrounding whitespace trimmed", "  http://flagd:8016/ \n", "", false, "http://flagd:8016", nil},
		{"whitespace-only url means no client", "   ", "a", true, "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("FLAGD_OFREP_URL", tt.url)
			t.Setenv("EXPERIMENT_FLAGS", tt.keys)
			c := FromEnv(nil)
			if (c == nil) != tt.wantNil {
				t.Fatalf("FromEnv() nil = %v, want %v", c == nil, tt.wantNil)
			}
			if c == nil {
				return
			}
			if c.BaseURL != tt.wantBase || !reflect.DeepEqual(c.Keys, tt.wantKeys) || c.HTTP == nil {
				t.Errorf("FromEnv() = %+v, want base %q keys %v and an HTTP client", c, tt.wantBase, tt.wantKeys)
			}
		})
	}
}
