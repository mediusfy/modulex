package contract

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestLoad covers the outcomes Load distinguishes via (*Contract, error)
// — absent file (nil, nil), present-but-unparseable (nil, *ParseError), and
// present-and-parsed (c, nil) — plus the bad-root case.
func TestLoad(t *testing.T) {
	tests := []struct {
		name         string
		yaml         string // written as root/FileName; skipped if writeFile is false
		writeFile    bool
		badRoot      bool // root itself does not exist
		wantPresent  bool
		wantParseErr bool
		wantProtPath []string
	}{
		{
			name:        "absent file is not an error",
			writeFile:   false,
			wantPresent: false,
		},
		{
			name:         "present but unparseable returns ParseError",
			writeFile:    true,
			yaml:         "protected_paths: [oops\n",
			wantPresent:  true,
			wantParseErr: true,
		},
		{
			name:         "present and parsed returns the contract",
			writeFile:    true,
			yaml:         "schema_version: \"1.0.0\"\nprotected_paths:\n  - go.mod\n",
			wantPresent:  true,
			wantProtPath: []string{"go.mod"},
		},
		{
			name:        "root itself missing is reported as absent, not an error",
			badRoot:     true,
			wantPresent: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if tt.badRoot {
				root = filepath.Join(root, "does-not-exist")
			} else if tt.writeFile {
				if err := os.WriteFile(filepath.Join(root, FileName), []byte(tt.yaml), 0o644); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
			}

			c, err := Load(root)
			checkLoadResult(t, c, err, tt.wantPresent, tt.wantParseErr, tt.wantProtPath)
		})
	}
}

// TestLoad_SymlinkToUnboundedSource guards against the OOM in issue #184:
// a contract path that is a symlink to an unbounded device like /dev/zero
// must be rejected via the Lstat regular-file check before any read is
// attempted, rather than followed and read without a size cap.
func TestLoad_SymlinkToUnboundedSource(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("/dev/zero is not available on windows")
	}
	if _, err := os.Stat("/dev/zero"); err != nil {
		t.Skipf("/dev/zero not available: %v", err)
	}

	root := t.TempDir()
	if err := os.Symlink("/dev/zero", filepath.Join(root, FileName)); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	c, err := Load(root)
	if c != nil {
		t.Errorf("c = %+v, want nil", c)
	}
	if err == nil {
		t.Fatal("err = nil, want a non-regular-file error")
	}
	if !strings.Contains(err.Error(), "non-regular file") {
		t.Errorf("err = %v, want it to mention the file is not regular", err)
	}
}

// TestLoad_OversizedFileIsRejected guards against the size half of issue
// #184: even a plain regular file that exceeds maxFileSize must be
// rejected rather than fully buffered into memory.
func TestLoad_OversizedFileIsRejected(t *testing.T) {
	root := t.TempDir()
	oversized := strings.Repeat("a", maxFileSize+1)
	if err := os.WriteFile(filepath.Join(root, FileName), []byte(oversized), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	c, err := Load(root)
	if c != nil {
		t.Errorf("c = %+v, want nil", c)
	}
	if err == nil {
		t.Fatal("err = nil, want a size-limit error")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("err = %v, want it to mention the size limit", err)
	}
}

func checkLoadResult(t *testing.T, c *Contract, err error, wantPresent, wantParseErr bool, wantProtPath []string) {
	t.Helper()
	var parseErr *ParseError
	isParseErr := errors.As(err, &parseErr)
	if isParseErr != wantParseErr {
		t.Errorf("errors.As(*ParseError) = %v (err=%v), want %v", isParseErr, err, wantParseErr)
	}
	if wantParseErr || !wantPresent {
		if c != nil {
			t.Errorf("c = %+v, want nil", c)
		}
		if !wantPresent && err != nil {
			t.Errorf("err = %v, want nil for absent contract", err)
		}
		return
	}
	if err != nil {
		t.Fatalf("unexpected err = %v", err)
	}
	if c == nil {
		t.Fatal("c = nil, want a parsed contract")
	}
	if len(c.ProtectedPaths) != len(wantProtPath) {
		t.Fatalf("ProtectedPaths = %v, want %v", c.ProtectedPaths, wantProtPath)
	}
	for i, p := range wantProtPath {
		if c.ProtectedPaths[i] != p {
			t.Errorf("ProtectedPaths[%d] = %q, want %q", i, c.ProtectedPaths[i], p)
		}
	}
}

func TestInspect(t *testing.T) {
	tests := []struct {
		name        string
		content     string
		write       bool
		wantPresent bool
		wantParse   bool
		wantValid   bool
	}{
		{name: "absent", write: false, wantPresent: false},
		{name: "parse error", content: "schema_version: [not valid: yaml", write: true, wantPresent: true, wantParse: true},
		{name: "validation error", content: "schema_version: \"1.0.0\"\n", write: true, wantPresent: true, wantValid: false},
		{name: "valid", content: "schema_version: \"1.0.0\"\nprojects:\n  - name: app\n    path: .\n", write: true, wantPresent: true, wantValid: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.write {
				if err := os.WriteFile(filepath.Join(dir, FileName), []byte(tt.content), 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
			}
			diag, err := Inspect(dir)
			if err != nil {
				t.Fatalf("Inspect() unexpected error = %v", err)
			}
			if diag.Present != tt.wantPresent {
				t.Fatalf("Present = %v, want %v", diag.Present, tt.wantPresent)
			}
			if !tt.wantPresent {
				return
			}
			if (diag.ParseError != nil) != tt.wantParse {
				t.Fatalf("ParseError = %v, wantParse = %v", diag.ParseError, tt.wantParse)
			}
			if tt.wantParse {
				return
			}
			if diag.Contract == nil {
				t.Fatal("Contract = nil, want non-nil")
			}
			if (diag.ValidationError == nil) != tt.wantValid {
				t.Fatalf("ValidationError = %v, wantValid = %v", diag.ValidationError, tt.wantValid)
			}
		})
	}
}
