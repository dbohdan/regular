package main

import (
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/gofrs/flock"
)

func (r *StartCmd) Run(config Config) error {
	withLog(func() error {
		return runService(config)
	})

	return nil
}

func runService(config Config) error {
	lockPath := filepath.Join(config.StateRoot, appLockFileName)
	fileLock := flock.New(lockPath)

	log.Print("Starting")

	locked, err := fileLock.TryLock()
	if err != nil {
		return fmt.Errorf("error checking lock file: %w", err)
	}
	if !locked {
		return fmt.Errorf("another instance is already running")
	}
	defer func() {
		_ = fileLock.Unlock()
	}()

	db, err := openAppDB(config.StateRoot)
	if err != nil {
		return err
	}

	reconciled, err := db.reconcileRunningJobs()
	if err != nil {
		_ = db.close()
		return fmt.Errorf("failed to reconcile running jobs: %w", err)
	}
	for _, rj := range reconciled {
		logJobPrintf(rj.JobName, "Marked as interrupted: %s", orphanedJobError)
	}

	jsc := newJobSchedulerFor(config.ConfigRoot)

	loadedJobs, err := jsc.scan(config.ConfigRoot)
	if err != nil {
		_ = db.close()
		return fmt.Errorf("error looking for jobs in config dir: %w", err)
	}
	log.Print("Loaded jobs: " + strings.Join(loadedJobs, ", "))

	runner, err := newJobRunner(db, notifyUserByEmail(db), config.StateRoot)
	if err != nil {
		_ = db.close()
		return err
	}

	socketPath, err := defaultSocketPath()
	if err != nil {
		_ = db.close()
		return fmt.Errorf("failed to resolve socket path: %w", err)
	}
	listener, err := listenSocket(socketPath)
	if err != nil {
		_ = db.close()
		return fmt.Errorf("failed to set up socket: %w", err)
	}
	log.Print("Listening on " + socketPath)

	server := newSocketServer(listener, jsc, runner)

	go withLog(func() error {
		return jsc.schedule(runner)
	})
	go jsc.scanLoop()
	go runner.run()
	go server.serve()

	// Wait for SIGINT/SIGTERM.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	sig := <-sigCh
	log.Printf("Received %v; shutting down", sig)

	// Stop new connections and background loops, then drain active jobs.
	_ = listener.Close()
	_ = os.Remove(socketPath)
	jsc.stop()
	runner.shutdown(shutdownGrace)
	server.waitHandlers()

	_ = db.close()
	return nil
}
