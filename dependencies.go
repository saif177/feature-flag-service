package flags

import (
	"errors"
	"fmt"
)

// ErrInvalidDependency is returned when a flag's prerequisite list is
// malformed: empty or duplicate keys, a flag requiring itself, or a
// prerequisite that doesn't exist.
var ErrInvalidDependency = errors.New("invalid flag dependency")

// ErrDependencyCycle is returned when setting prerequisites would make a flag
// (transitively) depend on itself.
var ErrDependencyCycle = errors.New("flag dependency cycle")

// maxDependencyDepth bounds evaluation recursion as a backstop; cycles are
// normally rejected when prerequisites are set.
const maxDependencyDepth = 32

// getFunc looks up a flag by key; it is how evaluation reaches prerequisites
// without caring which storage backend (or cache) is in use.
type getFunc func(key string) (Flag, error)

// validateRequires checks that requires is a legal prerequisite list for key:
// no blanks, duplicates or self-reference, every prerequisite exists, and no
// cycle would be created.
func validateRequires(get getFunc, key string, requires []string) error {
	seen := make(map[string]bool, len(requires))
	for _, r := range requires {
		switch {
		case r == "":
			return fmt.Errorf("%w: empty prerequisite key", ErrInvalidDependency)
		case r == key:
			return fmt.Errorf("%w: %q cannot require itself", ErrInvalidDependency, key)
		case seen[r]:
			return fmt.Errorf("%w: duplicate prerequisite %q", ErrInvalidDependency, r)
		}
		seen[r] = true
		if _, err := get(r); err != nil {
			if errors.Is(err, ErrNotFound) {
				return fmt.Errorf("%w: prerequisite %q does not exist", ErrInvalidDependency, r)
			}
			return err
		}
	}
	// A cycle exists if key is reachable from any of its new prerequisites.
	visited := map[string]bool{}
	var reaches func(from string) (bool, error)
	reaches = func(from string) (bool, error) {
		if from == key {
			return true, nil
		}
		if visited[from] {
			return false, nil
		}
		visited[from] = true
		f, err := get(from)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		for _, r := range f.Requires {
			if ok, err := reaches(r); ok || err != nil {
				return ok, err
			}
		}
		return false, nil
	}
	for _, r := range requires {
		if ok, err := reaches(r); err != nil {
			return err
		} else if ok {
			return fmt.Errorf("%w: %q would depend on itself via %q", ErrDependencyCycle, key, r)
		}
	}
	return nil
}

// evaluateWithDeps evaluates f for ctx, requiring every prerequisite flag to
// evaluate on for the same ctx first. It fails closed: a missing prerequisite
// (e.g. deleted after the dependency was set), a lookup error or a cycle turns
// the flag off.
func evaluateWithDeps(get getFunc, f Flag, ctx Context) bool {
	return evalDeps(get, f, ctx, 0)
}

func evalDeps(get getFunc, f Flag, ctx Context, depth int) bool {
	if !f.Enabled {
		return false
	}
	if depth > maxDependencyDepth {
		return false
	}
	for _, key := range f.Requires {
		dep, err := get(key)
		if err != nil || !evalDeps(get, dep, ctx, depth+1) {
			return false
		}
	}
	return evaluateFlag(f, ctx)
}

// fullyOn reports whether f is enabled at 100% rollout and so are all of its
// prerequisites; it backs IsEnabled, which has no user context.
func fullyOn(get getFunc, f Flag, depth int) bool {
	if !f.Enabled || f.Rollout < 100 || depth > maxDependencyDepth {
		return false
	}
	for _, key := range f.Requires {
		dep, err := get(key)
		if err != nil || !fullyOn(get, dep, depth+1) {
			return false
		}
	}
	return true
}

func cloneStrings(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return append([]string(nil), s...)
}

// SetRequires replaces the flag's prerequisites: it only evaluates on when
// every listed flag also evaluates on for the same context. Pass nil to clear.
func (s *Store) SetRequires(key string, requires []string) error {
	if _, err := s.Get(key); err != nil {
		return err
	}
	if err := validateRequires(s.Get, key, requires); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.flags[key]
	if !ok {
		return ErrNotFound
	}
	f.Requires = cloneStrings(requires)
	s.flags[key] = f
	return nil
}
