package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestNewJobScheduler(t *testing.T) {
	jsc := newJobScheduler()

	if jsc.byName == nil {
		t.Error(`"byName" map should be initialized`)
	}
}

func TestJobSchedulerUpdate(t *testing.T) {
	jsc := newJobScheduler()

	configRoot := t.TempDir()
	jobDir := filepath.Join(configRoot, "test-job")
	jobPath := filepath.Join(jobDir, jobConfigFileName)

	// Test updating a job with no job file.
	result, _, err := jsc.update(configRoot, jobPath)
	if err == nil {
		t.Error("expected error when updating non-existent job")
	}

	if result != jobsNoChanges {
		t.Errorf(`expected "jobsNoChanges", got %v`, result)
	}
}

func TestJobSchedulerRemove(t *testing.T) {
	jsc := newJobScheduler()

	// Test removing a non-existent job.
	err := jsc.remove("nonexistent")
	if err == nil {
		t.Error("expected error when removing non-existent job")
	}

	// Add a mock job and test removal.
	jsc.byName["test-job"] = JobConfig{}

	err = jsc.remove("test-job")
	if err != nil {
		t.Errorf("unexpected error removing existing job: %v", err)
	}

	if _, exists := jsc.byName["test-job"]; exists {
		t.Error("job should have been removed")
	}
}

func TestJobNameFromPath(t *testing.T) {
	tests := []struct {
		path     string
		expected string
	}{
		{"/path/to/jobdir/config.star", "jobdir"},
		{"jobdir/config.star", "jobdir"},
		{"config.star", "."},
	}

	for _, tt := range tests {
		result := jobNameFromPath(tt.path)
		if result != tt.expected {
			t.Errorf("jobNameFromPath(%q) = %q, want %q", tt.path, result, tt.expected)
		}
	}
}

const testJobConfig = `
command = ["sh", "-c", "echo $FOO"]
notify = "never"

def should_run(**_):
    return False
`

func writeJob(t *testing.T, configRoot, name string, content string) string {
	t.Helper()
	dir := filepath.Join(configRoot, name)
	if err := os.MkdirAll(dir, dirPerms); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, jobConfigFileName)
	if err := os.WriteFile(path, []byte(content), filePerms); err != nil {
		t.Fatal(err)
	}
	return path
}

func names(t *testing.T, jsc *jobScheduler) []string {
	t.Helper()
	jsc.mu.RLock()
	defer jsc.mu.RUnlock()
	out := make([]string, 0, len(jsc.byName))
	for n := range jsc.byName {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func TestScanAddsUpdatesRemoves(t *testing.T) {
	configRoot := t.TempDir()
	jsc := newJobSchedulerFor(configRoot)

	if _, err := jsc.scan(configRoot); err != nil {
		t.Fatal(err)
	}

	// Add a job and a global env.
	writeJob(t, configRoot, "job1", testJobConfig)
	globalEnv := filepath.Join(configRoot, globalEnvFileName)
	if err := os.WriteFile(globalEnv, []byte("FOO=one\n"), filePerms); err != nil {
		t.Fatal(err)
	}

	loaded, err := jsc.scan(configRoot)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(loaded, ",") != "job1" {
		t.Errorf("loaded = %v, want [job1]", loaded)
	}
	if got := jsc.byName["job1"].Env["FOO"]; got != "one" {
		t.Errorf("job1 env FOO = %q, want %q", got, "one")
	}

	// Change global.env: the job reloads with the new value.
	if err := os.WriteFile(globalEnv, []byte("FOO=two\n"), filePerms); err != nil {
		t.Fatal(err)
	}
	if _, err := jsc.scan(configRoot); err != nil {
		t.Fatal(err)
	}
	if got := jsc.byName["job1"].Env["FOO"]; got != "two" {
		t.Errorf("job1 env FOO = %q, want %q", got, "two")
	}

	// Remove the job directory: the next complete scan removes the job.
	if err := os.RemoveAll(filepath.Join(configRoot, "job1")); err != nil {
		t.Fatal(err)
	}
	loaded, err = jsc.scan(configRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 0 {
		t.Errorf("loaded = %v, want none", loaded)
	}
	if got := names(t, jsc); len(got) != 0 {
		t.Errorf("jobs = %v, want none", got)
	}
}

func TestScanKeepsLastGoodConfigOnParseError(t *testing.T) {
	configRoot := t.TempDir()
	path := writeJob(t, configRoot, "job1", testJobConfig)
	jsc := newJobSchedulerFor(configRoot)

	if _, err := jsc.scan(configRoot); err != nil {
		t.Fatal(err)
	}

	// Break the config.
	if err := os.WriteFile(path, []byte("this is not valid starlark\n"), filePerms); err != nil {
		t.Fatal(err)
	}
	loaded, err := jsc.scan(configRoot)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(loaded, ",") != "job1" {
		t.Errorf("loaded = %v, want [job1] kept", loaded)
	}
	if jsc.loadError("job1") == "" {
		t.Error("expected a load error to be recorded for job1")
	}

	// Fix the config: the error clears and the job updates.
	writeJob(t, configRoot, "job1", testJobConfig+"\nqueue = \"fixed\"\n")
	if _, err := jsc.scan(configRoot); err != nil {
		t.Fatal(err)
	}
	if got := jsc.byName["job1"].Queue; got != "fixed" {
		t.Errorf("queue = %q, want %q", got, "fixed")
	}
	if jsc.loadError("job1") != "" {
		t.Errorf("load error not cleared: %q", jsc.loadError("job1"))
	}
}

func TestScanFailureLeavesJobsUnchanged(t *testing.T) {
	configRoot := t.TempDir()
	writeJob(t, configRoot, "job1", testJobConfig)
	jsc := newJobSchedulerFor(configRoot)

	if _, err := jsc.scan(configRoot); err != nil {
		t.Fatal(err)
	}

	// A missing config root is a failed scan, not an empty tree.
	if _, err := jsc.scan(filepath.Join(configRoot, "does-not-exist")); err == nil {
		t.Error("expected error scanning nonexistent root")
	}
	if got := names(t, jsc); strings.Join(got, ",") != "job1" {
		t.Errorf("jobs = %v, want [job1] preserved", got)
	}
}

func TestScanSkipsUnchangedJobs(t *testing.T) {
	configRoot := t.TempDir()
	writeJob(t, configRoot, "job1", testJobConfig)
	jsc := newJobSchedulerFor(configRoot)

	if _, err := jsc.scan(configRoot); err != nil {
		t.Fatal(err)
	}
	first := jsc.byName["job1"]

	if _, err := jsc.scan(configRoot); err != nil {
		t.Fatal(err)
	}
	if jsc.byName["job1"].ShouldRun != first.ShouldRun {
		t.Error("unchanged job was re-evaluated on a later scan")
	}
}
