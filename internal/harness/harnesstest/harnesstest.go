// Package harnesstest installs a fake harness executable on PATH for tests. The fake
// records its arguments, stdin and environment, and replays recorded outputs from
// internal/harness/testdata.
package harnesstest

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// Output is what one invocation of the fake prints.
type Output struct {
	// Fixture names a file in internal/harness/testdata to print on stdout.
	Fixture string
	// Stdout is printed when Fixture is empty.
	Stdout   string
	Stderr   string
	ExitCode int
	// Sleep delays the output, in seconds, for timeout tests.
	Sleep string
}

// Fake is an installed fake harness.
type Fake struct {
	Directory string
	t         testing.TB
}

// TestdataDirectory is the absolute path of internal/harness/testdata.
func TestdataDirectory() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "testdata")
}

// Install puts a fake executable called name first on PATH. Invocation n prints outputs[n-1].
func Install(t testing.TB, name string, outputs ...Output) *Fake {
	t.Helper()
	directory := t.TempDir()
	script, readError := os.ReadFile(filepath.Join(TestdataDirectory(), "fake-harness.sh"))
	if readError != nil {
		t.Fatalf("read fake harness: %v", readError)
	}
	if writeError := os.WriteFile(filepath.Join(directory, name), script, 0o755); writeError != nil {
		t.Fatalf("write fake harness: %v", writeError)
	}
	outputDirectory := filepath.Join(directory, "outputs")
	if makeError := os.MkdirAll(outputDirectory, 0o755); makeError != nil {
		t.Fatalf("create outputs: %v", makeError)
	}
	for index, output := range outputs {
		run := strconv.Itoa(index + 1)
		stdout := []byte(output.Stdout)
		if output.Fixture != "" {
			fixture, fixtureError := os.ReadFile(filepath.Join(TestdataDirectory(), output.Fixture))
			if fixtureError != nil {
				t.Fatalf("read fixture %s: %v", output.Fixture, fixtureError)
			}
			stdout = fixture
		}
		write(t, filepath.Join(outputDirectory, run+".out"), string(stdout))
		write(t, filepath.Join(outputDirectory, run+".err"), output.Stderr)
		write(t, filepath.Join(outputDirectory, run+".exit"), strconv.Itoa(output.ExitCode))
		if output.Sleep != "" {
			write(t, filepath.Join(outputDirectory, run+".sleep"), output.Sleep)
		}
	}
	t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
	return &Fake{Directory: directory, t: t}
}

func write(t testing.TB, path, content string) {
	t.Helper()
	if writeError := os.WriteFile(path, []byte(content), 0o644); writeError != nil {
		t.Fatalf("write %s: %v", path, writeError)
	}
}

// Runs is how many times the fake was invoked.
func (fake *Fake) Runs() int {
	content, readError := os.ReadFile(filepath.Join(fake.Directory, "count"))
	if readError != nil {
		return 0
	}
	count, _ := strconv.Atoi(strings.TrimSpace(string(content)))
	return count
}

// Arguments returns the arguments of invocation run, counted from 1.
func (fake *Fake) Arguments(run int) []string {
	content := fake.read("arguments", run)
	return strings.Split(strings.TrimSuffix(content, "\n"), "\n")
}

// Stdin returns what invocation run read on stdin.
func (fake *Fake) Stdin(run int) string {
	return fake.read("stdin", run)
}

// WorkingDirectory returns the working directory of invocation run.
func (fake *Fake) WorkingDirectory(run int) string {
	return strings.TrimSpace(fake.read("working-directory", run))
}

// Environment returns the environment of invocation run.
func (fake *Fake) Environment(run int) map[string]string {
	variables := map[string]string{}
	for _, line := range strings.Split(fake.read("environment", run), "\n") {
		if name, value, found := strings.Cut(line, "="); found {
			variables[name] = value
		}
	}
	return variables
}

func (fake *Fake) read(kind string, run int) string {
	fake.t.Helper()
	content, readError := os.ReadFile(filepath.Join(fake.Directory, kind+"."+strconv.Itoa(run)))
	if readError != nil {
		fake.t.Fatalf("read %s of run %d: %v", kind, run, readError)
	}
	return string(content)
}

// ArgumentFollowing returns the argument after flag, or "" when flag is absent.
func ArgumentFollowing(arguments []string, flag string) string {
	for index, argument := range arguments {
		if argument == flag && index+1 < len(arguments) {
			return arguments[index+1]
		}
	}
	return ""
}

// Contains reports whether arguments include value.
func Contains(arguments []string, value string) bool {
	for _, argument := range arguments {
		if argument == value {
			return true
		}
	}
	return false
}
