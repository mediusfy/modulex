package apperrors_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/mediusfy/modulex/apperrors"
)

const (
	errFirst  apperrors.Error = "first failure"
	errSecond apperrors.Error = "second failure"
)

func TestError(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		target     error
		wantMsg    string
		wantIs     bool
		wantAsType bool
	}{
		{
			name:       "message is the constant string",
			err:        errFirst,
			target:     errFirst,
			wantMsg:    "first failure",
			wantIs:     true,
			wantAsType: true,
		},
		{
			name:       "different sentinels do not match",
			err:        errFirst,
			target:     errSecond,
			wantMsg:    "first failure",
			wantIs:     false,
			wantAsType: true,
		},
		{
			name:       "wrapped sentinel still matches",
			err:        fmt.Errorf("%w: %v", errSecond, "detail"),
			target:     errSecond,
			wantMsg:    "second failure: detail",
			wantIs:     true,
			wantAsType: true,
		},
		{
			name:       "foreign error is not an apperrors.Error",
			err:        errors.New("plain"),
			target:     errFirst,
			wantMsg:    "plain",
			wantIs:     false,
			wantAsType: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.err.Error(); got != tt.wantMsg {
				t.Errorf("Error() = %q, want %q", got, tt.wantMsg)
			}
			if got := errors.Is(tt.err, tt.target); got != tt.wantIs {
				t.Errorf("errors.Is = %v, want %v", got, tt.wantIs)
			}
			var as apperrors.Error
			if got := errors.As(tt.err, &as); got != tt.wantAsType {
				t.Errorf("errors.As(apperrors.Error) = %v, want %v", got, tt.wantAsType)
			}
		})
	}
}

type sliceUnwrapError []error

func (e sliceUnwrapError) Error() string   { return "slice unwrap" }
func (e sliceUnwrapError) Unwrap() []error { return e }

func TestFlatten(t *testing.T) {
	if got := apperrors.Flatten(nil); got != nil {
		t.Fatalf("Flatten(nil) = %v, want nil", got)
	}
	if got := apperrors.Flatten(errFirst); len(got) != 1 || got[0] != "first failure" {
		t.Fatalf("Flatten(single) = %v, want [first failure]", got)
	}
	joined := errors.Join(errFirst, errSecond)
	got := apperrors.Flatten(joined)
	if len(got) != 2 || got[0] != "first failure" || got[1] != "second failure" {
		t.Fatalf("Flatten(joined) = %v, want [first failure second failure]", got)
	}

	nested := errors.Join(errors.Join(errFirst, errSecond), errors.New("third"))
	gotNested := apperrors.Flatten(nested)
	if len(gotNested) != 3 || gotNested[0] != "first failure" || gotNested[1] != "second failure" || gotNested[2] != "third" {
		t.Fatalf("Flatten(nested) = %v, want [first failure second failure third]", gotNested)
	}

	withNil := sliceUnwrapError{errFirst, nil, errSecond}
	gotWithNil := apperrors.Flatten(withNil)
	if len(gotWithNil) != 2 || gotWithNil[0] != "first failure" || gotWithNil[1] != "second failure" {
		t.Fatalf("Flatten(withNil) = %v, want [first failure second failure]", gotWithNil)
	}
}
