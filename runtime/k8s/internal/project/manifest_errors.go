package project

import (
	"errors"
	"fmt"
	"sort"
)

// FieldError is an ErrManifest that names the manifest field a validator
// refused and the rule it breaks, for example
// "verification.timeoutSeconds 1200 is outside 30..600" (issue #1839). An
// operator must be able to correct a refused manifest without reading the
// validators' source.
//
// A reason holds only field names, reviewed bounds and integer values (a
// timeout, a count, a port). It never holds a string value from the manifest:
// an environment value, an argument, an image or a path may carry a secret or
// arbitrary bytes, and the installer prints the reason.
type FieldError struct {
	Field  string
	Reason string
}

func (e *FieldError) Error() string { return ErrManifest.Error() + ": " + e.Field + " " + e.Reason }

// Unwrap keeps errors.Is(err, ErrManifest) true for every field error.
func (e *FieldError) Unwrap() error { return ErrManifest }

// invalid returns a FieldError. Callers pass only reviewed constants and
// integers as arguments (see FieldError).
func invalid(field, format string, args ...any) error {
	return &FieldError{Field: field, Reason: fmt.Sprintf(format, args...)}
}

// asField names field as the subject of a helper's refusal (cleanPath, validGlob,
// ValidateToolchainRoot), keeping the helper's reason. An error that is not a
// FieldError (a reviewed sentinel) is returned unchanged.
func asField(field string, err error) error {
	var fieldErr *FieldError
	if err == nil || !errors.As(err, &fieldErr) {
		return err
	}
	return &FieldError{Field: field, Reason: fieldErr.Reason}
}

// outside is the reason of an integer outside its inclusive bounds.
func outside(field string, value, low, high int) error {
	return invalid(field, "%d is outside %d..%d", value, low, high)
}

// sizeErr is the reason of a list or map whose length is outside its bounds.
func sizeErr(field string, n, low, high int) error {
	return invalid(field, "has %d entries; it needs %d..%d", n, low, high)
}

// maxNamedKeyBytes bounds a map key that a refusal names.
const maxNamedKeyBytes = 64

// keyField names a map entry by its key, which the caller has already
// checked against a reviewed character set (an environment variable name, a
// tekton.modules directory). A longer key is named by its length only.
func keyField(prefix, key string) string {
	if len(key) > maxNamedKeyBytes {
		return fmt.Sprintf("%s[a key of %d bytes]", prefix, len(key))
	}
	return prefix + "." + key
}

// sortedKeys returns a map's keys in order, so the entry a refusal names does
// not depend on map iteration order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
