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

	jsc := newJobSchedulerFor(config.ConfigRoot)

	loadedJobs, err := jsc.scan(config.ConfigRoot)
	if err != nil {
		return fmt.Errorf("error looking for jobs in config dir: %w", err)
	}
	log.Print("Loaded jobs: " + strings.Join(loadedJobs, ", "))

	db, err := openAppDB(config.StateRoot)
	if err != nil {
		return err
	}
	defer db.close()
	runner, _ := newJobRunner(db, notifyUserByEmail(db), config.StateRoot)

	socketPath, err := defaultSocketPath()
	if err != nil {
		return fmt.Errorf("failed to resolve socket path: %w", err)
	}
	listener, err := listenSocket(socketPath)
	if err != nil {
		return fmt.Errorf("failed to set up socket: %w", err)
	}
	defer func() {
		_ = listener.Close()
		_ = os.Remove(socketPath)
	}()
	log.Print("Listening on " + socketPath)

	go withLog(func() error {
		return jsc.schedule(runner)
	})
	go jsc.scanLoop()
	go runner.run()
	go serveSocket(listener, jsc, runner)

	// Wait for SIGINT/SIGTERM; the deferred cleanups remove the socket.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	sig := <-sigCh
	log.Printf("Received %v; shutting down", sig)
	return nil
}
