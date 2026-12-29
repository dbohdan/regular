package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestJobRunnerDB(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "jobrunnerdb-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Open a test database.
	db, err := openAppDB(tmpDir)
	if err != nil {
		t.Fatalf("Failed to open database: %v", err)
	}
	defer db.close()

	// Test saving and retrieving a completed job.
	jobName := "test-job"
	now := time.Now()
	completed := CompletedJob{
		Error:      "test error",
		ExitStatus: 1,
		Started:    now.Add(-time.Minute),
		Finished:   now,
	}

	// Create test log files.
	logDir := filepath.Join(tmpDir, "logs")
	if err := os.MkdirAll(logDir, dirPerms); err != nil {
		t.Fatalf("Failed to create log directory: %v", err)
	}

	stdoutPath := filepath.Join(logDir, "stdout.log")
	stderrPath := filepath.Join(logDir, "stderr.log")

	if err := os.WriteFile(stdoutPath, []byte("test stdout\nline 2\n"), filePerms); err != nil {
		t.Fatalf("Failed to write stdout file: %v", err)
	}
	if err := os.WriteFile(stderrPath, []byte("test stderr\n"), filePerms); err != nil {
		t.Fatalf("Failed to write stderr file: %v", err)
	}

	logs := []logFile{
		{name: "stdout", path: stdoutPath},
		{name: "stderr", path: stderrPath},
	}

	// Test saveCompletedJob.
	if err := db.saveCompletedJob(jobName, completed, logs); err != nil {
		t.Errorf("Failed to save completed job: %v", err)
	}

	// Test getLastCompleted.
	lastCompleted, err := db.getLastCompleted(jobName)
	if err != nil {
		t.Errorf("Failed to get last completed job: %v", err)
	}

	if lastCompleted == nil {
		t.Fatal("Expected last completed job, got nil")
	}

	if lastCompleted.Error != completed.Error {
		t.Errorf("Expected error %q, got %q", completed.Error, lastCompleted.Error)
	}

	if lastCompleted.ExitStatus != completed.ExitStatus {
		t.Errorf("Expected exit status %d, got %d", completed.ExitStatus, lastCompleted.ExitStatus)
	}

	// Test getJobLogs.
	stdoutLogs, err := db.getJobLogs(jobName, "stdout", 10)
	if err != nil {
		t.Errorf("Failed to get stdout logs: %v", err)
	}
	if len(stdoutLogs) != 2 {
		t.Errorf("Expected 2 stdout lines, got %d", len(stdoutLogs))
	}
	if stdoutLogs[0] != "test stdout" {
		t.Errorf("Expected first line %q, got %q", "test stdout", stdoutLogs[0])
	}

	stderrLogs, err := db.getJobLogs(jobName, "stderr", 10)
	if err != nil {
		t.Errorf("Failed to get stderr logs: %v", err)
	}
	if len(stderrLogs) != 1 {
		t.Errorf("Expected 1 stderr line, got %d", len(stderrLogs))
	}
	if stderrLogs[0] != "test stderr" {
		t.Errorf("Expected first line %q, got %q", "test stderr", stderrLogs[0])
	}

	// Test with a nonexistent job.
	nonexistentJob, err := db.getLastCompleted("nonexistent")
	if err != nil {
		t.Errorf("Failed to query nonexistent job: %v", err)
	}

	if nonexistentJob != nil {
		t.Error("Expected nil for nonexistent job")
	}
}

func TestRunningJobs(t *testing.T) {
	db, err := openAppDB(t.TempDir())
	if err != nil {
		t.Fatalf("openAppDB: %v", err)
	}
	defer db.close()

	started := time.Now()
	id1, err := db.insertRunningJob("job1", "q1", started)
	if err != nil {
		t.Fatalf("insertRunningJob: %v", err)
	}
	id2, err := db.insertRunningJob("job1", "q1", started)
	if err != nil {
		t.Fatalf("insertRunningJob duplicate: %v", err)
	}

	running, err := db.getRunningJobs()
	if err != nil {
		t.Fatalf("getRunningJobs: %v", err)
	}
	if len(running) != 2 {
		t.Fatalf("got %d running jobs, want 2", len(running))
	}

	// Complete the first one: its running row is removed and a completed row
	// is written in the same transaction.
	cj := CompletedJob{Started: started, Finished: started.Add(time.Second), ExitStatus: 0}
	if err := db.finishRunningJob(id1, "job1", cj, nil); err != nil {
		t.Fatalf("finishRunningJob: %v", err)
	}

	running, err = db.getRunningJobs()
	if err != nil {
		t.Fatalf("getRunningJobs: %v", err)
	}
	if len(running) != 1 || running[0].ID != id2 {
		t.Fatalf("running after finish = %+v, want only id %d", running, id2)
	}

	last, err := db.getLastCompleted("job1")
	if err != nil {
		t.Fatalf("getLastCompleted: %v", err)
	}
	if last == nil || last.ExitStatus != 0 {
		t.Fatalf("last completed = %+v, want exit 0", last)
	}

	// Finishing an already-finished row is an error and rolls back.
	if err := db.finishRunningJob(id1, "job1", cj, nil); err == nil {
		t.Error("expected error finishing an already-finished running row")
	}
}

func TestReconcileRunningJobs(t *testing.T) {
	db, err := openAppDB(t.TempDir())
	if err != nil {
		t.Fatalf("openAppDB: %v", err)
	}
	defer db.close()

	// No rows: no-op.
	reconciled, err := db.reconcileRunningJobs()
	if err != nil {
		t.Fatalf("reconcile (empty): %v", err)
	}
	if len(reconciled) != 0 {
		t.Errorf("reconciled = %v, want none", reconciled)
	}

	started := time.Now().Add(-time.Hour)
	if _, err := db.insertRunningJob("crashed", "q", started); err != nil {
		t.Fatal(err)
	}
	if _, err := db.insertRunningJob("duplicate", "q", started); err != nil {
		t.Fatal(err)
	}
	if _, err := db.insertRunningJob("duplicate", "q", started); err != nil {
		t.Fatal(err)
	}

	reconciled, err = db.reconcileRunningJobs()
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(reconciled) != 3 {
		t.Fatalf("reconciled %d rows, want 3", len(reconciled))
	}

	running, err := db.getRunningJobs()
	if err != nil {
		t.Fatal(err)
	}
	if len(running) != 0 {
		t.Errorf("running rows left after reconcile: %+v", running)
	}

	last, err := db.getLastCompleted("crashed")
	if err != nil {
		t.Fatal(err)
	}
	if last == nil {
		t.Fatal("expected a completed row for the crashed job")
	}
	if last.Error != orphanedJobError {
		t.Errorf("error = %q, want %q", last.Error, orphanedJobError)
	}
	if last.ExitStatus != interruptedExitStatus {
		t.Errorf("exit status = %d, want %d", last.ExitStatus, interruptedExitStatus)
	}
	if !last.Started.Equal(started) || !last.Finished.Equal(started) {
		t.Errorf("started/finished = %v/%v, want both %v", last.Started, last.Finished, started)
	}

	// Reconciling again is a no-op.
	reconciled, err = db.reconcileRunningJobs()
	if err != nil {
		t.Fatal(err)
	}
	if len(reconciled) != 0 {
		t.Errorf("second reconcile returned %d rows, want 0", len(reconciled))
	}
}

func TestConcurrentRunningJobTransitions(t *testing.T) {
	db, err := openAppDB(t.TempDir())
	if err != nil {
		t.Fatalf("openAppDB: %v", err)
	}
	defer db.close()

	const workers = 8
	const rounds = 10

	errs := make(chan error, workers*rounds)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				name := fmt.Sprintf("job%d", w)
				started := time.Now()
				id, err := db.insertRunningJob(name, "q", started)
				if err != nil {
					errs <- fmt.Errorf("insert %s: %w", name, err)
					continue
				}
				time.Sleep(2 * time.Millisecond)
				cj := CompletedJob{Started: started, Finished: time.Now(), ExitStatus: 0}
				if err := db.finishRunningJob(id, name, cj, nil); err != nil {
					errs <- fmt.Errorf("finish %s: %w", name, err)
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("concurrent DB access failed: %v", err)
	}

	running, err := db.getRunningJobs()
	if err != nil {
		t.Fatalf("getRunningJobs: %v", err)
	}
	if len(running) != 0 {
		t.Errorf("running jobs left after all completions: %d", len(running))
	}
}

func TestOpenAppDBSafePragmas(t *testing.T) {
	db, err := openAppDB(t.TempDir())
	if err != nil {
		t.Fatalf("openAppDB: %v", err)
	}
	defer db.close()

	var journalMode string
	if err := db.db.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if journalMode != "wal" {
		t.Errorf("journal_mode = %q, want %q", journalMode, "wal")
	}

	var busyTimeout int
	if err := db.db.QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if busyTimeout <= 0 {
		t.Errorf("busy_timeout = %d, want a positive timeout", busyTimeout)
	}

	if got := db.db.Stats().MaxOpenConnections; got != 1 {
		t.Errorf("MaxOpenConnections = %d, want 1", got)
	}
}
