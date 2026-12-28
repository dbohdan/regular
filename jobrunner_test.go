package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"dbohdan.com/denv"
)

func TestJobRunner(t *testing.T) {
	log.SetOutput(io.Discard)

	tmpDir, err := os.MkdirTemp("", "jobrunner-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	db, err := openAppDB(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create app database: %v", err)
	}

	runner, err := newJobRunner(db, nil, tmpDir)
	if err != nil {
		t.Fatalf("Failed to create job runner: %v", err)
	}

	// Test adding a job.
	t.Run("AddJob", func(t *testing.T) {
		job := JobConfig{
			Name:    "test-job",
			Command: []string{"echo", "hello"},
			Env:     denv.Env{},
		}
		runner.addJob(job)

		if len(runner.queues["test-job"].jobs) != 1 {
			t.Errorf("Expected 1 job in queue, got %d", len(runner.queues["test-job"].jobs))
		}
	})

	// Test duplicate jobs.
	t.Run("DuplicateJobs", func(t *testing.T) {
		job := JobConfig{
			Duplicate: true,
			Name:      "duplicate-job",
			Command:   []string{"echo", "test"},
			Env:       denv.Env{},
		}

		runner.addJob(job)
		// Add same job again.
		runner.addJob(job)

		if len(runner.queues["duplicate-job"].jobs) != 2 {
			t.Errorf("Expected 2 jobs in queue, got %d", len(runner.queues["duplicate-job"].jobs))
		}
	})

	// Test running a job.
	t.Run("RunJob", func(t *testing.T) {
		job := JobConfig{
			Name:    "run-test-job",
			Command: []string{"echo", "Hello, world!"},
			Env:     denv.OS(),
			Log:     true,
		}
		runner.addJob(job)

		err := runner.runQueueHead("run-test-job")
		if err != nil {
			t.Errorf("Expected no error, got %v", err)
		}

		if len(runner.queues["run-test-job"].jobs) != 0 {
			t.Errorf("Expected 0 jobs remaining in queue, got %d", len(runner.queues["run-test-job"].jobs))
		}

		// Verify that the log files were created.
		logFiles := []string{stdoutFileName, stderrFileName}
		for _, f := range logFiles {
			path := filepath.Join(tmpDir, job.Name, f)

			if _, err := os.Stat(path); os.IsNotExist(err) {
				t.Errorf("Expected log file %q to exist", path)
			}
		}
	})

	// Test a failed job.
	t.Run("FailedJob", func(t *testing.T) {
		job := JobConfig{
			Name:    "fail-test-job",
			Command: []string{"./regular"},
			Env:     denv.Env{},
		}
		runner.addJob(job)

		err := runner.runQueueHead("fail-test-job")
		if err == nil {
			t.Errorf("Expected an error running job: %v", err)
		}

		completed, err := runner.lastCompleted("fail-test-job")
		if err != nil {
			t.Errorf("Failed to get completed job: %v", err)
			return
		}
		if completed == nil {
			t.Error("Expected completed job record, got nil")
			return
		}
		if completed.ExitStatus != 2 {
			t.Errorf("Expected exit status 2, got %d", completed.ExitStatus)
		}
	})

	// Test the queue summary.
	t.Run("QueueSummary", func(t *testing.T) {
		summary := runner.summarize()

		if summary == "" {
			t.Error("Expected non-empty queue summary")
		}
	})

	// Test that Stdout and OnComplete extension points fire.
	t.Run("ExtensionPoints", func(t *testing.T) {
		var buf bytes.Buffer
		var done CompletedJob
		called := false

		job := JobConfig{
			Name:    "extension-test-job",
			Command: []string{"sh", "-c", "printf hi"},
			Env:     denv.OS(),
			Stdout:  &buf,
			OnComplete: func(cj CompletedJob) {
				called = true
				done = cj
			},
		}
		runner.addJob(job)

		if err := runner.runQueueHead("extension-test-job"); err != nil {
			t.Errorf("runQueueHead: %v", err)
		}

		if got := buf.String(); got != "hi" {
			t.Errorf("captured stdout = %q, want %q", got, "hi")
		}
		if !called {
			t.Error("OnComplete was not invoked")
		}
		if done.ExitStatus != 0 {
			t.Errorf("OnComplete saw exit %d, want 0", done.ExitStatus)
		}
	})
}

func TestFuncRunCommand(t *testing.T) {
	tests := []struct {
		name       string
		command    []string
		wantErr    bool
		exitStatus int
	}{
		{
			name:       "successful command",
			command:    []string{"true"},
			wantErr:    false,
			exitStatus: 0,
		},
		{
			name:       "failed command",
			command:    []string{"false"},
			wantErr:    true,
			exitStatus: 1,
		},
		{
			name:       "nonexistent command",
			command:    []string{"this-is-a-nonexistent-command"},
			wantErr:    true,
			exitStatus: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := runCommand(context.Background(), tt.name, denv.Env{}, "", tt.command, 0, nil, nil, nil)
			if (err != nil) != tt.wantErr {
				t.Errorf("runCommand() error = %v, wantErr %v", err, tt.wantErr)
			}

			var exitErr *exec.ExitError
			exitStatus := 0
			if errors.As(err, &exitErr) {
				exitStatus = exitErr.ExitCode()
			}
			if exitStatus != tt.exitStatus {
				t.Errorf("runCommand() exit status = %d, want %d", exitStatus, tt.exitStatus)
			}
		})
	}
}

func TestJobRunnerRunningRow(t *testing.T) {
	log.SetOutput(io.Discard)
	tmpDir := t.TempDir()
	db, err := openAppDB(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()

	runner, err := newJobRunner(db, nil, tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	marker := filepath.Join(tmpDir, "started")
	job := JobConfig{
		Name:    "running-row-job",
		Queue:   "q-running-row",
		Command: []string{"sh", "-c", "touch " + marker + "; sleep 0.3"},
		Env:     denv.OS(),
		Notify:  notifyNever,
		Log:     false,
	}
	if err := runner.addJob(job); err != nil {
		t.Fatal(err)
	}
	runner.startNext("q-running-row")

	// Wait for the command to start.
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job never started")
		}
		time.Sleep(10 * time.Millisecond)
	}

	running, err := db.getRunningJobs()
	if err != nil {
		t.Fatal(err)
	}
	if len(running) != 1 || running[0].JobName != "running-row-job" || running[0].QueueName != "q-running-row" {
		t.Fatalf("running rows = %+v, want one row for running-row-job", running)
	}

	runner.shutdown(time.Second)

	running, err = db.getRunningJobs()
	if err != nil {
		t.Fatal(err)
	}
	if len(running) != 0 {
		t.Errorf("running rows left after completion: %+v", running)
	}
	last, err := db.getLastCompleted("running-row-job")
	if err != nil {
		t.Fatal(err)
	}
	if last == nil || last.ExitStatus != 0 {
		t.Errorf("completed = %+v, want exit 0", last)
	}
}

func TestShutdownFinishesWithinGrace(t *testing.T) {
	log.SetOutput(io.Discard)
	tmpDir := t.TempDir()
	db, err := openAppDB(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()

	runner, err := newJobRunner(db, nil, tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	marker := filepath.Join(tmpDir, "started")
	job := JobConfig{
		Name:    "grace-job",
		Queue:   "q-grace",
		Command: []string{"sh", "-c", "touch " + marker + "; sleep 0.2; echo done"},
		Env:     denv.OS(),
		Notify:  notifyNever,
		Log:     false,
	}
	if err := runner.addJob(job); err != nil {
		t.Fatal(err)
	}
	runner.startNext("q-grace")

	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job never started")
		}
		time.Sleep(10 * time.Millisecond)
	}

	runner.shutdown(5 * time.Second)

	last, err := db.getLastCompleted("grace-job")
	if err != nil {
		t.Fatal(err)
	}
	if last == nil {
		t.Fatal("expected completed job")
	}
	if last.ExitStatus != 0 || last.Error != "" {
		t.Errorf("completed = %+v, want clean success", last)
	}
}

func TestShutdownKillsAfterGrace(t *testing.T) {
	log.SetOutput(io.Discard)
	tmpDir := t.TempDir()
	db, err := openAppDB(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()

	runner, err := newJobRunner(db, nil, tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	marker := filepath.Join(tmpDir, "started")
	job := JobConfig{
		Name:    "long-job",
		Queue:   "q-long",
		Command: []string{"sh", "-c", "touch " + marker + "; sleep 30"},
		Env:     denv.OS(),
		Notify:  notifyNever,
		Log:     false,
		OnComplete: func(cj CompletedJob) {
			_ = cj
		},
	}
	if err := runner.addJob(job); err != nil {
		t.Fatal(err)
	}
	runner.startNext("q-long")

	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job never started")
		}
		time.Sleep(10 * time.Millisecond)
	}

	start := time.Now()
	runner.shutdown(100 * time.Millisecond)
	elapsed := time.Since(start)
	if elapsed > 5*time.Second {
		t.Errorf("shutdown took %v, expected a quick kill after grace", elapsed)
	}

	last, err := db.getLastCompleted("long-job")
	if err != nil {
		t.Fatal(err)
	}
	if last == nil {
		t.Fatal("expected an interrupted completed record")
	}
	if last.Error != shutdownInterruptedError {
		t.Errorf("error = %q, want %q", last.Error, shutdownInterruptedError)
	}
	if last.ExitStatus != interruptedExitStatus {
		t.Errorf("exit status = %d, want %d", last.ExitStatus, interruptedExitStatus)
	}

	running, err := db.getRunningJobs()
	if err != nil {
		t.Fatal(err)
	}
	if len(running) != 0 {
		t.Errorf("running rows left: %+v", running)
	}
}

func TestShutdownDropsQueuedJobs(t *testing.T) {
	log.SetOutput(io.Discard)
	tmpDir := t.TempDir()
	db, err := openAppDB(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()

	runner, err := newJobRunner(db, nil, tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	var dropped []CompletedJob
	dropCh := make(chan CompletedJob, 1)

	marker := filepath.Join(tmpDir, "started")
	job1 := JobConfig{
		Name:    "head-job",
		Queue:   "q-drop",
		Command: []string{"sh", "-c", "touch " + marker + "; sleep 0.2"},
		Env:     denv.OS(),
		Notify:  notifyNever,
		Log:     false,
	}
	job2 := JobConfig{
		Name:    "queued-job",
		Queue:   "q-drop",
		Command: []string{"true"},
		Env:     denv.OS(),
		Notify:  notifyNever,
		Log:     false,
		OnComplete: func(cj CompletedJob) {
			dropped = append(dropped, cj)
			dropCh <- cj
		},
	}
	if err := runner.addJob(job1); err != nil {
		t.Fatal(err)
	}
	if err := runner.addJob(job2); err != nil {
		t.Fatal(err)
	}
	runner.startNext("q-drop")

	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("head job never started")
		}
		time.Sleep(10 * time.Millisecond)
	}

	runner.shutdown(5 * time.Second)

	select {
	case cj := <-dropCh:
		if cj.Error != shutdownInterruptedError || cj.ExitStatus != interruptedExitStatus {
			t.Errorf("dropped job completion = %+v, want interrupted", cj)
		}
	default:
		t.Fatal("queued job's OnComplete was not called")
	}

	last, err := db.getLastCompleted("queued-job")
	if err != nil {
		t.Fatal(err)
	}
	if last != nil {
		t.Errorf("dropped job should not have a completed record, got %+v", last)
	}
}

func TestAddJobAfterShutdown(t *testing.T) {
	log.SetOutput(io.Discard)
	runner, err := newJobRunner(nil, nil, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner.shutdown(0)

	err = runner.addJob(JobConfig{Name: "late"})
	if !errors.Is(err, ErrRunnerStopping) {
		t.Errorf("addJob after shutdown = %v, want ErrRunnerStopping", err)
	}
}
