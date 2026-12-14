package ansibleruntime

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	// pythonProbe prints the interpreter's version as major.minor.micro.
	pythonProbe = "import sys; print('%d.%d.%d' % sys.version_info[:3])"
	// venvProbe imports what building a virtual environment with pip in it needs.
	venvProbe = "import venv, ensurepip"
	// probeTimeout bounds one interpreter probe.
	probeTimeout = 30 * time.Second
	// newerCandidates is how many minor versions past a lock's ceiling the automatic search also
	// looks for by name, so a newer versioned interpreter is found when python3 is an older one.
	newerCandidates = 2
)

// pythonVersionPattern matches the version pythonProbe prints.
var pythonVersionPattern = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+)$`)

// python is an interpreter an install builds its environment with.
type python struct {
	// Path is the interpreter's path.
	Path string
	// Version is its version, such as 3.12.3.
	Version string
}

// pythonFit is where an interpreter's version sits against a lock's Python range.
type pythonFit int

const (
	// pythonRefused is not a Python 3, or is older than the lock's floor.
	pythonRefused pythonFit = iota
	// pythonSupported is inside the lock's range.
	pythonSupported
	// pythonNewer is past the lock's ceiling: a Python the release has not declared support for.
	pythonNewer
)

// pythonCandidates returns the interpreters tried, in order, when none is named: python3, then each
// python3.N in the lock's range, newest first, then a few python3.N past its ceiling.
func pythonCandidates(lock *Lock) []string {
	out := []string{"python3"}
	ceiling := pythonMinor(lock.PythonMax)
	for n := ceiling; n >= pythonMinor(lock.PythonMin) && n >= 0; n-- {
		out = append(out, fmt.Sprintf("python3.%d", n))
	}
	for n := ceiling + 1; ceiling >= 0 && n <= ceiling+newerCandidates; n++ {
		out = append(out, fmt.Sprintf("python3.%d", n))
	}
	return out
}

// findPython returns an interpreter to build the lock's release with: the one named, when one is,
// and otherwise the first candidate on PATH inside the lock's Python range.
//
// The floor is hard and the ceiling is soft. ansible-core's Requires-Python is only a floor, and the
// ceiling is the newest Python its classifiers name, which trails every Python release. Homebrew's
// plain python moved past it, and refusing that interpreter outright stopped installs on a Python
// the release may well run on. So the search prefers an interpreter inside the range and falls back
// to a newer one only when it finds none, and a named interpreter past the ceiling is used as given.
// The install warns in both cases. The error states the range the release needs and every
// interpreter that was found below it.
func findPython(ctx context.Context, named string, lock *Lock) (*python, error) {
	need := fmt.Sprintf("ansible-core %s runs on Python %s to %s", lock.Release, lock.PythonMin,
		lock.PythonMax)
	candidates := pythonCandidates(lock)
	if named != "" {
		candidates = []string{named}
	}
	var found []string
	var newer *python
	for _, c := range candidates {
		path, err := exec.LookPath(c)
		if err != nil {
			if named != "" {
				return nil, fmt.Errorf("%w: %s, and %s was not found", ErrPython, need, named)
			}
			continue
		}
		// The interpreter is resolved once, so the one probed is the one the environment is built
		// with, whatever a symlink or an alternatives switch points at later.
		if real, err := filepath.EvalSymlinks(path); err == nil {
			if abs, err := filepath.Abs(real); err == nil {
				path = abs
			}
		}
		version, err := probe(ctx, path, pythonProbe)
		if err != nil {
			found = append(found, fmt.Sprintf("%s did not report its version (%v)", path, err))
			continue
		}
		switch pythonFitFor(version, lock) {
		case pythonRefused:
			found = append(found, fmt.Sprintf("%s is Python %s", path, version))
		case pythonNewer:
			if newer == nil {
				newer = &python{Path: path, Version: version}
			}
		case pythonSupported:
			return withVenv(ctx, &python{Path: path, Version: version})
		}
	}
	if newer != nil {
		return withVenv(ctx, newer)
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("%w: %s, and no python3 was found on PATH. Install Python %s to %s, "+
			"or name an interpreter with --python", ErrPython, need, lock.PythonMin, lock.PythonMax)
	}
	return nil, fmt.Errorf("%w: %s, and none was found: %s. Install Python %s to %s, or name an "+
		"interpreter with --python", ErrPython, need, strings.Join(found, ", "), lock.PythonMin,
		lock.PythonMax)
}

// withVenv returns py when it can build a virtual environment, and otherwise an error naming the
// package that adds the missing modules.
func withVenv(ctx context.Context, py *python) (*python, error) {
	if _, err := probe(ctx, py.Path, venvProbe); err != nil {
		return nil, fmt.Errorf("%w: Python %s at %s cannot build a virtual environment, because its "+
			"venv or ensurepip module is missing. On Debian and Ubuntu, install the "+
			"python%s-venv package", ErrPython, py.Version, py.Path, minorOf(py.Version))
	}
	return py, nil
}

// probe runs the interpreter at path, isolated and in the install's environment, with code and
// returns what it printed, trimmed.
func probe(ctx context.Context, path, code string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "-I", "-c", code)
	cmd.Env = installEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// pythonFitFor reports where version, as major.minor.micro, sits against the lock's Python range.
func pythonFitFor(version string, lock *Lock) pythonFit {
	m := pythonVersionPattern.FindStringSubmatch(version)
	if m == nil || m[1] != "3" {
		return pythonRefused
	}
	n := pythonMinor("3." + m[2])
	switch {
	case n < pythonMinor(lock.PythonMin):
		return pythonRefused
	case n > pythonMinor(lock.PythonMax):
		return pythonNewer
	default:
		return pythonSupported
	}
}

// newerPythonWarning is the line an install prints when it builds with a Python past the lock's
// ceiling.
func newerPythonWarning(version string, lock *Lock) string {
	return fmt.Sprintf("Warning: ansible-core %s has not declared support for Python %s yet, only "+
		"%s to %s. Installing with Python %s anyway. If the install or a run fails on it, install "+
		"Python %s and pass --python python%s.\n", lock.Release, minorOf(version), lock.PythonMin,
		lock.PythonMax, version, lock.PythonMax, lock.PythonMax)
}
