package language

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeLang(t *testing.T, dir, id, manifest string, compile bool) string {
	t.Helper()
	root := filepath.Join(dir, id)
	if err := os.MkdirAll(filepath.Join(root, "judge"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ManifestPath), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, RunPath), []byte("#!/bin/sh\nexec ./main\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if compile {
		if err := os.WriteFile(filepath.Join(root, CompilePath), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const cManifest = `{"id":"c","name":"C","version":"GCC 14","sourceFile":"main.c",
 "compile":{"timeLimitMs":10000,"memoryLimitMb":512,"processes":16},
 "run":{"memoryOverheadMb":8,"processes":1},"env":{"PATH":"/usr/bin:/bin"}}`

func TestLoadAll(t *testing.T) {
	dir := t.TempDir()
	writeLang(t, dir, "c", cManifest, true)
	writeLang(t, dir, "python", `{"id":"python","name":"Python","version":"3.12","sourceFile":"main.py",
	 "run":{"memoryOverheadMb":16,"processes":1},"env":{}}`, false)
	// A compiled language without its compile entrypoint is left out.
	writeLang(t, dir, "go", `{"id":"go","name":"Go","version":"1.27","sourceFile":"main.go",
	 "compile":{"timeLimitMs":20000,"memoryLimitMb":1024,"processes":64},"run":{"memoryOverheadMb":16,"processes":16},"env":{}}`, false)
	if err := os.Mkdir(filepath.Join(dir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	langs, problems, err := LoadAll(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(langs) != 2 || !langs["c"].Compiled() || langs["python"].Compiled() {
		t.Fatalf("langs = %+v", langs)
	}
	if len(problems) != 2 {
		t.Fatalf("problems = %+v", problems)
	}
	if got := Sorted(langs); got[0].ID != "c" || got[1].ID != "python" {
		t.Fatalf("sorted = %v, %v", got[0].ID, got[1].ID)
	}
}

func TestLoadDirRejects(t *testing.T) {
	cases := map[string]struct {
		id, manifest, want string
	}{
		"unknown field":  {"c", strings.Replace(cManifest, `"name"`, `"nmae":"x","name"`, 1), "unknown field"},
		"id mismatch":    {"cc", cManifest, "does not match"},
		"path in source": {"c", strings.Replace(cManifest, `"main.c"`, `"../main.c"`, 1), "sourceFile"},
		"no processes":   {"c", strings.Replace(cManifest, `"processes":1}`, `"processes":0}`, 1), "run.processes"},
		"bad env":        {"c", strings.Replace(cManifest, `"PATH"`, `"A-B"`, 1), "env"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			root := writeLang(t, t.TempDir(), tc.id, tc.manifest, true)
			_, err := LoadDir(root)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestLoadDirNeedsExecutableRun(t *testing.T) {
	root := writeLang(t, t.TempDir(), "c", cManifest, true)
	if err := os.Chmod(filepath.Join(root, RunPath), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDir(root); err == nil || !strings.Contains(err.Error(), "executable") {
		t.Fatalf("err = %v", err)
	}
}
