// Package apperrors provides the constant-string sentinel error type used
// across Modulex (see CODING_STANDARDS.md §5).
//
// Declaring sentinels as typed string constants makes them immutable and
// comparable, so they can neither be reassigned nor accidentally compared by
// pointer identity. errors.Is and errors.As work on them as on any error.
package apperrors

// Error is a constant-string error. Declare sentinels as typed constants:
//
//	const ErrNotFound apperrors.Error = "not found"
type Error string

// Error implements the error interface.
func (e Error) Error() string { return string(e) }

// Flatten flattens an error tree built by errors.Join into one string per
// leaf error. For any other non-nil error it returns a single-element slice
// containing err.Error(), and for nil it returns nil.
func Flatten(err error) []string {
	if err == nil {
		return nil
	}
	return appendFlattened(nil, err)
}

func appendFlattened(out []string, err error) []string {
	if err == nil {
		return out
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range joined.Unwrap() {
			out = appendFlattened(out, e)
		}
		return out
	}
	return append(out, err.Error())
}
