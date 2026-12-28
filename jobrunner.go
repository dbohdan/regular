package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"dbohdan.com/denv"
)

var (
	ErrRunnerStopping   = errors.New("runner is shutting down")
	ErrJobAlreadyQueued = errors.New("job is already queued")
)

type jobRunner struct {
	db        *appDB
	notify    notifyWhenDone
	queues    map[string]jobQueue
	stateRoot string

	mu       *sync.Mutex
	stopping bool

	loopCtx    context.Context
	stopLoops  context.CancelFunc
	jobCtx     context.Context
	cancelJobs context.CancelFunc
	wg         sync.WaitGroup
}

func newJobRunner(db *appDB, notify notifyWhenDone, stateRoot string) (*jobRunner, error) {
	loopCtx, stopLoops := context.WithCancel(context.Background())
	jobCtx, cancelJobs := context.WithCancel(context.Background())

	return &jobRunner{
		db:         db,
		notify:     notify,
		queues:     make(map[string]jobQueue),
		stateRoot:  stateRoot,
		mu:         &sync.Mutex{},
		loopCtx:    loopCtx,
		stopLoops:  stopLoops,
		jobCtx:     jobCtx,
		cancelJobs: cancelJobs,
	}, nil
}

func (r *jobRunner) lastCompleted(jobName string) (*CompletedJob, error) {
	completed, err := r.db.getLastCompleted(jobName)
	if err != nil {
		return nil, fmt.Errorf("failed to get last completed job for %q: %w", jobName, err)
	}

	return completed, nil
}

func (r *jobRunner) addJob(job JobConfig) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.stopping {
		return ErrRunnerStopping
	}

	queueName := job.QueueName()

	queue, ok := r.queues[queueName]
	if !ok {
		queue = newJobQueue()
		r.queues[queueName] = queue
	}

	if !job.Duplicate {
		for _, otherJob := range queue.jobs {
			if otherJob.Name == job.Name {
				return ErrJobAlreadyQueued
			}
		}
	}

	queue.jobs = append(queue.jobs, job)
	r.queues[queueName] = queue

	// Report the queue length before the job was added.
	if len(queue.jobs) == 1 {
		logJobPrintf(
			job.Name,
			"Put job in empty runner queue: %v",
			queueName,
		)
	} else {
		logJobPrintf(
			job.Name,
			"Put job in runner queue of length %v: %v",
			len(queue.jobs)-1,
			queueName,
		)
	}

	return nil
}

func (r *jobRunner) activateQueueHead(queueName string) (*JobConfig, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	queue, ok := r.queues[queueName]

	if !ok {
		return nil, fmt.Errorf("requested to run head of nonexistent queue: %v", queueName)
	}

	if queue.activeJob || len(queue.jobs) == 0 {
		return nil, nil
	}

	job := queue.jobs[0]

	queue.activeJob = true
	r.queues[queueName] = queue

	return &job, nil
}

// finishQueue clears the active job and removes it from the head of the
// queue.
func (r *jobRunner) finishQueue(queueName string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	queue, ok := r.queues[queueName]
	if ok {
		queue.activeJob = false
		if len(queue.jobs) > 0 {
			queue.jobs = queue.jobs[1:]
		}
		r.queues[queueName] = queue
	}
}

func (r *jobRunner) runQueueHead(queueName string) error {
	job, err := r.activateQueueHead(queueName)
	if err != nil {
		return err
	}
	if job == nil {
		return nil
	}

	return r.runJob(queueName, *job)
}

func (r *jobRunner) runJob(queueName string, job JobConfig) error {
	jobStateDir := filepath.Join(r.stateRoot, job.Name)

	ctx, cancel := context.WithCancel(r.jobCtx)
	defer cancel()

	if job.Jitter > 0 {
		sleepDuration := time.Duration(job.Jitter.Seconds()*rand.Float64()) * time.Second
		logJobPrintf(job.Name, "Waiting %v before start", formatDuration(sleepDuration))

		timer := time.NewTimer(sleepDuration)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			r.interruptBeforeStart(queueName, job)
			return nil
		case <-r.loopCtx.Done():
			timer.Stop()
			r.interruptBeforeStart(queueName, job)
			return nil
		}
	}

	cj := CompletedJob{}
	cj.Started = time.Now()
	logJobPrintf(job.Name, "Started")

	stdoutFilePath := filepath.Join(jobStateDir, stdoutFileName)
	stderrFilePath := filepath.Join(jobStateDir, stderrFileName)

	var stdoutFile, stderrFile io.Writer
	var stdoutF, stderrF *os.File
	setupErr := func() error {
		if !job.Log {
			return nil
		}

		if err := os.MkdirAll(jobStateDir, dirPerms); err != nil {
			return fmt.Errorf("failed to create job state directory: %w", err)
		}

		var err error
		stdoutF, err = os.OpenFile(
			stdoutFilePath,
			os.O_CREATE|os.O_TRUNC|os.O_WRONLY,
			filePerms,
		)
		if err != nil {
			return fmt.Errorf("failed to create stdout log file: %w", err)
		}
		stdoutFile = stdoutF

		stderrF, err = os.OpenFile(
			stderrFilePath,
			os.O_CREATE|os.O_TRUNC|os.O_WRONLY,
			filePerms,
		)
		if err != nil {
			return fmt.Errorf("failed to create stderr log file: %w", err)
		}
		stderrFile = stderrF

		return nil
	}()
	defer func() {
		if stdoutF != nil {
			_ = stdoutF.Close()
		}
		if stderrF != nil {
			_ = stderrF.Close()
		}
	}()

	// Tee output to optional extra writers (e.g., a socket client).
	if job.Stdout != nil {
		stdoutFile = teeOptional(stdoutFile, job.Stdout)
	}
	if job.Stderr != nil {
		stderrFile = teeOptional(stderrFile, job.Stderr)
	}

	var runningID int64
	var runErr error
	if setupErr != nil {
		runErr = setupErr
	} else {
		runningID, runErr = r.db.insertRunningJob(job.Name, queueName, cj.Started)
		if runErr != nil {
			runErr = fmt.Errorf("failed to record job start: %w", runErr)
		} else {
			jobDir := job.Env[jobDirEnvVar]
			runErr = runCommand(ctx, job.Name, job.Env, jobDir, job.Command, job.Timeout, nil, stdoutFile, stderrFile)
		}
	}

	interrupted := ctx.Err() != nil
	if interrupted {
		cj.Error = shutdownInterruptedError
		cj.ExitStatus = interruptedExitStatus
	} else {
		cj.Error = ""
		if runErr != nil {
			cj.Error = runErr.Error()
		}
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			cj.ExitStatus = exitErr.ExitCode()
		}
	}

	if interrupted {
		logJobPrintf(job.Name, "Interrupted by shutdown")
	}
	logJobPrintf(job.Name, "Finished")
	cj.Finished = time.Now()

	r.finishQueue(queueName)

	logs := []logFile{
		{name: "stdout", path: stdoutFilePath},
		{name: "stderr", path: stderrFilePath},
	}
	var saveErr error
	if runningID != 0 {
		saveErr = r.db.finishRunningJob(runningID, job.Name, cj, logs)
	} else {
		saveErr = r.db.saveCompletedJob(job.Name, cj, logs)
	}

	var notifyErr error
	if !interrupted {
		notifyErr = notifyIfNeeded(r.notify, job.Notify, job.Name, cj)
	}

	if job.OnComplete != nil {
		job.OnComplete(cj)
	}

	if notifyErr != nil {
		return newJobError(job.Name, fmt.Errorf("failed to notify about completed job: %w", notifyErr))
	}

	if saveErr != nil {
		return newJobError(job.Name, fmt.Errorf("failed to save completed job: %w", saveErr))
	}

	if interrupted {
		return nil
	}

	if runErr != nil {
		return newJobError(job.Name, fmt.Errorf("command failed: %w", runErr))
	}

	return nil
}

// interruptBeforeStart completes a job that was cancelled before its
// command was started.
func (r *jobRunner) interruptBeforeStart(queueName string, job JobConfig) {
	logJobPrintf(job.Name, "Interrupted before start")
	r.finishQueue(queueName)
	now := time.Now()
	cj := CompletedJob{
		Started:    now,
		Finished:   now,
		ExitStatus: interruptedExitStatus,
		Error:      shutdownInterruptedError,
	}
	if job.OnComplete != nil {
		job.OnComplete(cj)
	}
}

// teeOptional returns extra alone if base is nil, otherwise an io.MultiWriter
// of both. Avoids creating a MultiWriter wrapping a nil base, which exec.Cmd
// would treat as a non-nil writer and fail to send to /dev/null.
func teeOptional(base, extra io.Writer) io.Writer {
	if base == nil {
		return extra
	}
	return io.MultiWriter(base, extra)
}

func (r *jobRunner) run() {
	ticker := time.NewTicker(runInterval)
	defer ticker.Stop()

	for {
		select {
		case <-r.loopCtx.Done():
			return
		case <-ticker.C:
			r.startNextInAllQueues()
		}
	}
}

func (r *jobRunner) startNextInAllQueues() {
	names := []string{}

	r.mu.Lock()
	for queueName := range r.queues {
		names = append(names, queueName)
	}
	r.mu.Unlock()

	for _, queueName := range names {
		r.startNext(queueName)
	}
}

// startNext reserves the queue head and runs it in a goroutine, registering
// it with the runner's WaitGroup before releasing the lock so shutdown can
// wait for it safely.
func (r *jobRunner) startNext(queueName string) {
	r.mu.Lock()
	if r.stopping {
		r.mu.Unlock()
		return
	}
	queue, ok := r.queues[queueName]
	if !ok || queue.activeJob || len(queue.jobs) == 0 {
		r.mu.Unlock()
		return
	}

	job := queue.jobs[0]
	queue.activeJob = true
	r.queues[queueName] = queue
	r.wg.Add(1)
	r.mu.Unlock()

	go withLog(func() error {
		defer r.wg.Done()
		return r.runJob(queueName, job)
	})
}

// shutdown stops admission, drops queued jobs, gives active jobs up to grace
// to finish, and then cancels any that remain. It returns once all active job
// goroutines have exited.
func (r *jobRunner) shutdown(grace time.Duration) {
	r.mu.Lock()
	r.stopping = true
	r.mu.Unlock()

	r.stopLoops()

	dropped := r.dropQueuedJobs()
	for _, job := range dropped {
		now := time.Now()
		cj := CompletedJob{
			Started:    now,
			Finished:   now,
			ExitStatus: interruptedExitStatus,
			Error:      shutdownInterruptedError,
		}
		logJobPrintf(job.Name, "Dropped from queue at shutdown")
		if job.OnComplete != nil {
			job.OnComplete(cj)
		}
	}

	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(grace):
		r.cancelJobs()
		<-done
	}

	r.cancelJobs()
}

// dropQueuedJobs removes jobs that have not started yet from the queues and
// returns them. An active job stays at the head of its queue.
func (r *jobRunner) dropQueuedJobs() []JobConfig {
	r.mu.Lock()
	defer r.mu.Unlock()

	var dropped []JobConfig
	for name, queue := range r.queues {
		start := 0
		if queue.activeJob && len(queue.jobs) > 0 {
			start = 1
		}
		if len(queue.jobs) > start {
			dropped = append(dropped, queue.jobs[start:]...)
			queue.jobs = queue.jobs[:start]
			r.queues[name] = queue
		}
	}

	return dropped
}

// This function doesn't lock the runner or the queues.
// It is left to the caller.
func (r *jobRunner) summarize() string {
	r.mu.Lock()
	defer r.mu.Unlock()

	var sb strings.Builder

	for queueName, queue := range r.queues {
		sb.WriteString(queueName + ": ")

		for i, job := range queue.jobs {
			sb.WriteString(job.Name)

			if i != len(queue.jobs)-1 {
				sb.WriteString(", ")
			}
		}

		sb.WriteString("\n")
	}

	return sb.String()
}

func runCommand(ctx context.Context, jobName string, env denv.Env, dir string, cmd []string, timeout time.Duration, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(cmd) == 0 {
		return fmt.Errorf("empty command")
	}

	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	c := exec.CommandContext(ctx, cmd[0], cmd[1:]...)
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error {
		if c.Process == nil {
			return os.ErrProcessDone
		}
		if err := syscall.Kill(-c.Process.Pid, syscall.SIGKILL); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		return nil
	}
	c.WaitDelay = waitDelay
	c.Dir = dir
	c.Env = env.Strings()
	c.Stdin = stdin
	c.Stdout = stdout
	c.Stderr = stderr

	return c.Run()
}
