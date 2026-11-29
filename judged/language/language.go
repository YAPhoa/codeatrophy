// Package language loads the languages judged offers. A language is a
// directory that is the root file system of its jails, normally unpacked
// from an OCI image, holding a manifest and two entrypoints under judge/
// (see docs/judge-engine.md).
package language

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Paths of the contract inside a language's root, relative to it.
const (
	ManifestPath = "judge/language.json"
	CompilePath  = "judge/compile"
	RunPath      = "judge/run"
)

// Step holds the limits of a compile step.
type Step struct {
	TimeLimitMs   int `json:"timeLimitMs"`
	MemoryLimitMb int `json:"memoryLimitMb"`
	Processes     int `json:"processes"`
}

// Run holds what a run needs beyond the item's own limits.
type Run struct {
	MemoryOverheadMb int `json:"memoryOverheadMb"`
	Processes        int `json:"processes"`
}

// Manifest is judge/language.json.
type Manifest struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Version    string            `json:"version"`
	SourceFile string            `json:"sourceFile"`
	Compile    *Step             `json:"compile,omitempty"`
	Run        Run               `json:"run"`
	Env        map[string]string `json:"env"`
}

// Language is a loaded language: its manifest and its root on the host.
type Language struct {
	Manifest
	Root string
}

// Compiled reports whether the language has a compile step.
func (l Language) Compiled() bool { return l.Compile != nil }

// Upper bounds a manifest may ask for.
const (
	maxCompileTimeMs = 60_000
	maxCompileMemMb  = 4096
	maxProcesses     = 256
	maxOverheadMb    = 2048
)

var (
	idRe     = regexp.MustCompile(`^[a-z][a-z0-9]{0,31}$`)
	sourceRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`)
	envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Validate checks a manifest on its own.
func (m Manifest) Validate() error {
	var errs []error
	if !idRe.MatchString(m.ID) {
		errs = append(errs, fmt.Errorf("id %q: lower-case letters and digits, starting with a letter", m.ID))
	}
	if strings.TrimSpace(m.Name) == "" {
		errs = append(errs, errors.New("name is required"))
	}
	if !sourceRe.MatchString(m.SourceFile) || m.SourceFile == "." || m.SourceFile == ".." {
		errs = append(errs, fmt.Errorf("sourceFile %q: a plain file name", m.SourceFile))
	}
	if c := m.Compile; c != nil {
		if c.TimeLimitMs < 1 || c.TimeLimitMs > maxCompileTimeMs {
			errs = append(errs, fmt.Errorf("compile.timeLimitMs: 1 to %d", maxCompileTimeMs))
		}
		if c.MemoryLimitMb < 16 || c.MemoryLimitMb > maxCompileMemMb {
			errs = append(errs, fmt.Errorf("compile.memoryLimitMb: 16 to %d", maxCompileMemMb))
		}
		if c.Processes < 1 || c.Processes > maxProcesses {
			errs = append(errs, fmt.Errorf("compile.processes: 1 to %d", maxProcesses))
		}
	}
	if m.Run.Processes < 1 || m.Run.Processes > maxProcesses {
		errs = append(errs, fmt.Errorf("run.processes: 1 to %d", maxProcesses))
	}
	if m.Run.MemoryOverheadMb < 0 || m.Run.MemoryOverheadMb > maxOverheadMb {
		errs = append(errs, fmt.Errorf("run.memoryOverheadMb: 0 to %d", maxOverheadMb))
	}
	for k, v := range m.Env {
		if !envKeyRe.MatchString(k) || strings.ContainsRune(v, 0) {
			errs = append(errs, fmt.Errorf("env %q: not a valid variable", k))
		}
	}
	return errors.Join(errs...)
}

// LoadDir reads one language from its root directory.
func LoadDir(root string) (Language, error) {
	data, err := os.ReadFile(filepath.Join(root, ManifestPath))
	if err != nil {
		return Language{}, err
	}
	var m Manifest
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return Language{}, fmt.Errorf("%s: %w", ManifestPath, err)
	}
	if err := m.Validate(); err != nil {
		return Language{}, err
	}
	if m.ID != filepath.Base(root) {
		return Language{}, fmt.Errorf("id %q does not match the directory %q", m.ID, filepath.Base(root))
	}
	if err := executable(root, RunPath); err != nil {
		return Language{}, err
	}
	if m.Compile != nil {
		if err := executable(root, CompilePath); err != nil {
			return Language{}, err
		}
	}
	return Language{Manifest: m, Root: root}, nil
}

func executable(root, rel string) error {
	info, err := os.Lstat(filepath.Join(root, rel))
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s: must be an executable file", rel)
	}
	return nil
}

// Problem is a directory that could not be loaded as a language.
type Problem struct {
	Dir string
	Err error
}

// LoadAll loads every language under dir, one per subdirectory. A
// directory that fails its checks is reported and left out; the others
// still load.
func LoadAll(dir string) (map[string]Language, []Problem, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	langs := map[string]Language{}
	var problems []Problem
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		root := filepath.Join(dir, e.Name())
		l, err := LoadDir(root)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				err = fmt.Errorf("no %s: %w", ManifestPath, err)
			}
			problems = append(problems, Problem{Dir: root, Err: err})
			continue
		}
		langs[l.ID] = l
	}
	return langs, problems, nil
}

// Sorted lists the languages by id.
func Sorted(langs map[string]Language) []Language {
	out := make([]Language, 0, len(langs))
	for _, l := range langs {
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
