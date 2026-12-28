package contract

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// FileName is the well-known repository contract file name, per
// docs/planning/agent-repository-contract-guide.md. Every adapter that
// reads modulex.agent.yaml (the `modulex agent` CLI, the MCP server, the
// hosted PR-review worker) uses this constant and Load below, so a future
// change to how the contract is located or parsed has exactly one place to
// land instead of drifting across independently hand-rolled copies.
const FileName = "modulex.agent.yaml"

// maxFileSize caps how many bytes Load will read from FileName. Without a
// cap, a contract path that is (or is a symlink to) an unbounded source
// like /dev/zero can OOM the reading process. 1 MiB is far larger than any
// legitimate contract file.
const maxFileSize = 1 << 20 // 1 MiB

// ParseError indicates that FileName exists and was read, but failed to
// unmarshal as YAML into Contract's shape. Callers can distinguish a
// present-but-malformed contract from an I/O or regular-file error via
// errors.As(err, &parseErr).
type ParseError struct {
	Err error
}

func (e *ParseError) Error() string {
	return fmt.Sprintf("parsing %s: %v", FileName, e.Err)
}

func (e *ParseError) Unwrap() error {
	return e.Err
}

// Load reads <root>/FileName and unmarshals it into a Contract. It never
// calls Validate — schema validation is a separate, caller-chosen step
// (some callers want a hard failure on an invalid contract, some want to
// report validation errors softly; see Contract.Validate), and some
// callers don't want it at all (a contract that fails validation for some
// unrelated reason can still declare protected paths that must be
// enforced).
//
// Return states:
//   - (nil, nil): FileName does not exist (including when root itself does not
//     exist; callers that must distinguish them stat root before calling Load).
//   - (nil, *ParseError): FileName exists and was read, but failed YAML parsing.
//   - (nil, err): FileName could not be read (permission error, symlink/FIFO/
//     device rather than a regular file, or exceeds maxFileSize).
//   - (c, nil): FileName was read and parsed; c is non-nil.
func Load(root string) (*Contract, error) {
	path := filepath.Join(root, FileName)

	// Lstat, not Stat: a symlink's own mode is never IsRegular, so this
	// rejects a symlink to /dev/zero, a FIFO, or any other special file
	// without following it — the read below never touches the target.
	info, statErr := os.Lstat(path)
	if errors.Is(statErr, os.ErrNotExist) {
		return nil, nil
	}
	if statErr != nil {
		return nil, fmt.Errorf("reading %s: %w", FileName, statErr)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("reading %s: %w (mode %v)", FileName, ErrNotRegularFile, info.Mode())
	}

	f, openErr := os.Open(path)
	if errors.Is(openErr, os.ErrNotExist) {
		return nil, nil
	}
	if openErr != nil {
		return nil, fmt.Errorf("reading %s: %w", FileName, openErr)
	}
	defer func() { _ = f.Close() }()

	data, readErr := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if readErr != nil {
		return nil, fmt.Errorf("reading %s: %w", FileName, readErr)
	}
	if len(data) > maxFileSize {
		return nil, fmt.Errorf("reading %s: %w (%d bytes)", FileName, ErrFileTooLarge, maxFileSize)
	}

	return Unmarshal(data)
}

// Unmarshal parses data — the contents of a FileName file — into a
// Contract. Load uses this after reading the file from the working tree;
// a caller that obtains the file's bytes some other way (e.g. `git show
// <ref>:<FileName>`, to read the contract as it existed at a specific git
// ref rather than the current working tree) can call this directly.
func Unmarshal(data []byte) (*Contract, error) {
	var parsed Contract
	if err := yaml.Unmarshal(data, &parsed); err != nil {
		return nil, &ParseError{Err: err}
	}
	return &parsed, nil
}

// Diagnostic describes the state of <root>/FileName for diagnostic callers
// (such as `modulex agent doctor` and `read_contract`) that distinguish
// "absent", "unparseable YAML", "parsed but invalid", and "valid" without
// turning parse or validation problems into I/O errors.
type Diagnostic struct {
	Present         bool
	Contract        *Contract
	ParseError      error
	ValidationError error
}

// Inspect loads <root>/FileName and validates it if present, returning a
// Diagnostic describing all four states above. Only genuine I/O failures
// (other than absence) return a non-nil error.
func Inspect(root string) (Diagnostic, error) {
	c, err := Load(root)
	if err != nil {
		var parseErr *ParseError
		if errors.As(err, &parseErr) {
			return Diagnostic{Present: true, ParseError: err}, nil
		}
		return Diagnostic{}, err
	}
	if c == nil {
		return Diagnostic{Present: false}, nil
	}
	return Diagnostic{
		Present:         true,
		Contract:        c,
		ValidationError: c.Validate(),
	}, nil
}
