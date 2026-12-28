package githubauth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestParsePrivateKey(t *testing.T) {
	key := testKey(t)
	pkcs1 := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	pkcs8Bytes, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8 := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8Bytes})

	tests := []struct {
		name    string
		pem     []byte
		wantErr bool
	}{
		{name: "PKCS#1 (GitHub App default)", pem: pkcs1},
		{name: "PKCS#8", pem: pkcs8},
		{name: "not PEM", pem: []byte("garbage"), wantErr: true},
		{name: "empty", pem: nil, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParsePrivateKey(tt.pem)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestRejectUndersizedAppKey(t *testing.T) {
	// A 2047-bit key occupies as many bytes as a 2048-bit key.
	key, err := rsa.GenerateKey(rand.Reader, 2047)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, block := range []pem.Block{
		{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)},
		{Type: "PRIVATE KEY", Bytes: pkcs8},
	} {
		t.Run(block.Type, func(t *testing.T) {
			got, err := ParsePrivateKey(pem.EncodeToMemory(&block))
			if got != nil || !errors.Is(err, ErrInvalidPrivateKey) {
				t.Fatalf("expected rejection of undersized key, got error %v", err)
			}
		})
	}
}

func TestInstallationTokenRejectsInvalidSigningKey(t *testing.T) {
	for _, tt := range []struct {
		name string
		key  *rsa.PrivateKey
	}{
		{name: "missing key"},
		{name: "missing modulus", key: &rsa.PrivateKey{}},
		{name: "undersized modulus", key: &rsa.PrivateKey{PublicKey: rsa.PublicKey{N: big.NewInt(3)}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := &AppAuth{AppID: "42", PrivateKey: tt.key}
			token, err := a.InstallationToken(t.Context(), 42, "mediusfy", "demo")
			if token != "" || !errors.Is(err, ErrInvalidPrivateKey) {
				t.Fatalf("expected no token and ErrInvalidPrivateKey, got error %v", err)
			}
		})
	}
}

// sha256DigestInfoPrefix is the DER DigestInfo header for SHA-256 from
// RFC 8017 section 9.2, note 1.
var sha256DigestInfoPrefix = []byte{
	0x30, 0x31, 0x30, 0x0d, 0x06, 0x09, 0x60, 0x86, 0x48, 0x01,
	0x65, 0x03, 0x04, 0x02, 0x01, 0x05, 0x00, 0x04, 0x20,
}

// isRS256 reports whether sig is a valid RSASSA-PKCS1-v1_5/SHA-256
// signature of signingInput under pub. It rebuilds the EMSA-PKCS1-v1_5
// encoding from RFC 8017 directly, so the check does not depend on the
// stdlib call appJWT uses to sign.
func isRS256(pub *rsa.PublicKey, signingInput string, sig []byte) bool {
	k := pub.Size()
	if len(sig) != k {
		return false
	}
	digest := sha256.Sum256([]byte(signingInput))
	tLen := len(sha256DigestInfoPrefix) + len(digest)
	want := make([]byte, 0, k)
	want = append(want, 0x00, 0x01)
	want = append(want, bytes.Repeat([]byte{0xff}, k-tLen-3)...)
	want = append(want, 0x00)
	want = append(want, sha256DigestInfoPrefix...)
	want = append(want, digest[:]...)

	m := new(big.Int).Exp(new(big.Int).SetBytes(sig), big.NewInt(int64(pub.E)), pub.N)
	return bytes.Equal(m.FillBytes(make([]byte, k)), want)
}

func TestAppJWTIsRS256(t *testing.T) {
	key := testKey(t)
	a := &AppAuth{AppID: "42", PrivateKey: key}
	tok, err := a.appJWT(time.Unix(1_700_000_000, 0))
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT has %d parts, want 3", len(parts))
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	header, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	if got := string(header); got != `{"alg":"RS256","typ":"JWT"}` {
		t.Fatalf("header = %s", got)
	}

	tests := []struct {
		name         string
		signingInput string
		want         bool
	}{
		{name: "signature verifies over header.claims", signingInput: parts[0] + "." + parts[1], want: true},
		{name: "tampered claims fail", signingInput: parts[0] + "." + parts[1] + "x", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isRS256(&key.PublicKey, tt.signingInput, sig); got != tt.want {
				t.Fatalf("isRS256 = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestInstallationTokenScopedToInstallation(t *testing.T) {
	tests := []struct {
		name           string
		installationID int64
		respStatus     int
		respBody       string
		want           string
		wantErr        bool
	}{
		{
			name:           "token minted for exactly the requested installation",
			installationID: 42,
			respStatus:     http.StatusCreated,
			respBody:       `{"token": "ghs_scoped"}`,
			want:           "ghs_scoped",
		},
		{
			name:           "GitHub error surfaces",
			installationID: 42,
			respStatus:     http.StatusUnauthorized,
			respBody:       `{"message": "bad jwt"}`,
			wantErr:        true,
		},
		{
			name:           "missing token in response is an error",
			installationID: 42,
			respStatus:     http.StatusCreated,
			respBody:       `{}`,
			wantErr:        true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotPath, gotAuth string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				gotAuth = r.Header.Get("Authorization")
				w.WriteHeader(tt.respStatus)
				_, _ = w.Write([]byte(tt.respBody))
			}))
			defer srv.Close()

			a := &AppAuth{AppID: "1234", PrivateKey: testKey(t), BaseURL: srv.URL, HTTP: srv.Client()}
			token, err := a.InstallationToken(context.Background(), tt.installationID, "mediusfy", "demo")
			if tt.wantErr {
				if err == nil {
					t.Fatal("want error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if token != tt.want {
				t.Fatalf("token %q, want %q", token, tt.want)
			}
			if gotPath != "/app/installations/42/access_tokens" {
				t.Fatalf("path %q not scoped to installation 42", gotPath)
			}
			// The bearer must be a well-formed RS256 App JWT with our issuer.
			jwt, ok := strings.CutPrefix(gotAuth, "Bearer ")
			if !ok {
				t.Fatal("missing bearer authentication")
			}
			parts := strings.Split(jwt, ".")
			if len(parts) != 3 {
				t.Fatalf("JWT has %d parts", len(parts))
			}
			sig, err := base64.RawURLEncoding.DecodeString(parts[2])
			if err != nil || !isRS256(&a.PrivateKey.PublicKey, parts[0]+"."+parts[1], sig) {
				t.Fatal("invalid RS256 signature on installation token request")
			}
			claimsJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
			if err != nil {
				t.Fatal(err)
			}
			var claims struct {
				Iss string `json:"iss"`
				Exp int64  `json:"exp"`
				Iat int64  `json:"iat"`
			}
			if err := json.Unmarshal(claimsJSON, &claims); err != nil {
				t.Fatal(err)
			}
			if claims.Iss != "1234" {
				t.Fatalf("iss %q, want 1234", claims.Iss)
			}
			if lifetime := time.Duration(claims.Exp-claims.Iat) * time.Second; lifetime > 10*time.Minute {
				t.Fatalf("JWT lifetime %s exceeds GitHub's 10m cap", lifetime)
			}
		})
	}
}

// TestInstallationTokenScopedToRepoAndMinimalPermissions is the L10(b)
// regression test: the installation token must be requested scoped down to
// exactly the one repository under review, and to the minimal permission
// set this job needs — not the installation's full, default-scoped grant
// across every repo and permission it has access to.
func TestInstallationTokenScopedToRepoAndMinimalPermissions(t *testing.T) {
	tests := []struct{ name string }{{name: "token scoped to one repo with minimal permissions"}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotBody struct {
				Repositories []string          `json:"repositories"`
				Permissions  map[string]string `json:"permissions"`
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
					t.Fatalf("decoding request body: %v", err)
				}
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"token": "ghs_scoped"}`))
			}))
			defer srv.Close()

			a := &AppAuth{AppID: "1234", PrivateKey: testKey(t), BaseURL: srv.URL, HTTP: srv.Client()}
			if _, err := a.InstallationToken(context.Background(), 42, "mediusfy", "demo"); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(gotBody.Repositories) != 1 || gotBody.Repositories[0] != "demo" {
				t.Fatalf("repositories = %v, want exactly [demo] (the single repo under review, not a broad/default grant)", gotBody.Repositories)
			}
			wantPerms := map[string]string{"contents": "read", "pull_requests": "read", "issues": "write"}
			if len(gotBody.Permissions) != len(wantPerms) {
				t.Fatalf("permissions = %v, want %v (minimal set only)", gotBody.Permissions, wantPerms)
			}
			for k, v := range wantPerms {
				if gotBody.Permissions[k] != v {
					t.Fatalf("permissions[%q] = %q, want %q", k, gotBody.Permissions[k], v)
				}
			}
		})
	}
}

func TestRESTCommenter(t *testing.T) {
	tests := []struct {
		name       string
		call       func(c *RESTCommenter, base string) error
		wantMethod string
		wantPath   string
		respStatus int
		respBody   string
		wantErr    bool
	}{
		{
			name: "create posts to the PR's comments",
			call: func(c *RESTCommenter, _ string) error {
				id, err := c.CreateComment(context.Background(), "tok", "o", "r", 7, "hello")
				if err == nil && id != 99 {
					t.Fatalf("id %d, want 99", id)
				}
				return err
			},
			wantMethod: http.MethodPost,
			wantPath:   "/repos/o/r/issues/7/comments",
			respStatus: http.StatusCreated,
			respBody:   `{"id": 99}`,
		},
		{
			name: "update patches the existing comment",
			call: func(c *RESTCommenter, _ string) error {
				return c.UpdateComment(context.Background(), "tok", "o", "r", 99, "hello again")
			},
			wantMethod: http.MethodPatch,
			wantPath:   "/repos/o/r/issues/comments/99",
			respStatus: http.StatusOK,
			respBody:   `{"id": 99}`,
		},
		{
			name: "find comment returns matching App-owned ID",
			call: func(c *RESTCommenter, _ string) error {
				c.AppID = 123
				id, err := c.FindComment(context.Background(), "tok", "o", "r", 7, "<!-- marker -->")
				if err == nil && id != 42 {
					t.Fatalf("id %d, want 42", id)
				}
				return err
			},
			wantMethod: http.MethodGet,
			wantPath:   "/repos/o/r/issues/7/comments",
			respStatus: http.StatusOK,
			respBody:   `[{"id": 10, "body": "unrelated"}, {"id": 42, "body": "review\n<!-- marker -->", "performed_via_github_app": {"id": 123}}, {"id": 55, "body": "spoof\n<!-- marker -->", "performed_via_github_app": {"id": 999}}]`,
		},
		{
			name: "find comment ignores spoofed marker without App ownership",
			call: func(c *RESTCommenter, _ string) error {
				c.AppID = 123
				id, err := c.FindComment(context.Background(), "tok", "o", "r", 7, "<!-- marker -->")
				if err == nil && id != 0 {
					t.Fatalf("id %d, want 0", id)
				}
				return err
			},
			wantMethod: http.MethodGet,
			wantPath:   "/repos/o/r/issues/7/comments",
			respStatus: http.StatusOK,
			respBody:   `[{"id": 10, "body": "user <!-- marker -->"}, {"id": 11, "body": "other app <!-- marker -->", "performed_via_github_app": {"id": 999}}]`,
		},
		{
			name: "GitHub failure surfaces",
			call: func(c *RESTCommenter, _ string) error {
				_, err := c.CreateComment(context.Background(), "tok", "o", "r", 7, "hello")
				return err
			},
			wantMethod: http.MethodPost,
			wantPath:   "/repos/o/r/issues/7/comments",
			respStatus: http.StatusForbidden,
			respBody:   `{"message": "nope"}`,
			wantErr:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotMethod, gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotMethod, gotPath = r.Method, r.URL.Path
				w.WriteHeader(tt.respStatus)
				_, _ = w.Write([]byte(tt.respBody))
			}))
			defer srv.Close()

			c := &RESTCommenter{BaseURL: srv.URL, HTTP: srv.Client()}
			err := tt.call(c, srv.URL)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if gotMethod != tt.wantMethod || gotPath != tt.wantPath {
				t.Fatalf("%s %s, want %s %s", gotMethod, gotPath, tt.wantMethod, tt.wantPath)
			}
		})
	}
}

func TestRESTCommenter_FindComment_PaginationAndZeroAppID(t *testing.T) {
	t.Run("zero AppID never adopts a comment", func(t *testing.T) {
		c := &RESTCommenter{BaseURL: "http://unused", HTTP: http.DefaultClient}
		id, err := c.FindComment(context.Background(), "tok", "o", "r", 7, "<!-- marker -->")
		if err != nil || id != 0 {
			t.Fatalf("got (%d, %v), want (0, nil)", id, err)
		}
	})

	t.Run("follows Link rel=next across pages", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") == "2" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`[{"id": 200, "body": "page2 <!-- marker -->", "performed_via_github_app": {"id": 123}}]`))
				return
			}
			w.Header().Set("Link", `<`+srv.URL+`/repos/o/r/issues/7/comments?per_page=100&page=2>; rel="next"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[{"id": 100, "body": "page1 <!-- marker -->", "performed_via_github_app": {"id": 123}}]`))
		}))
		defer srv.Close()

		c := &RESTCommenter{BaseURL: srv.URL, HTTP: srv.Client(), AppID: 123}
		id, err := c.FindComment(context.Background(), "tok", "o", "r", 7, "<!-- marker -->")
		if err != nil || id != 200 {
			t.Fatalf("got (%d, %v), want (200, nil)", id, err)
		}
	})

	t.Run("ignores off-origin Link rel=next", func(t *testing.T) {
		var offOriginHit bool
		evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			offOriginHit = true
			w.WriteHeader(http.StatusOK)
		}))
		defer evil.Close()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Link", `<`+evil.URL+`/steal-token>; rel="next"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[{"id": 100, "body": "page1 <!-- marker -->", "performed_via_github_app": {"id": 123}}]`))
		}))
		defer srv.Close()

		c := &RESTCommenter{BaseURL: srv.URL, HTTP: srv.Client(), AppID: 123}
		id, err := c.FindComment(context.Background(), "tok", "o", "r", 7, "<!-- marker -->")
		if err != nil || id != 100 {
			t.Fatalf("got (%d, %v), want (100, nil)", id, err)
		}
		if offOriginHit {
			t.Fatal("off-origin Link rel=next was followed")
		}
	})
}
